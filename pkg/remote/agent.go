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
	return &Agent{opts: opts, log: opts.Log, running: make(map[string]context.CancelFunc)}, nil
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
		}
	}
	a.mu.Unlock()
	return nil
}

func (a *Agent) runInstance(ctx context.Context, key string, inst ctl.Instance) {
	// Keep the cancellation registered while disconnected so sync does not
	// start a duplicate runner; the next discovery pass reuses this runner.
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := a.connect(ctx, inst)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.log.Warn("connector disconnected", "session", inst.SessionID, "err", err)
		} else {
			a.log.Info("connector disconnected", "session", inst.SessionID)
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

func (a *Agent) connect(ctx context.Context, inst ctl.Instance) error {
	conn, hello, err := client.Dial(inst.Socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	events := make(chan ctl.Event, 256)
	go conn.Serve(func(ev ctl.Event) {
		select {
		case events <- ev:
		case <-connCtx.Done():
		default:
			connCancel() // fail open: a slow connector reconnects, ajent never wedges
			conn.Close()
		}
	})
	backfillCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	snap, entries, watermark, err := conn.Backfill(backfillCtx)
	cancel()
	if err != nil {
		return err
	}
	header := http.Header{"Authorization": []string{"Bearer " + a.opts.Token}}
	ws, response, err := a.opts.Dialer.DialContext(ctx, a.opts.Server, header)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("connect central swarm: %w", err)
	}
	defer func() { _ = ws.Close() }()
	ws.SetReadLimit(maxFrameBytes)
	_ = ws.SetReadDeadline(time.Now().Add(45 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	transcriptPath := hello.TranscriptPath
	inst.Socket = ""          // never advertise a remote path to the central host
	hello.TranscriptPath = "" // transcript bytes cross only through explicit RPC
	_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
	if err = ws.WriteJSON(Frame{Type: TypeHello, Protocol: Protocol, Instance: &inst, Hello: &hello,
		Backfill: &Backfill{State: snap, Entries: entries, Watermark: watermark}}); err != nil {
		return err
	}
	var registered Frame
	if err = ws.ReadJSON(&registered); err != nil {
		return err
	}
	if registered.Type == TypeError && registered.Error != nil {
		return errors.New(registered.Error.Message)
	}
	if registered.Type != TypeRegistered || registered.SessionID == "" {
		return errors.New("central swarm refused connector registration")
	}
	a.log.Info("remote session registered", "session", registered.SessionID, "native", inst.SessionID)

	writeMu := &sync.Mutex{}
	write := func(frame Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
		return ws.WriteJSON(frame)
	}
	forwardDone := make(chan struct{})
	forwardStop := make(chan struct{})
	go func() {
		defer close(forwardDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case <-forwardStop:
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				if write(Frame{Type: TypeEvent, Event: &ev}) != nil {
					_ = ws.Close()
					return
				}
				if ev.Name == ctl.EventSessionExit {
					_ = write(Frame{Type: TypeUnregister})
					return
				}
			}
		}
	}()
	defer func() {
		close(forwardStop)
		_ = ws.Close()
		<-forwardDone
	}()

	for {
		var frame Frame
		if err := ws.ReadJSON(&frame); err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		_ = ws.SetReadDeadline(time.Now().Add(pongWait))
		switch frame.Type {
		case TypeCall:
			go a.answerCall(connCtx, conn, write, frame)
		case TypeTranscript:
			go a.answerTranscript(connCtx, transcriptPath, write, frame)
		case TypePing:
			_ = write(Frame{Type: TypePong})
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
		if req.Head != "" {
			entries = session.Branch(entries, req.Head)
		}
		reply.Entries = entries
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
