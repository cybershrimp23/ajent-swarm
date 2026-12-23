package remote

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	"github.com/jentfoo/ajent/pkg/client"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

// AgentOptions configures one outbound host connector.
type AgentOptions struct {
	Server   string
	Token    string
	Log      *slog.Logger
	Discover func() ([]ctl.Instance, error)
	Poll     time.Duration
	Dialer   *websocket.Dialer
	// TLSConfig is optional; the system roots are used when nil.
	TLSConfig *tls.Config
}

// Agent discovers local ajent instances and connects them to central swarm.
type Agent struct {
	opts AgentOptions
	log  *slog.Logger

	mu      sync.Mutex
	running map[string]context.CancelFunc
	latest  map[string]ctl.Instance
}

// NewAgent validates connector configuration.
func NewAgent(opts AgentOptions) (*Agent, error) {
	u, err := url.Parse(opts.Server)
	if err != nil || u.Host == "" || (u.Scheme != "wss" && u.Scheme != "ws") {
		return nil, errors.New("agent server must be a ws:// or wss:// URL")
	}
	if u.Scheme == "ws" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return nil, errors.New("plain ws:// is only allowed for loopback development")
	}
	if !strings.HasPrefix(opts.Token, "swa_") {
		return nil, errors.New("agent token must be a host credential beginning with swa_")
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Discover == nil {
		opts.Discover = client.DiscoverLive
	}
	if opts.Poll <= 0 {
		opts.Poll = time.Second
	}
	if opts.Dialer == nil {
		opts.Dialer = &websocket.Dialer{HandshakeTimeout: 15 * time.Second, TLSClientConfig: opts.TLSConfig}
	}
	return &Agent{opts: opts, log: opts.Log, running: make(map[string]context.CancelFunc),
		latest: make(map[string]ctl.Instance)}, nil
}

// Run discovers sessions until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	defer a.stopAll()
	for {
		if err := a.sync(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("remote discovery failed", "err", err)
		}
		timer := time.NewTimer(a.opts.Poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (a *Agent) sync(ctx context.Context) error {
	instances, err := a.opts.Discover()
	if err != nil {
		return err
	}
	live := make(map[string]struct{}, len(instances))
	for _, inst := range instances {
		if inst.SessionID == "" || inst.Token == "" || inst.Socket == "" {
			continue
		}
		key := inst.SessionID + "\x00" + inst.Token
		live[key] = struct{}{}
		a.mu.Lock()
		a.latest[key] = inst
		_, ok := a.running[key]
		if !ok {
			runCtx, cancel := context.WithCancel(ctx)
			a.running[key] = cancel
			a.mu.Unlock()
			go a.runInstance(runCtx, key, inst)
			continue
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	for key, cancel := range a.running {
		if _, ok := live[key]; !ok {
			cancel()
			delete(a.running, key)
			delete(a.latest, key)
		}
	}
	a.mu.Unlock()
	return nil
}

func (a *Agent) runInstance(ctx context.Context, key string, inst ctl.Instance) {
	defer func() {
		a.mu.Lock()
		delete(a.running, key)
		delete(a.latest, key)
		a.mu.Unlock()
	}()
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		a.mu.Lock()
		if latest, ok := a.latest[key]; ok {
			inst = latest
		}
		a.mu.Unlock()
		connectedAt, err := a.connect(ctx, inst)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRemoteSessionExited) {
			return
		}
		if err != nil {
			a.log.Warn("connector disconnected", "session", inst.SessionID, "err", err)
		} else {
			a.log.Info("connector disconnected", "session", inst.SessionID)
		}
		if !connectedAt.IsZero() && time.Since(connectedAt) >= time.Minute {
			backoff = 500 * time.Millisecond
		}
		delay := backoff + time.Duration(rand.Int64N(int64(backoff/2+1)))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

var errRemoteSessionExited = errors.New("remote session already exited")

func (a *Agent) connect(ctx context.Context, inst ctl.Instance) (time.Time, error) {
	conn, hello, err := client.Dial(inst.Socket)
	if err != nil {
		return time.Time{}, err
	}
	defer conn.Close()
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	events := make(chan ctl.Event, 256)
	nativeDone := make(chan error, 1)
	nativeExited := make(chan struct{})
	go func() {
		conn.Serve(func(ev ctl.Event) {
			if ev.Name == ctl.EventSessionExit {
				close(nativeExited)
			}
			select {
			case events <- ev:
			case <-connCtx.Done():
			default:
				connCancel() // fail open: a slow connector reconnects, ajent never wedges
				conn.Close()
			}
		})
		nativeDone <- conn.Err()
	}()
	backfillCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	snap, entries, watermark, err := conn.Backfill(backfillCtx)
	cancel()
	if err != nil {
		return time.Time{}, err
	}
	bounded, err := fleet.BoundRemoteBackfill(fleet.RemoteBackfill{
		State: snap, Entries: entries, Watermark: watermark,
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("bound registration backfill: %w", err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + a.opts.Token}}
	ws, response, err := a.opts.Dialer.DialContext(ctx, a.opts.Server, header)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("connect central swarm: %w", err)
	}
	defer func() { _ = ws.Close() }()
	ws.SetReadLimit(maxFrameBytes)
	_ = ws.SetReadDeadline(time.Now().Add(45 * time.Second))
	transcriptPath := hello.TranscriptPath
	inst.Socket = ""          // never advertise a remote path to the central host
	hello.TranscriptPath = "" // transcript bytes cross only through explicit RPC
	_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
	if err = ws.WriteJSON(Frame{Type: TypeHello, Protocol: Protocol, Instance: &inst, Hello: &hello,
		Backfill: &Backfill{State: bounded.State, Entries: bounded.Entries,
			Watermark: bounded.Watermark, Cursor: bounded.Cursor}}); err != nil {
		return time.Time{}, fmt.Errorf("write registration backfill (%d entries): %w", len(bounded.Entries), err)
	}
	for {
		var registered Frame
		if err = ws.ReadJSON(&registered); err != nil {
			return time.Time{}, fmt.Errorf("read registration reply: %w", err)
		}
		if registered.Type == TypePing {
			_ = ws.WriteJSON(Frame{Type: TypePong})
			continue
		}
		if registered.Type == TypeError && registered.Error != nil {
			if strings.Contains(registered.Error.Message, errRemoteSessionExited.Error()) {
				return time.Time{}, errRemoteSessionExited
			}
			return time.Time{}, errors.New(registered.Error.Message)
		}
		if registered.Type != TypeRegistered || registered.SessionID == "" {
			return time.Time{}, errors.New("central swarm refused connector registration")
		}
		a.log.Info("remote session registered", "session", registered.SessionID, "native", inst.SessionID)
		break
	}

	connectedAt := time.Now()
	writeMu := &sync.Mutex{}
	write := func(frame Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
		return ws.WriteJSON(frame)
	}
	type readResult struct {
		frame Frame
		err   error
	}
	incoming := make(chan readResult, 16)
	go func() {
		for {
			var frame Frame
			err := ws.ReadJSON(&frame)
			select {
			case incoming <- readResult{frame: frame, err: err}:
			case <-connCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	forwardDone := make(chan struct{})
	forwardErr := make(chan error, 1)
	forwardExited := make(chan struct{})
	go func() {
		defer close(forwardDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case ev := <-events:
				if err := write(Frame{Type: TypeEvent, Event: &ev}); err != nil {
					forwardErr <- fmt.Errorf("forward %s: %w", ev.Name, err)
					_ = ws.Close()
					return
				}
				if ev.Name == ctl.EventSessionExit {
					close(forwardExited)
					if err := write(Frame{Type: TypeUnregister}); err != nil {
						forwardErr <- err
					}
					return
				}
			}
		}
	}()
	defer func() {
		connCancel()
		_ = ws.Close()
		<-forwardDone
	}()

	for {
		select {
		case <-ctx.Done():
			return connectedAt, nil
		case err := <-nativeDone:
			select {
			case <-forwardExited:
				return connectedAt, nil
			case <-nativeExited:
				// The exit event was decoded but its forwarder may still be
				// writing. Give that ordered write a brief chance to finish.
				select {
				case <-forwardExited:
					return connectedAt, nil
				case <-time.After(5 * time.Second):
					return time.Time{}, errors.New("local ajent exited before its exit event was forwarded")
				case err := <-forwardErr:
					return time.Time{}, err
				}
			default:
			}
			if err == nil {
				err = io.EOF
			}
			return time.Time{}, fmt.Errorf("local ajent control socket closed: %w", err)
		case err := <-forwardErr:
			return time.Time{}, err
		case result := <-incoming:
			if result.err != nil {
				if errors.Is(result.err, io.EOF) || ctx.Err() != nil {
					return connectedAt, nil
				}
				return time.Time{}, fmt.Errorf("read central connector: %w", result.err)
			}
			frame := result.frame
			_ = ws.SetReadDeadline(time.Now().Add(pongWait))
			switch frame.Type {
			case TypeCall:
				go a.answerCall(connCtx, conn, write, frame)
			case TypeTranscript:
				go a.answerTranscript(connCtx, transcriptPath, write, frame)
			case TypePing:
				if err := write(Frame{Type: TypePong}); err != nil {
					return time.Time{}, err
				}
			case TypePong:
			case TypeError:
				if frame.Error != nil {
					a.log.Warn("central connector error", "err", frame.Error.Message)
				}
			default:
				_ = write(Frame{Type: TypeError, ID: frame.ID,
					Error: ctl.Errf(ctl.CodeBadRequest, "unknown central frame %q", frame.Type)})
			}
		}
	}
}

func (a *Agent) answerCall(ctx context.Context, conn *client.Conn, write func(Frame) error, frame Frame) {
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var params any
	if len(frame.Params) > 0 {
		params = frame.Params
	}
	var raw json.RawMessage
	seq, err := conn.Call(callCtx, frame.Method, params, &raw)
	reply := Frame{Type: TypeReply, ID: frame.ID, Seq: seq, Result: raw}
	if err != nil {
		var wire *ctl.Error
		if errors.As(err, &wire) {
			reply.Error, reply.Result = wire, nil
		} else {
			reply.Error = ctl.Errf(ctl.CodeUnexpected, "%v", err)
		}
	}
	_ = write(reply)
}

func (a *Agent) answerTranscript(ctx context.Context, path string, write func(Frame) error, frame Frame) {
	reply := Frame{Type: TypeTranscriptReply, ID: frame.ID, Entries: []session.Entry{}}
	if path == "" {
		reply.Error = ctl.Errf(ctl.CodeUnavailable, "session recording is off")
		_ = write(reply)
		return
	}
	var req TranscriptRequest
	if len(frame.Params) > 0 {
		if err := json.Unmarshal(frame.Params, &req); err != nil {
			reply.Error = ctl.Errf(ctl.CodeBadRequest, "invalid transcript request")
			_ = write(reply)
			return
		}
	}
	entries, _, err := session.Read(path)
	if err == nil {
		page := fleet.PageRemoteTranscript(entries, req.Head, req.Before, req.Limit)
		reply.Entries = page.Entries
		reply.Cursor = page.Cursor
	} else {
		reply.Error = ctl.Errf(ctl.CodeUnexpected, "reading transcript: %v", err)
	}
	_ = write(reply)
}

func (a *Agent) stopAll() {
	a.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(a.running))
	for key, cancel := range a.running {
		cancels = append(cancels, cancel)
		delete(a.running, key)
	}
	a.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}
