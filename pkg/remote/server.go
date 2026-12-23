package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

const (
	maxFrameBytes = 64 << 20
	writeWait     = 30 * time.Second
	pongWait      = 90 * time.Second
	pingEvery     = 30 * time.Second
)

// Server accepts authenticated outbound connectors.
type Server struct {
	auth  *auth.Service
	store *store.Store
	fleet *fleet.Manager
	log   *slog.Logger

	mu      sync.Mutex
	sockets map[string]map[*socket]struct{}
	owners  map[string]*socket
	revoked map[string]struct{}
	closed  bool
}

// NewServer builds the central connector endpoint.
func NewServer(authSvc *auth.Service, st *store.Store, mgr *fleet.Manager, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{auth: authSvc, store: st, fleet: mgr, log: log,
		sockets: make(map[string]map[*socket]struct{}), owners: make(map[string]*socket),
		revoked: make(map[string]struct{})}
}

// Restore reloads disconnected remote roster entries into fleet.
func (s *Server) Restore(ctx context.Context) error {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return err
	}
	for _, host := range hosts {
		rows, err := s.store.RemoteSessions(ctx, host.ID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := s.fleet.RestoreRemote(fleet.RemoteRecord{ //nolint:contextcheck // actor binds the manager lifecycle
				HostID: host.ID, HostName: host.Name, NativeID: row.NativeID,
				InstanceToken: row.InstanceToken, SessionID: row.SessionID,
				SessionName: row.SessionName, Workspace: row.Workspace, Model: row.Model,
				PID: row.PID, StartedAt: row.StartedAt, State: row.State,
				Detail: row.Detail, Oneshot: row.Oneshot, ExitedAt: row.ExitedAt,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// ServeHTTP authenticates and upgrades one connector connection.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != Path {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet || !websocket.IsWebSocketUpgrade(r) {
		writeError(w, http.StatusMethodNotAllowed, "connector endpoint requires a WebSocket upgrade")
		return
	}
	if r.Header.Get("Origin") != "" {
		writeError(w, http.StatusForbidden, "browser origins are not connector clients")
		return
	}
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "Bearer ") {
		writeError(w, http.StatusUnauthorized, "expected a Bearer host credential")
		return
	}
	raw := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
	host, err := s.auth.AuthenticateHost(r.Context(), raw)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid connector credential")
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		return r.Header.Get("Origin") == ""
	}}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	sock := newSocket(s, host, ws, r.Context())
	s.mu.Lock()
	_, revoked := s.revoked[host.ID]
	if s.closed || revoked {
		s.mu.Unlock()
		_ = ws.Close()
		return
	}
	if s.sockets[host.ID] == nil {
		s.sockets[host.ID] = make(map[*socket]struct{})
	}
	s.sockets[host.ID][sock] = struct{}{}
	s.mu.Unlock()
	sock.readLoop() //nolint:contextcheck // socket owns teardown after the upgrade request ends
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized", "message": message})
}

// RevokeHost closes active sockets and removes the host's fleet roster.
func (s *Server) RevokeHost(hostID string) {
	s.mu.Lock()
	sockets := make([]*socket, 0, len(s.sockets[hostID]))
	for sock := range s.sockets[hostID] {
		sockets = append(sockets, sock)
	}
	delete(s.sockets, hostID)
	s.revoked[hostID] = struct{}{}
	s.mu.Unlock()
	for _, sock := range sockets {
		sock.Close()
	}
	s.fleet.RemoveHost(hostID)
}

// HostConnected reports whether a host currently has a live connector.
func (s *Server) HostConnected(hostID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sock := range s.sockets[hostID] {
		if sock.registered() {
			return true
		}
	}
	return false
}

// Close disconnects every connector.
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	var sockets []*socket
	for _, set := range s.sockets {
		for sock := range set {
			sockets = append(sockets, sock)
		}
	}
	s.sockets = make(map[string]map[*socket]struct{})
	s.mu.Unlock()
	for _, sock := range sockets {
		sock.Close()
	}
}

type socket struct {
	server *Server
	host   store.Host
	ws     *websocket.Conn
	ctx    context.Context

	writeMu sync.Mutex
	close   sync.Once
	done    chan struct{}
	errMu   sync.Mutex
	err     error

	nextID atomic.Uint64
	callMu sync.Mutex
	calls  map[string]chan Frame

	handlerMu sync.Mutex
	handler   func(ctl.Event)
	pending   []ctl.Event
	replaying bool

	stateMu      sync.RWMutex
	publicID     string
	nativeID     string
	token        string
	hello        ctl.Hello
	control      fleet.RemoteControl
	isRegistered bool
	exited       bool
}

func newSocket(server *Server, host store.Host, ws *websocket.Conn, ctx context.Context) *socket {
	return &socket{server: server, host: host, ws: ws, ctx: ctx, done: make(chan struct{}),
		calls: make(map[string]chan Frame)}
}

func (s *socket) registered() bool {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.isRegistered
}

func (s *socket) readLoop() {
	defer s.finish()
	s.ws.SetReadLimit(maxFrameBytes)
	_ = s.ws.SetReadDeadline(time.Now().Add(pongWait))
	s.ws.SetPongHandler(func(string) error { return s.ws.SetReadDeadline(time.Now().Add(pongWait)) })

	var first Frame
	if err := s.ws.ReadJSON(&first); err != nil {
		s.fail(err)
		s.server.log.Warn("connector hello read failed", "host", s.host.ID, "err", err)
		return
	}
	if err := s.register(first); err != nil {
		native := ""
		if first.Instance != nil {
			native = first.Instance.SessionID
		}
		s.server.log.Warn("connector registration failed", "host", s.host.ID,
			"native", native, "err", err)
		_ = s.write(Frame{Type: TypeError, Error: ctl.Errf(ctl.CodeBadRequest, "%v", err)})
		return
	}
	go s.pingLoop()
	for {
		var frame Frame
		if err := s.ws.ReadJSON(&frame); err != nil {
			s.fail(err)
			s.server.log.Debug("connector read ended", "host", s.host.ID,
				"native", s.nativeID, "err", err)
			return
		}
		_ = s.ws.SetReadDeadline(time.Now().Add(pongWait))
		switch frame.Type {
		case TypeEvent:
			if !s.currentOwner() {
				return
			}
			if frame.Event != nil {
				s.emit(*frame.Event)
				if frame.Event.Name == ctl.EventSessionExit {
					s.stateMu.Lock()
					s.exited = true
					s.stateMu.Unlock()
					if err := s.persist(s.ctx, true, false); err != nil {
						s.server.log.Warn("remote exit not persisted", "host", s.host.ID, "err", err)
					}
					s.server.fleet.RemoveRemote(s.host.ID, s.nativeID, s.token)
					return
				}
			}
		case TypeReply, TypeTranscriptReply:
			s.resolve(frame)
		case TypeUnregister, TypeBye:
			if !s.currentOwner() {
				return
			}
			s.server.fleet.RemoveRemote(s.host.ID, s.nativeID, s.token)
			_ = s.server.store.DeleteRemoteSession(context.Background(), s.host.ID, s.nativeID, s.token)
			return
		case TypePing:
			_ = s.write(Frame{Type: TypePong})
		case TypePong:
		default:
			_ = s.write(Frame{Type: TypeError, Error: ctl.Errf(ctl.CodeBadRequest, "unknown connector frame %q", frame.Type)})
		}
	}
}

func (s *socket) register(frame Frame) error {
	if _, err := s.server.store.HostByID(context.Background(), s.host.ID); err != nil {
		return errors.New("host credential has been revoked")
	}
	s.server.mu.Lock()
	_, revoked := s.server.revoked[s.host.ID]
	closed := s.server.closed
	s.server.mu.Unlock()
	if revoked || closed {
		return errors.New("host credential has been revoked")
	}
	if frame.Type != TypeHello || frame.Protocol != Protocol || frame.Instance == nil || frame.Hello == nil || frame.Backfill == nil {
		return errors.New("first frame must be a versioned hello with instance and backfill")
	}
	inst := *frame.Instance
	hello := *frame.Hello
	if inst.SessionID == "" || inst.Token == "" || len(inst.SessionID) > 256 || len(inst.Token) > 256 {
		return errors.New("invalid native session identity")
	}
	if hello.Session.ID != inst.SessionID || hello.Protocol != ctl.Protocol {
		return errors.New("hello identity or ajent protocol mismatch")
	}
	if frame.Backfill.State.Session.ID != "" && frame.Backfill.State.Session.ID != inst.SessionID {
		return errors.New("backfill identity mismatch")
	}
	inst.Socket = "" // remote paths never become central dial targets
	s.stateMu.Lock()
	s.nativeID, s.token, s.hello = inst.SessionID, inst.Token, hello
	s.stateMu.Unlock()
	ownerKey := s.host.ID + "\x00" + inst.SessionID + "\x00" + inst.Token
	s.server.mu.Lock()
	if previous := s.server.owners[ownerKey]; previous != nil && previous != s {
		s.server.mu.Unlock()
		previous.Close()
		s.server.mu.Lock()
	}
	_, revoked = s.server.revoked[s.host.ID]
	closed = s.server.closed
	s.server.mu.Unlock()
	if revoked || closed {
		return errors.New("host credential has been revoked")
	}
	control := newSControl(s)
	publicID, err := s.server.fleet.AttachRemote(fleet.RemoteHost{ID: s.host.ID, Name: s.host.Name}, inst,
		control, fleet.RemoteBackfill{State: frame.Backfill.State,
			Entries: frame.Backfill.Entries, Watermark: frame.Backfill.Watermark,
			Cursor: frame.Backfill.Cursor})
	if err != nil {
		return err
	}
	s.stateMu.Lock()
	s.publicID = publicID
	s.control = control
	s.isRegistered = true
	s.stateMu.Unlock()
	if _, err := s.server.store.HostByID(context.Background(), s.host.ID); err != nil {
		s.server.fleet.RemoveRemote(s.host.ID, inst.SessionID, inst.Token)
		return errors.New("host credential has been revoked")
	}
	s.server.mu.Lock()
	_, revoked = s.server.revoked[s.host.ID]
	if revoked || s.server.closed {
		s.server.mu.Unlock()
		s.server.fleet.RemoveRemote(s.host.ID, inst.SessionID, inst.Token)
		return errors.New("host credential has been revoked")
	}
	previous := s.server.owners[ownerKey]
	s.server.owners[ownerKey] = s
	s.server.mu.Unlock()
	if previous != nil && previous != s {
		previous.Close()
	}
	if err := s.persist(s.ctx, false, true); err != nil {
		s.server.fleet.RemoveRemote(s.host.ID, inst.SessionID, inst.Token)
		return fmt.Errorf("persist remote registration: %w", err)
	}
	return s.write(Frame{Type: TypeRegistered, SessionID: publicID})
}

func (s *socket) persist(ctx context.Context, exited, connected bool) error {
	if !s.registered() {
		return nil
	}
	if !s.currentOwner() {
		return nil // a replacement owns all subsequent state
	}
	rec, ok := s.server.fleet.RemoteRecord(s.publicID)
	if !ok {
		return errors.New("remote session is no longer registered")
	}
	now := time.Now().UnixMilli()
	state, detail := rec.State, rec.Detail
	var exitedAt int64
	if exited || state == fleet.ChildExited {
		state, exitedAt = fleet.ChildExited, now
		if rec.ExitedAt != 0 {
			exitedAt = rec.ExitedAt
		}
	} else if rec.State == fleet.ChildExited {
		state, exitedAt = fleet.ChildExited, rec.ExitedAt
		if exitedAt == 0 {
			exitedAt = now
		}
	} else if connected {
		state = fleet.ChildOnline
	} else {
		state = fleet.ChildReconnecting
		if detail == "" {
			detail = "connector is offline"
		}
	}
	return s.server.store.UpsertRemoteSession(ctx, store.RemoteSession{
		HostID: s.host.ID, NativeID: s.nativeID, InstanceToken: s.token,
		SessionID: s.publicID, SessionName: rec.SessionName, Workspace: rec.Workspace,
		Model: rec.Model, PID: rec.PID, StartedAt: rec.StartedAt, LastSeenAt: now,
		State: state, Detail: detail, Oneshot: rec.Oneshot, ExitedAt: exitedAt,
	})
}

func (s *socket) finish() {
	s.close.Do(func() { s.finishOnce() })
}

func (s *socket) finishOnce() {
	close(s.done)
	_ = s.ws.Close()
	s.stateMu.RLock()
	registered := s.isRegistered
	exited := s.exited
	hostID, nativeID, token := s.host.ID, s.nativeID, s.token
	control := s.control
	s.stateMu.RUnlock()
	s.server.mu.Lock()
	delete(s.server.sockets[hostID], s)
	s.server.mu.Unlock()
	if registered && !exited {
		//nolint:contextcheck // socket teardown outlives the request
		if err := s.persist(context.WithoutCancel(s.ctx), false, false); err != nil {
			s.server.log.Warn("remote disconnect not persisted", "host", s.host.ID, "err", err)
		}
		ownerKey := hostID + "\x00" + nativeID + "\x00" + token
		s.server.mu.Lock()
		current := s.server.owners[ownerKey] == s
		if current {
			delete(s.server.owners, ownerKey)
		}
		s.server.mu.Unlock()
		if current {
			s.server.fleet.DisconnectRemote(hostID, nativeID, token, control)
		}
	}
	s.callMu.Lock()
	s.calls = make(map[string]chan Frame)
	s.callMu.Unlock()
	// Waiters also select done; never close channels a resolver may hold.
}

func (s *socket) pingLoop() {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			if s.write(Frame{Type: TypePing}) != nil {
				s.Close()
				return
			}
		}
	}
}

func (s *socket) write(frame Frame) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	select {
	case <-s.done:
		return io.EOF
	default:
	}
	_ = s.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return s.ws.WriteJSON(frame)
}

func (s *socket) Close()                { s.finish() }
func (s *socket) Done() <-chan struct{} { return s.done }
func (s *socket) fail(err error) {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

func (s *socket) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *socket) currentOwner() bool {
	s.stateMu.RLock()
	key := s.host.ID + "\x00" + s.nativeID + "\x00" + s.token
	s.stateMu.RUnlock()
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	return s.server.owners[key] == s
}

func (s *socket) emit(ev ctl.Event) {
	for {
		s.handlerMu.Lock()
		handler := s.handler
		if handler == nil || s.replaying {
			s.pending = append(s.pending, ev)
			s.handlerMu.Unlock()
			return
		}
		s.replaying = true
		s.handlerMu.Unlock()
		handler(ev)
		s.handlerMu.Lock()
		s.replaying = false
		if len(s.pending) == 0 {
			s.handlerMu.Unlock()
			return
		}
		ev = s.pending[0]
		s.pending = s.pending[1:]
		s.handlerMu.Unlock()
	}
}

func (s *socket) resolve(frame Frame) {
	s.callMu.Lock()
	ch := s.calls[frame.ID]
	delete(s.calls, frame.ID)
	s.callMu.Unlock()
	if ch != nil {
		select {
		case ch <- frame:
		case <-s.done:
		}
	}
}

func (s *socket) roundTrip(ctx context.Context, frame Frame) (Frame, error) {
	s.nextID.Add(1)
	frame.ID = fmt.Sprintf("c%d", s.nextID.Load())
	ch := make(chan Frame, 1)
	s.callMu.Lock()
	s.calls[frame.ID] = ch
	s.callMu.Unlock()
	if err := s.write(frame); err != nil {
		s.callMu.Lock()
		delete(s.calls, frame.ID)
		s.callMu.Unlock()
		return Frame{}, err
	}
	select {
	case reply, ok := <-ch:
		if !ok {
			return Frame{}, io.EOF
		}
		return reply, nil
	case <-ctx.Done():
		s.callMu.Lock()
		delete(s.calls, frame.ID)
		s.callMu.Unlock()
		return Frame{}, ctx.Err()
	case <-s.done:
		return Frame{}, io.EOF
	}
}

// scontrol adapts one central socket to fleet's control interface.
type scontrol struct {
	socket *socket
	methodSet
}

func newSControl(sock *socket) *scontrol {
	conn := &scontrol{socket: sock}
	conn.call = conn.Call
	return conn
}

func (c *scontrol) Hello() ctl.Hello {
	c.socket.stateMu.RLock()
	defer c.socket.stateMu.RUnlock()
	return c.socket.hello
}
func (c *scontrol) Serve(handle func(ctl.Event)) {
	c.socket.handlerMu.Lock()
	c.socket.handler = handle
	c.socket.replaying = true
	c.socket.handlerMu.Unlock()
	for {
		c.socket.handlerMu.Lock()
		if len(c.socket.pending) == 0 {
			c.socket.replaying = false
			c.socket.handlerMu.Unlock()
			return
		}
		ev := c.socket.pending[0]
		c.socket.pending = c.socket.pending[1:]
		c.socket.handlerMu.Unlock()
		handle(ev)
	}
}
func (c *scontrol) Done() <-chan struct{} { return c.socket.Done() }
func (c *scontrol) Err() error            { return c.socket.Err() }
func (c *scontrol) Close()                { c.socket.Close() }
func (c *scontrol) Call(ctx context.Context, method string, params, out any) (uint64, error) {
	var raw json.RawMessage
	var err error
	if params != nil {
		raw, err = json.Marshal(params)
		if err != nil {
			return 0, err
		}
	}
	reply, err := c.socket.roundTrip(ctx, Frame{Type: TypeCall, Method: method, Params: raw})
	if err != nil {
		return 0, err
	}
	if reply.Error != nil {
		return 0, reply.Error
	}
	return reply.Seq, decodeResult(reply.Result, out)
}
func (c *scontrol) Backfill(context.Context) (ctl.State, []session.Entry, uint64, error) {
	return ctl.State{}, nil, 0, errors.New("remote backfill must be supplied by the connector")
}
func (c *scontrol) Transcript(ctx context.Context, head, before string, limit int) (fleet.RemoteTranscriptPage, error) {
	raw, _ := json.Marshal(TranscriptRequest{Head: head, Before: before, Limit: limit})
	reply, err := c.socket.roundTrip(ctx, Frame{Type: TypeTranscript, Params: raw})
	if err != nil {
		return fleet.RemoteTranscriptPage{}, err
	}
	if reply.Error != nil {
		return fleet.RemoteTranscriptPage{}, reply.Error
	}
	return fleet.RemoteTranscriptPage{Entries: reply.Entries, Cursor: reply.Cursor}, nil
}

func decodeResult(raw json.RawMessage, out any) error {
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// methodSet forwards typed fleet calls through the generic socket Call.
type methodSet struct {
	call func(context.Context, string, any, any) (uint64, error)
}

func (m methodSet) ClaimSeat(ctx context.Context, holder string, force bool) (bool, error) {
	var res ctl.AttachResult
	_, err := m.call(ctx, ctl.MethodAttach, ctl.AttachParams{Control: true, Holder: holder, Force: force}, &res)
	return res.Control, err
}
func (m methodSet) State(ctx context.Context) (ctl.State, uint64, error) {
	var st ctl.State
	seq, err := m.call(ctx, ctl.MethodState, nil, &st)
	return st, seq, err
}
func (m methodSet) Submit(ctx context.Context, p ctl.SubmitParams) error {
	_, err := m.call(ctx, ctl.MethodSubmit, p, nil)
	return err
}
func (m methodSet) Interrupt(ctx context.Context) (string, error) {
	var res ctl.InterruptResult
	_, err := m.call(ctx, ctl.MethodInterrupt, nil, &res)
	return res.Stopped, err
}
func (m methodSet) ModeCycle(ctx context.Context, back bool) (string, error) {
	var res ctl.ModeResult
	_, err := m.call(ctx, ctl.MethodModeCycle, ctl.ModeCycleParams{Back: back}, &res)
	return res.Mode, err
}
func (m methodSet) ModeSet(ctx context.Context, mode string) (string, error) {
	var res ctl.ModeResult
	_, err := m.call(ctx, ctl.MethodModeSet, ctl.ModeSetParams{Mode: mode}, &res)
	return res.Mode, err
}
func (m methodSet) ToolsSet(ctx context.Context, names []string) (ctl.ToolsSetResult, error) {
	var res ctl.ToolsSetResult
	_, err := m.call(ctx, ctl.MethodToolsSet, ctl.ToolsSetParams{Names: names}, &res)
	return res, err
}
func (m methodSet) Models(ctx context.Context) (ctl.ModelsData, error) {
	var res ctl.ModelsData
	_, err := m.call(ctx, ctl.MethodModelsGet, nil, &res)
	return res, err
}
func (m methodSet) ModelSet(ctx context.Context, model string) (ctl.ModelSetResult, error) {
	var res ctl.ModelSetResult
	_, err := m.call(ctx, ctl.MethodModelSet, ctl.ModelSetParams{Model: model}, &res)
	return res, err
}
func (m methodSet) Settings(ctx context.Context) (ctl.SettingsData, error) {
	var res ctl.SettingsData
	_, err := m.call(ctx, ctl.MethodSettingsGet, nil, &res)
	return res, err
}
func (m methodSet) SettingsSet(ctx context.Context, p ctl.SettingsSetParams) (ctl.SettingsSetResult, error) {
	var res ctl.SettingsSetResult
	_, err := m.call(ctx, ctl.MethodSettingsSet, p, &res)
	return res, err
}
func (m methodSet) Rewind(ctx context.Context, head string) (string, error) {
	var res ctl.RewindResult
	_, err := m.call(ctx, ctl.MethodRewind, ctl.RewindParams{Head: head}, &res)
	return res.Head, err
}
func (m methodSet) QueueRecall(ctx context.Context) (ctl.RecallResult, error) {
	var res ctl.RecallResult
	_, err := m.call(ctx, ctl.MethodQueueRecall, nil, &res)
	return res, err
}
func (m methodSet) Resolve(ctx context.Context, p ctl.ResolveParams) error {
	_, err := m.call(ctx, ctl.MethodResolve, p, nil)
	return err
}
func (m methodSet) AgentsList(ctx context.Context) (ctl.AgentsListResult, error) {
	var res ctl.AgentsListResult
	_, err := m.call(ctx, ctl.MethodAgentsList, nil, &res)
	return res, err
}
func (m methodSet) AgentsStop(ctx context.Context, p ctl.AgentsStopParams) (ctl.AgentsStopResult, error) {
	var res ctl.AgentsStopResult
	_, err := m.call(ctx, ctl.MethodAgentsStop, p, &res)
	return res, err
}
