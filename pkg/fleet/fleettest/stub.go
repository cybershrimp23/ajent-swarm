// Package fleettest provides a stub ajent control-socket server for tests
// that exercise fleet consumers: hello, snapshots, backfill through a real
// transcript file, seat semantics and scripted event fanout.
package fleettest

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/paths"
	"github.com/jentfoo/ajent/pkg/session"
)

// Entry is the transcript-entry shape writers hand to WriteTranscript, a thin
// alias so tests need no second import.
type Entry = session.Entry

// stubWorkspace is where every stub claims to run.
const stubWorkspace = "/repo"

// defaultTranscript is the recording every stub serves unless Options names
// its own.
const defaultTranscript = "transcript.jsonl"

// Options configures one stub at creation.
type Options struct {
	SessionID string
	Name      string
	Token     string // writer token, a fixed default when empty
	PID       int    // hello pid override, this process when zero
	Refuses   bool   // attach with control always refuses, seat-held
	Oneshot   bool   // a one-shot run: the record marks it, hello is neither interactive nor serve
	// Transcript names this stub's transcript file inside home, distinct
	// names keep sibling stubs from truncating each other's recordings.
	Transcript string
	// Entries seed the transcript before the stub accepts a connection. A
	// caller whose registry record already exists, one a launched child
	// wrote, is racing its attach backfill otherwise: the first backfill must
	// see these, never an empty file.
	Entries []Entry
}

// RecordedRequest is one request the stub received beside its raw params.
type RecordedRequest struct {
	Method string
	Params json.RawMessage
}

// Stub is a minimal ajent serving session bound under <home>/control.
type Stub struct {
	ln        net.Listener
	home      string
	sessionID string
	name      string
	token     string
	protocol  int
	pid       int
	oneshot   bool

	mu       sync.Mutex
	seq      uint64 // one number space per session lifetime
	snap     ctl.State
	recordTo string // transcript file hello and backfill name
	heldBy   string // holder name while the seat is claimed, "" otherwise
	heldConn *stubConn
	refuse   bool
	conns    map[*stubConn]struct{}
	dials    int // served hellos, so tests count dials

	holdMethod string        // method whose next request parks, "" once the hold lifts
	holdParked chan struct{} // closed once the held request waits
	holdGate   chan struct{} // the held request blocks here until Release

	refuseScript map[string]*ctl.Error  // scripted per-method refusals
	refuseLeft   map[string]int         // remaining bound refusals per method
	resultScript map[string]any         // scripted success payloads
	onSubmit     func(ctl.SubmitParams) // fires after a submit request is recorded
	requests     []RecordedRequest
}

// New binds a stub's socket under home and starts accepting. Home must be an
// absolute path, since ajent resolves anything else against the process cwd.
// Callers still write the registry record when they want discovery to see it.
func New(t *testing.T, home string, opts Options) *Stub {
	t.Helper()
	if !filepath.IsAbs(home) {
		t.Fatalf("stub needs an absolute AJENT_HOME (isolate it first), got %q", home)
	}
	if opts.SessionID == "" {
		opts.SessionID = "01STUBSESSION00000000"
	}
	if opts.Token == "" {
		opts.Token = "token1234"
	}
	recordTo := filepath.Join(home, defaultTranscript)
	if opts.Transcript != "" {
		recordTo = filepath.Join(home, opts.Transcript)
	}
	writeTranscript(t, recordTo, opts.Entries) // before the listener: no attach reads an empty seed
	dir := filepath.Join(home, paths.ControlDirName, opts.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, opts.Token+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	pid := opts.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	f := &Stub{
		pid:          pid,
		ln:           ln,
		home:         home,
		sessionID:    opts.SessionID,
		name:         opts.Name,
		token:        opts.Token,
		protocol:     ctl.Protocol,
		recordTo:     recordTo,
		conns:        make(map[*stubConn]struct{}),
		refuse:       opts.Refuses,
		oneshot:      opts.Oneshot,
		refuseScript: make(map[string]*ctl.Error),
		refuseLeft:   make(map[string]int),
		resultScript: make(map[string]any),
	}
	f.snap.Session.ID = f.sessionID
	f.snap.Session.Name = opts.Name
	if len(opts.Entries) > 0 { // the head is the newest entry on the branch
		f.snap.Head = opts.Entries[len(opts.Entries)-1].ID
	}
	f.snap.Workspace = stubWorkspace
	f.snap.Cwd = "/repo"

	go f.acceptLoop()
	return f
}

// WriteRegistry publishes the discovery record, pid must answer signal zero.
func (f *Stub) WriteRegistry(t *testing.T, pid int, startedAt time.Time) {
	t.Helper()
	b, err := json.Marshal(ctl.Instance{
		SessionID:   f.sessionID,
		SessionName: f.name,
		Workspace:   f.snap.Workspace,
		StartedAt:   startedAt.UnixMilli(),
		PID:         pid,
		Token:       f.token,
		Socket:      f.Path(),
		Oneshot:     f.oneshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(f.home, paths.ControlDirName, f.sessionID, f.token+".json")
	if err := os.WriteFile(record, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(record) })
}

// RemoveRegistry retracts the discovery record, like a torn-down instance.
func (f *Stub) RemoveRegistry() {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = os.Remove(filepath.Join(f.home, paths.ControlDirName, f.sessionID, f.token+".json"))
}

// Home reports the ajent home the stub bound under, so sibling stubs share
// one home and discovery scans read the same directory.
func (f *Stub) Home() string { return f.home }

// SetSnapshot configures what state.get answers, head included.
func (f *Stub) SetSnapshot(snap ctl.State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap.Session.ID = f.sessionID
	snap.Session.Name = f.name
	f.snap = snap
}

// WriteTranscript records entries to the stub's file and moves the head there.
func (f *Stub) WriteTranscript(t *testing.T, entries ...Entry) {
	t.Helper()
	f.mu.Lock()
	path := f.recordTo
	f.mu.Unlock()
	writeTranscript(t, path, entries)

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(entries) > 0 { // the head is the newest entry on the branch
		f.snap.Head = entries[len(entries)-1].ID
	}
}

// writeTranscript replaces one transcript file's content with entries.
func writeTranscript(t *testing.T, path string, entries []Entry) {
	t.Helper()
	var buf []byte
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf = append(buf, line...)
		buf = append(buf, '\n')
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Broadcast stamps one event and writes it to every live connection.
func (f *Stub) Broadcast(name string, data any) ctl.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	ev := ctl.NewEvent(name, f.seq, data)
	for c := range f.conns {
		_ = c.enc.Encode(ev)
	}
	return ev
}

// DropConns severs every open connection without an exit event.
func (f *Stub) DropConns() {
	f.mu.Lock()
	conns := bulk.MapKeysSlice(f.conns)
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.conn.Close()
	}
}

// Exit broadcasts session.exit and closes everything, like a served run ending.
func (f *Stub) Exit(reason string) {
	f.Broadcast(ctl.EventSessionExit, ctl.SessionExitData{Reason: reason})
	f.DropConns()
}

// DialCount reports how many hellos the stub has served.
func (f *Stub) DialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

// SeatHolder names the current seat holder, empty when none.
func (f *Stub) SeatHolder() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heldBy
}

// SessionID names the session every connection of this stub serves.
func (f *Stub) SessionID() string { return f.sessionID }

// Path reports the socket path this stub listens on.
func (f *Stub) Path() string { return f.ln.Addr().String() }

// Refuse scripts one method to always answer this coded refusal, before any
// seat check, so consumers can test their error mapping per code.
func (f *Stub) Refuse(method, code, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuseScript[method] = &ctl.Error{Code: code, Message: message}
}

// RefuseTimes scripts one method to answer this coded refusal for its next
// times requests, then serve normally again.
func (f *Stub) RefuseTimes(method, code, message string, times int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuseScript[method] = &ctl.Error{Code: code, Message: message}
	f.refuseLeft[method] = times
}

// Result scripts one method's success payload, the default reply is empty.
func (f *Stub) Result(method string, result any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resultScript[method] = result
}

// Hold parks the next request for method until Release lets it through, so a
// test can act on a consumer's connection that is live but mid-handshake. The
// returned channel closes once that request waits.
func (f *Stub) Hold(method string) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdMethod = method
	f.holdParked = make(chan struct{})
	return f.holdParked
}

// Release lets the held request answer per the scripted rules like any other,
// and lifts the hold.
func (f *Stub) Release() {
	f.mu.Lock()
	gate := f.holdGate
	f.holdMethod, f.holdParked, f.holdGate = "", nil, nil
	f.mu.Unlock()
	if gate != nil {
		close(gate)
	}
}

// gate parks the held method's first request on the channel it returns, nil
// when nothing holds the method or a request already waits.
func (f *Stub) gate(method string) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holdMethod != method || f.holdGate != nil {
		return nil
	}
	f.holdGate = make(chan struct{})
	close(f.holdParked)
	return f.holdGate
}

// OnSubmit registers fn to run whenever the stub serves a submit request,
// fired from the connection's serve loop once that request's reply is on the
// wire, so a hook reacting with Exit still lets the round trip complete.
func (f *Stub) OnSubmit(fn func(ctl.SubmitParams)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onSubmit = fn
}

// Received returns every request the stub has served, oldest first.
func (f *Stub) Received() []RecordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *Stub) acceptLoop() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.serveConn(conn)
	}
}

// stubConn is one controller connection the stub serves.
type stubConn struct {
	s    *Stub
	conn net.Conn
	enc  *ctl.Encoder
}

func (f *Stub) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	c := &stubConn{s: f, conn: conn, enc: ctl.NewEncoder(conn)}

	f.mu.Lock()
	f.seq++
	helloSeq := f.seq
	f.dials++
	f.conns[c] = struct{}{}
	transcript := f.recordTo
	f.mu.Unlock()

	err := c.enc.Encode(ctl.NewEvent(ctl.EventHello, helloSeq, ctl.Hello{
		Protocol:       f.protocol,
		Session:        ctl.Session{ID: f.sessionID},
		Workspace:      stubWorkspace,
		Cwd:            "/repo",
		Serve:          !f.oneshot,
		PID:            f.pid,
		TranscriptPath: transcript,
		Token:          f.token,
	}))
	if err != nil {
		return
	}

	dec := ctl.NewDecoder(conn)
	for {
		var req ctl.Request
		if err := dec.Decode(&req); err != nil {
			f.mu.Lock()
			delete(f.conns, c)
			if f.heldConn == c { // EOF releases the seat immediately
				f.heldBy = ""
				f.heldConn = nil
			}
			f.mu.Unlock()
			return
		}
		if !c.handle(req) {
			return
		}
	}
}

// handle answers one request, false closes the connection. Submit hooks fire
// after the reply is encoded: a real ajent answers /exit before ending.
func (c *stubConn) handle(req ctl.Request) bool {
	if req.Method != ctl.MethodSubmit {
		return c.dispatch(req)
	}
	sent := c.dispatch(req)
	c.s.fireSubmit(req.Params)
	return sent
}

// dispatch answers one request per the stub's rules, false closes the conn.
func (c *stubConn) dispatch(req ctl.Request) bool {
	if gate := c.s.gate(req.Method); gate != nil {
		<-gate
	}
	if rp, ok := c.s.scripted(req); ok {
		return c.reply(rp)
	}
	switch req.Method {
	case ctl.MethodState:
		c.s.mu.Lock()
		snap := c.s.snap
		c.s.seq++
		seq := c.s.seq
		c.s.mu.Unlock()
		return c.reply(ctl.Reply{ID: req.ID, Seq: seq, Result: ctl.EncodeData(snap)})

	case ctl.MethodAttach:
		var p ctl.AttachParams
		_ = json.Unmarshal(req.Params, &p)
		if p.Control && c.oneshotRefusal(req) { // the seat never grants on a one-shot
			return true
		}
		if !c.attach(p) {
			c.s.mu.Lock()
			seq := c.s.seq
			holder := c.s.heldBy
			c.s.mu.Unlock()
			return c.reply(ctl.Reply{ID: req.ID, Seq: seq,
				Error: ctl.Errf(ctl.CodeSeatHeld, "seat held by %s", holder)})
		}
		return c.reply(ctl.Reply{ID: req.ID,
			Result: ctl.EncodeData(ctl.AttachResult{Control: true})})

	case ctl.MethodSubmit:
		// a one-shot serves steering submits with no seat to claim, like ajent
		if !c.s.oneshot && !c.requireSeat(req) {
			return true
		}
		var p ctl.SubmitParams
		_ = json.Unmarshal(req.Params, &p)
		c.s.mu.Lock()
		seq := c.s.seq
		c.s.mu.Unlock()
		return c.reply(ctl.Reply{ID: req.ID, Seq: seq})

	case ctl.MethodInterrupt, ctl.MethodModeCycle,
		ctl.MethodQueueRecall, ctl.MethodRewind,
		ctl.MethodResolve:
		if c.oneshotRefusal(req) || !c.requireSeat(req) {
			return true
		}
		c.s.mu.Lock()
		seq := c.s.seq
		c.s.mu.Unlock()
		return c.reply(ctl.Reply{ID: req.ID, Seq: seq})

	case ctl.MethodAgentsStop: // stops serialize inside the sub-agent manager
		if c.oneshotRefusal(req) || !c.requireSeat(req) {
			return true
		}
		c.s.mu.Lock()
		seq := c.s.seq
		c.s.mu.Unlock()
		// the stub holds no jobs, so the default reply cancels none
		return c.reply(ctl.Reply{ID: req.ID, Seq: seq,
			Result: ctl.EncodeData(ctl.AgentsStopResult{})})

	case ctl.MethodAgentsList: // answers any connection, like state.get
		c.s.mu.Lock()
		seq := c.s.seq
		c.s.mu.Unlock()
		return c.reply(ctl.Reply{ID: req.ID, Seq: seq,
			Result: ctl.EncodeData(ctl.AgentsListResult{Jobs: []ctl.AgentJob{}})})

	default:
		return c.reply(ctl.Reply{ID: req.ID,
			Error: ctl.Errf(ctl.CodeUnknownMethod, "unknown method %q", req.Method)})
	}
}

// requireSeat answers an observer refusal when this connection holds no seat.
func (c *stubConn) requireSeat(req ctl.Request) bool {
	c.s.mu.Lock()
	held := c.s.heldConn == c
	seq := c.s.seq
	c.s.mu.Unlock()
	if held {
		return true
	}
	c.reply(ctl.Reply{ID: req.ID, Seq: seq,
		Error: ctl.Errf(ctl.CodeObserver, "observers cannot write")})
	return false
}

// oneshotRefusal answers ajent's one-shot refusal for a seat verb; false when
// the stub is no one-shot.
func (c *stubConn) oneshotRefusal(req ctl.Request) bool {
	if !c.s.oneshot {
		return false
	}
	c.s.mu.Lock()
	seq := c.s.seq
	c.s.mu.Unlock()
	c.reply(ctl.Reply{ID: req.ID, Seq: seq,
		Error: ctl.Errf(ctl.CodeUnavailable, "one-shot run: only submit steering is served")})
	return true
}

// scripted answers a request whose reply the test fixed, recording it first.
func (f *Stub) scripted(req ctl.Request) (ctl.Reply, bool) {
	var reply ctl.Reply
	f.mu.Lock()
	f.requests = append(f.requests, RecordedRequest{Method: req.Method, Params: req.Params})
	if err, ok := f.refuseScript[req.Method]; ok {
		reply.Error = err
		if n := f.refuseLeft[req.Method]; n > 0 { // a bounded refusal lifts itself
			if n == 1 {
				delete(f.refuseScript, req.Method)
				delete(f.refuseLeft, req.Method)
			} else {
				f.refuseLeft[req.Method] = n - 1
			}
		}
	} else if res, ok := f.resultScript[req.Method]; ok {
		reply.Result = ctl.EncodeData(res)
	} else {
		f.mu.Unlock()
		return ctl.Reply{}, false
	}
	reply.ID, reply.Seq = req.ID, f.seq
	f.mu.Unlock()
	return reply, true
}

// fireSubmit runs the submit hook once the request's answer hit the wire.
func (f *Stub) fireSubmit(params json.RawMessage) {
	f.mu.Lock()
	hook := f.onSubmit
	f.mu.Unlock()
	if hook == nil {
		return
	}
	var p ctl.SubmitParams
	_ = json.Unmarshal(params, &p)
	hook(p)
}

// attach applies the seat rules, false refuses with seat-held.
func (c *stubConn) attach(p ctl.AttachParams) bool {
	f := c.s
	f.mu.Lock()
	defer f.mu.Unlock()

	if p.Control && f.refuse {
		return false // scripted: even a forced claim is refused
	}
	if !p.Control {
		return true // observer attach always succeeds
	}
	if f.heldConn == nil || f.heldConn == c {
		f.heldBy = p.Holder
		f.heldConn = c
		return true
	}
	if !p.Force {
		return false
	}
	from := f.heldBy // forced takeover announces itself to every connection
	if from == "" {
		from = "controller"
	}
	f.heldBy = p.Holder
	f.heldConn = c
	f.seq++
	ev := ctl.NewEvent(ctl.EventSeatLost, f.seq, ctl.SeatLostData{From: from, To: p.Holder})
	for other := range f.conns {
		_ = other.enc.Encode(ev)
	}
	return true
}

func (c *stubConn) reply(rp ctl.Reply) bool {
	return c.enc.Encode(rp) == nil
}
