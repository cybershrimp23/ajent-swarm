package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

// SpawnedByRemote marks a session supplied by an outbound connector.
const SpawnedByRemote = "remote"

// ErrRemoteUnsupported reports an operation that would otherwise run on the
// central host instead of the remote session's host.
var ErrRemoteUnsupported = errors.New("operation is unavailable for remote sessions")

// RemoteHost identifies the authenticated connector, never a caller-supplied host.
type RemoteHost struct {
	ID   string
	Name string
}

// RemoteRecord is the stable mapping between connector and swarm identities.
type RemoteRecord struct {
	HostID        string
	HostName      string
	NativeID      string
	InstanceToken string
	SessionID     string
	SessionName   string
	Workspace     string
	Model         string
	PID           int
	StartedAt     int64
	State         string
	Detail        string
	Oneshot       bool
	ExitedAt      int64
}

// RemoteBackfill is produced on the remote host, where its transcript lives.
type RemoteBackfill struct {
	State     ctl.State
	Entries   []session.Entry
	Watermark uint64
	Cursor    string
}

// RemoteTranscriptPage is one bounded read from the connector's transcript.
type RemoteTranscriptPage struct {
	Entries []session.Entry
	Cursor  string
}

// RemoteControl is one connector-backed control connection.
type RemoteControl interface {
	ControlConn
	Hello() ctl.Hello
	Transcript(ctx context.Context, head, before string, limit int) (RemoteTranscriptPage, error)
}

type remoteInstanceKey struct {
	hostID string
	native string
	token  string
}

type msgRemoteAttach struct {
	conn     RemoteControl
	backfill RemoteBackfill
	reply    chan error
}

type msgRemoteDisconnect struct{ conn RemoteControl }

type msgRemoteEntries struct {
	before string
	limit  int
	reply  chan entriesPage
}

// AttachRemote registers or reconnects one authenticated remote instance.
// The connector has already performed backfill on its own filesystem.
func (m *Manager) AttachRemote(host RemoteHost, inst ctl.Instance, conn RemoteControl, backfill RemoteBackfill) (string, error) {
	var err error
	backfill, err = BoundRemoteBackfill(backfill)
	if err != nil {
		return "", err
	}
	if m.ctx == nil {
		return "", errors.New("manager is not started")
	}
	if host.ID == "" || inst.SessionID == "" || inst.Token == "" || conn == nil {
		return "", errors.New("invalid remote registration")
	}
	if backfill.State.Session.ID != "" && backfill.State.Session.ID != inst.SessionID {
		return "", errors.New("remote backfill session does not match registration")
	}
	key := remoteInstanceKey{hostID: host.ID, native: inst.SessionID, token: inst.Token}

	m.mu.Lock()
	publicID := m.remoteIDs[key]
	if publicID == "" {
		publicID, err = newRemoteSessionID()
		if err != nil {
			m.mu.Unlock()
			return "", err
		}
		m.remoteIDs[key] = publicID
	}
	actorKey := actorKey{sessionID: publicID, token: inst.Token, hostID: host.ID}
	a := m.actors[actorKey]
	if a != nil {
		select {
		case <-a.done:
			a = nil
		default:
		}
	}
	if a == nil {
		a = newSessionActor(m, inst)
		m.actors[actorKey] = a
		a.key = actorKey
		a.remote = true
		a.hostID, a.hostName, a.nativeID = host.ID, host.Name, inst.SessionID
		a.state = ChildReconnecting
		a.detail = "waiting for connector"
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			a.remoteRun()
		}()
	}
	m.mu.Unlock()

	if a.status.Load().State == ChildExited {
		return "", errors.New("remote session already exited")
	}
	reply := make(chan error, 1)
	select {
	case a.mailbox <- msgRemoteAttach{conn: conn, backfill: backfill, reply: reply}:
	case <-m.ctx.Done():
		return "", m.ctx.Err()
	case <-a.done:
		return "", errShuttingDown
	}
	select {
	case err := <-reply:
		if err != nil {
			return "", err
		}
		return publicID, nil
	case <-m.ctx.Done():
		return "", m.ctx.Err()
	case <-a.done:
		return "", errShuttingDown
	}
}

// RestoreRemote rebuilds a disconnected roster entry after central restart.
func (m *Manager) RestoreRemote(rec RemoteRecord) error {
	if m.ctx == nil || rec.HostID == "" || rec.NativeID == "" || rec.InstanceToken == "" || rec.SessionID == "" {
		return errors.New("invalid remote record")
	}
	key := remoteInstanceKey{hostID: rec.HostID, native: rec.NativeID, token: rec.InstanceToken}
	actorKey := actorKey{sessionID: rec.SessionID, token: rec.InstanceToken, hostID: rec.HostID}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.actors[actorKey]; ok {
		return nil
	}
	inst := ctl.Instance{SessionID: rec.NativeID, SessionName: rec.SessionName,
		Workspace: rec.Workspace, Model: rec.Model, PID: rec.PID,
		Token: rec.InstanceToken, StartedAt: rec.StartedAt, Oneshot: rec.Oneshot}
	a := newSessionActor(m, inst)
	a.key = actorKey
	a.remote = true
	a.hostID, a.hostName, a.nativeID = rec.HostID, rec.HostName, rec.NativeID
	a.state, a.detail = ChildReconnecting, rec.Detail
	if rec.ExitedAt != 0 {
		a.state = ChildExited
		a.exitedAt = rec.ExitedAt
	}
	if a.detail == "" {
		a.detail = "connector is offline"
	}
	a.refreshStatus()
	m.actors[actorKey] = a
	m.remoteIDs[key] = rec.SessionID
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		a.remoteRun()
	}()
	return nil
}

// DisconnectRemote marks transport loss, never session exit.
func (m *Manager) DisconnectRemote(hostID, nativeID, token string, conn RemoteControl) {
	a := m.remoteActor(hostID, nativeID, token)
	if a == nil {
		return
	}
	select {
	case a.mailbox <- msgRemoteDisconnect{conn: conn}:
	case <-a.done:
	case <-time.After(time.Second):
	}
}

// RemoveRemote forgets an explicitly exited session or a revoked host.
func (m *Manager) RemoveRemote(hostID, nativeID, token string) {
	a := m.remoteActor(hostID, nativeID, token)
	if a == nil {
		return
	}
	m.mu.Lock()
	delete(m.actors, a.key)
	delete(m.remoteIDs, remoteInstanceKey{hostID: hostID, native: nativeID, token: token})
	gone := m.orphanLocked(a.key)
	m.mu.Unlock()
	for _, sub := range gone {
		if sub.retire() {
			sub.fireDrop()
		}
	}
	a.cancel()
}

// RemoveHost disconnects every session belonging to one revoked connector.
func (m *Manager) RemoveHost(hostID string) {
	m.mu.Lock()
	actors := make([]*sessionActor, 0)
	for _, a := range m.actors {
		if a.remote && a.hostID == hostID {
			actors = append(actors, a)
		}
	}
	m.mu.Unlock()
	for _, a := range actors {
		m.RemoveRemote(a.hostID, a.nativeID, a.key.token)
	}
}

// RemoteRecord returns the stable persisted identity for one public session.
func (m *Manager) RemoteRecord(sessionID string) (RemoteRecord, bool) {
	a := m.route(sessionID)
	if a == nil || !a.remote {
		return RemoteRecord{}, false
	}
	st := a.status.Load()
	return RemoteRecord{HostID: a.hostID, HostName: a.hostName, NativeID: a.nativeID,
		InstanceToken: a.key.token, SessionID: sessionID, SessionName: st.Name,
		Workspace: st.Workspace, Model: st.Model, PID: st.PID, StartedAt: a.inst.StartedAt,
		State: st.State, Detail: st.Detail, Oneshot: st.Oneshot, ExitedAt: st.ExitedAt}, true
}

// IsRemote reports whether public sessionID belongs to a connector.
func (m *Manager) IsRemote(sessionID string) bool {
	a := m.route(sessionID)
	return a != nil && a.remote
}

func (m *Manager) remoteActor(hostID, nativeID, token string) *sessionActor {
	m.mu.Lock()
	defer m.mu.Unlock()
	publicID := m.remoteIDs[remoteInstanceKey{hostID: hostID, native: nativeID, token: token}]
	return m.actors[actorKey{sessionID: publicID, token: token, hostID: hostID}]
}

// BoundRemoteBackfill limits registration to the same newest tail an init
// carries. Older entries load through paged connector RPC on demand.
func BoundRemoteBackfill(backfill RemoteBackfill) (RemoteBackfill, error) {
	const maxBackfillBytes = 2 << 20
	entries := backfill.Entries
	start := len(entries)
	used := 0
	for start > 0 {
		entry := entries[start-1]
		encoded, err := json.Marshal(entry)
		if err != nil {
			return RemoteBackfill{}, err
		}
		// Always keep the newest entry, full fidelity. A single oversized
		// entry is fetched through history RPC instead of blocking registration.
		if start < len(entries) && used+len(encoded)+1 > maxBackfillBytes {
			break
		}
		if start == len(entries) && len(encoded)+1 > maxBackfillBytes {
			start--
			break
		}
		start--
		used += len(encoded) + 1
		if start == 0 || used >= maxBackfillBytes || len(entries)-start >= initMaxEntries {
			break
		}
	}
	backfill.Entries = slices.Clone(entries[start:])
	if start > 0 {
		backfill.Cursor = entries[start].ID
	}
	return backfill, nil
}

// PageRemoteTranscript returns one newest-first walk in oldest-first order.
func PageRemoteTranscript(entries []session.Entry, head, before string, limit int) RemoteTranscriptPage {
	if head != "" {
		entries = session.Branch(entries, head)
	}
	end := len(entries)
	if before != "" {
		end = slices.IndexFunc(entries, func(entry session.Entry) bool { return entry.ID == before })
		if end < 0 {
			return RemoteTranscriptPage{Entries: []session.Entry{}}
		}
	}
	start := 0
	if limit >= 0 {
		if limit == 0 {
			limit = 200
		}
		limit = min(limit, 500)
		start = max(0, end-limit)
	}
	page := slices.Clone(entries[start:end])
	var cursor string
	if start > 0 && len(page) > 0 {
		cursor = page[0].ID
	}
	return RemoteTranscriptPage{Entries: page, Cursor: cursor}
}

func newRemoteSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("mint remote session id: %w", err)
	}
	return "rem_" + hex.EncodeToString(raw[:]), nil
}

func (a *sessionActor) remoteRun() {
	defer close(a.done)
	for a.ctx.Err() == nil {
		var done <-chan struct{}
		if a.conn != nil {
			done = a.conn.Done()
		}
		select {
		case <-a.ctx.Done():
			a.closeConn()
			return
		case <-done:
			a.drainRemoteUpstream()
			if a.state != ChildExited {
				a.closeConn()
				a.publishChild(ChildReconnecting, "connector connection lost")
			}
		case msg := <-a.mailbox:
			if attach, ok := msg.(msgRemoteAttach); ok {
				a.attachRemote(attach)
				continue
			}
			if disconnect, ok := msg.(msgRemoteDisconnect); ok {
				if disconnect.conn == a.conn {
					a.closeConn()
					if a.state != ChildExited {
						a.publishChild(ChildReconnecting, "connector disconnected")
					}
				}
				continue
			}
			if entries, ok := msg.(msgRemoteEntries); ok {
				a.handleRemoteEntries(entries)
				continue
			}
			a.handle(msg)
		}
	}
}

func (a *sessionActor) drainRemoteUpstream() {
	var deferred []actorMsg
	for {
		select {
		case msg := <-a.mailbox:
			if upstream, ok := msg.(msgUpstream); ok {
				a.handle(upstream)
				continue
			}
			deferred = append(deferred, msg)
		default:
			for _, msg := range deferred {
				a.mailbox <- msg
			}
			return
		}
	}
}

func (a *sessionActor) handleRemoteEntries(msg msgRemoteEntries) {
	if a.conn == nil {
		msg.reply <- entriesPage{entries: []ctl.Entry{}, err: notReady()}
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, backfillWait)
	defer cancel()
	head := ""
	if a.view != nil {
		head = a.view.head
	}
	page, err := a.remoteTranscriptPage(ctx, head, msg.before, msg.limit)
	if err != nil {
		msg.reply <- entriesPage{entries: []ctl.Entry{}, err: err}
		return
	}
	out := make([]ctl.Entry, len(page.Entries))
	for i, entry := range page.Entries {
		out[i] = ctl.Entry{ID: entry.ID, ParentID: entry.ParentID,
			Type: string(entry.Type), TS: entry.TS, Data: entry.Data}
	}
	msg.reply <- entriesPage{entries: out, cursor: page.Cursor}
}

func (a *sessionActor) attachRemote(attach msgRemoteAttach) {
	if a.state == ChildExited {
		attach.reply <- errors.New("remote session already exited")
		return
	}
	a.closeConn()
	a.conn = attach.conn
	a.remoteInit = &attach.backfill
	a.gen++
	gen := a.gen
	go attach.conn.Serve(func(ev ctl.Event) {
		select {
		case a.mailbox <- msgUpstream{gen: gen, ev: ev}:
		default:
			attach.conn.Close()
		}
	})
	if err := a.prepare(attach.conn, attach.conn.Hello()); err != nil {
		a.closeConn()
		a.publishChild(ChildReconnecting, err.Error())
		attach.reply <- err
		return
	}
	a.backoff = a.mgr.dialBackoffBase
	// Existing viewers rebuild before any event from the replacement stream.
	for _, sub := range a.hub.snapshot() {
		sub.publishFrame(a.buildInit())
	}
	a.flushPending()
	a.publishChild(ChildOnline, "")
	attach.reply <- nil
}

// remoteTranscript reads a tree on the connector host, never centrally.
func (a *sessionActor) remoteTranscriptPage(ctx context.Context, head, before string, limit int) (RemoteTranscriptPage, error) {
	conn, ok := a.conn.(RemoteControl)
	if !ok || !a.remote {
		return RemoteTranscriptPage{}, ErrRemoteUnsupported
	}
	return conn.Transcript(ctx, head, before, limit)
}

func (a *sessionActor) remoteTranscript(ctx context.Context, head string) ([]session.Entry, error) {
	var pages [][]session.Entry
	before := ""
	for {
		page, err := a.remoteTranscriptPage(ctx, head, before, 500)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page.Entries)
		if page.Cursor == "" {
			break
		}
		before = page.Cursor
	}
	var entries []session.Entry
	for i := len(pages) - 1; i >= 0; i-- {
		entries = append(entries, pages[i]...)
	}
	return entries, nil
}
