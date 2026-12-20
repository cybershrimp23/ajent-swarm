package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/pkg/ctl"
)

// Recovery lifecycle states, the singleton record's state.
const (
	RecoveryStatePending  = "pending"  // the loss awaits the operator's decision
	RecoveryStateResuming = "resuming" // a resume runs, per-session progress is in memory
	RecoveryStateResumed  = "resumed"  // every selected session settled
	RecoveryStateSkipped  = "skipped"  // the operator declined, lost sessions stay resumable
)

// Per-session statuses inside the record. Resumed and recreated resolve an
// entry, every other status keeps it awaiting recovery.
const (
	RecoveryStatusLost      = "lost"      // awaiting the operator's decision
	RecoveryStatusStarting  = "starting"  // launched, its transcript still replaying
	RecoveryStatusResumed   = "resumed"   // live again under the same session id
	RecoveryStatusRecreated = "recreated" // relaunched as a new session, references rebound
	RecoveryStatusFailed    = "failed"    // the launch refused or the child died
	RecoveryStatusSkipped   = "skipped"   // not selected, or the operator skipped the prompt
)

// Recovery tuning. Launches run a few at a time so a fleet of lost sessions
// never forks the whole set at once, and a recreate waits out its new
// session's registration as long as a late launch keeps binding, so a child
// that serves after the window is never left unrebound.
const (
	recoveryConcurrency = 3
	recoveryBindWait    = launchFinalizeWait
	recoveryPreviewRun  = 240
)

// Recovery refusals, the API layer maps each onto its coded response.
var (
	ErrRecoveryNotPending = errors.New("recovery is not pending")
	ErrRecoverySelection  = errors.New("invalid recovery selection")
)

// RecoveryRecord is the persisted recovery row: the lifecycle state beside
// fleet's versioned JSON payload, which the store never reads.
type RecoveryRecord struct {
	State      string
	CreatedAt  int64 // unix ms the loss was detected
	UpdatedAt  int64 // unix ms of the last write
	ResolvedAt int64 // unix ms the lifecycle settled, 0 while pending
	Payload    string
}

// RecoveryStore persists the startup recovery record across restarts and
// rebinds a recreated session's references. nil disables recovery.
type RecoveryStore interface {
	LoadRecovery(ctx context.Context) (RecoveryRecord, bool, error)
	SaveRecovery(ctx context.Context, rec RecoveryRecord) error
	RebindSession(ctx context.Context, oldID, newID string) error
}

// recoveryEntry is one lost session's durable facts: what a relaunch needs
// beside its status and the detail line explaining it.
type recoveryEntry struct {
	SessionID     string `json:"sessionId"`
	ChildID       int64  `json:"childId"`
	NewSessionID  string `json:"newSessionId,omitempty"`
	Workspace     string `json:"workspace"`
	LaunchMode    string `json:"launchMode,omitempty"`
	LaunchTarget  string `json:"launchTarget,omitempty"`
	Model         string `json:"model,omitempty"`
	CommandPrefix string `json:"commandPrefix,omitempty"`
	Title         string `json:"title,omitempty"`
	Origin        string `json:"origin,omitempty"`
	Resumable     bool   `json:"resumable"`
	Blocked       bool   `json:"blocked,omitempty"` // recorded in a newer format, never resumed
	Status        string `json:"status"`
	Detail        string `json:"detail,omitempty"`
}

// unresolved reports whether the session still awaits recovery.
func (e *recoveryEntry) unresolved() bool {
	return e.Status != RecoveryStatusResumed && e.Status != RecoveryStatusRecreated
}

// recoveryPayload versions the persisted entry list.
type recoveryPayload struct {
	Version int             `json:"version"`
	Entries []recoveryEntry `json:"entries"`
}

// recoveryRun is the manager's live view of the record: every entry by
// session id in listing order, beside the lifecycle state. Manager.mu guards
// the whole struct.
type recoveryRun struct {
	state      string
	createdAt  int64
	resolvedAt int64
	entries    map[string]*recoveryEntry
	order      []string
	resuming   bool // a resume goroutine owns the record
}

// RecoveryEntry is one lost session on the wire: its durable facts beside
// the chain, group and park facts derived at read time.
type RecoveryEntry struct {
	recoveryEntry

	ChainedOn    string `json:"chainedOn,omitempty"`    // parent delivering into this session
	ChainedOnID  string `json:"chainedOnId,omitempty"`  // that link's chain id
	DeliveringTo string `json:"deliveringTo,omitempty"` // child this session feeds
	DeliveringID string `json:"deliveringId,omitempty"` // that link's chain id
	GroupID      string `json:"groupId,omitempty"`
	GroupName    string `json:"groupName,omitempty"`
	GroupColor   int    `json:"groupColor,omitempty"`
	Parked       int    `json:"parked,omitempty"`
	ParkedPrompt string `json:"parkedPrompt,omitempty"` // oldest parked line, one line
}

// RecoveryChain is one live chain touching a lost session, its prompts
// clipped to previews so a poll never carries megabyte prompts.
type RecoveryChain struct {
	ID          string `json:"id"`
	ParentID    string `json:"parentId"`
	ChildID     string `json:"childId"`
	FinalPrompt string `json:"finalPrompt,omitempty"`
	ChildPrompt string `json:"childPrompt"`
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	StopParent  bool   `json:"stopParent,omitempty"`
}

// RecoveryPeer is a chain endpoint that is not lost, listed so the client
// builds the whole chain tree with its context.
type RecoveryPeer struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	State     string `json:"state"` // live or ended
}

// RecoveryReply is the recovery screen's data: the lifecycle state, every
// lost session, the chains touching them and the endpoints those chains
// name that are not lost.
type RecoveryReply struct {
	State      string          `json:"state"`
	CreatedAt  int64           `json:"createdAt,omitempty"`
	ResolvedAt int64           `json:"resolvedAt,omitempty"`
	Entries    []RecoveryEntry `json:"entries"`
	Chains     []RecoveryChain `json:"chains"`
	Peers      []RecoveryPeer  `json:"peers"`
}

// RecoveryState answers the lifecycle state while it blocks the shell,
// empty otherwise, so the auth probe can gate on one fetch.
func (m *Manager) RecoveryState() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recovery == nil {
		return ""
	}
	switch m.recovery.state {
	case RecoveryStatePending, RecoveryStateResuming:
		return m.recovery.state
	}
	return ""
}

// lostLocked reports whether one session awaits recovery. mu must be held.
func (m *Manager) lostLocked(sessionID string) bool {
	if m.recovery == nil {
		return false
	}
	e, ok := m.recovery.entries[sessionID]
	return ok && e.unresolved()
}

// lostSession is lostLocked under the manager lock.
func (m *Manager) lostSession(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lostLocked(sessionID)
}

// recoveredSince answers when a lost session came back, zero when it never
// was lost, under the manager lock.
func (m *Manager) recoveredSince(sessionID string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recoveredAt[sessionID]
}

// recoveredResumed reports whether a lost session came back with its
// transcript, so its recorded conversation still counts.
func (m *Manager) recoveredResumed(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.recoveredKept[sessionID]
	return ok
}

// recoveredRecreated reports whether a lost session was rebuilt under a new
// id, so nothing recorded before the loss counts anymore.
func (m *Manager) recoveredRecreated(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, resumed := m.recoveredKept[sessionID]
	return !resumed && m.recoveredAt[sessionID] != 0
}

// detectRecovery records the sessions a restart lost, before anything can
// fail on them: entries an earlier record still owes carry over, sessions
// already live count as resumed, and one saved-session scan decides
// resumability. Nothing lost leaves the record as it was.
func (m *Manager) detectRecovery(ctx context.Context, lost []ChildRecord) {
	if m.recoveryStore == nil {
		return
	}
	prev, hadPrev, err := m.recoveryStore.LoadRecovery(ctx)
	if err != nil {
		m.log.Warn("reading recovery failed", "err", err)
	}
	carriedOrder, carried := m.carriedEntries(prev, hadPrev)
	live := m.discoveredSessions()
	saved := m.savedSessionsByID()

	// newest dead row per session: one-shots never resume, a row without a
	// session never served, and a session discovery lists is not lost
	fresh := make(map[string]ChildRecord)
	for _, rec := range lost {
		if rec.SessionID == "" || rec.Oneshot {
			continue
		}
		if _, ok := live[rec.SessionID]; ok {
			continue
		}
		if cur, ok := fresh[rec.SessionID]; ok && cur.ID > rec.ID {
			continue
		}
		fresh[rec.SessionID] = rec
	}

	now := time.Now().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()

	run := &recoveryRun{entries: make(map[string]*recoveryEntry)}
	// carried entries first, a live one resolved by hand since the last run
	for _, sid := range carriedOrder {
		e := carried[sid]
		if _, ok := live[sid]; ok {
			e.Status = RecoveryStatusResumed
			e.Detail = "live at startup"
			m.recoveredAt[sid] = now
			m.recoveredKept[sid] = struct{}{}
		}
		if _, ok := fresh[sid]; !ok {
			run.entries[sid] = e
			run.order = append(run.order, sid)
		}
	}
	// a fresh dead row carries newer facts, an earlier decision still stands
	joined := 0
	for sid, rec := range fresh {
		e := &recoveryEntry{
			SessionID: sid, ChildID: rec.ID, Workspace: rec.Workspace,
			LaunchMode: rec.LaunchMode, LaunchTarget: rec.LaunchTarget, Model: rec.Model,
			CommandPrefix: rec.CommandPrefix, Title: m.titles[sid], Origin: rec.spawnedBy(),
			Status: RecoveryStatusLost,
		}
		if earlier, ok := carried[sid]; ok && earlier.unresolved() {
			e.Status, e.Detail = earlier.Status, earlier.Detail
		} else {
			joined++
		}
		run.entries[sid] = e
		run.order = append(run.order, sid)
	}
	if len(run.order) == 0 {
		return // nothing is lost, the previous record stands
	}
	// one scan decided resumability: present and not blocked, a scan failure
	// reads resumable and the launch's own pre-check refuses what is gone
	unresolved := 0
	for _, sid := range run.order {
		e := run.entries[sid]
		row, ok := saved[sid]
		e.Resumable = ok && !row.Blocked
		e.Blocked = ok && row.Blocked
		if e.Blocked {
			e.Detail = "recorded in a newer format, resume it with a newer ajent"
		}
		if e.unresolved() {
			unresolved++
		}
	}
	// newest row first, the listing's own order
	slices.SortStableFunc(run.order, func(a, b string) int {
		return cmp.Compare(run.entries[b].ChildID, run.entries[a].ChildID)
	})

	switch {
	case unresolved == 0:
		// every carried session came back, the record settles
		run.state = RecoveryStateResumed
		run.resolvedAt = now
		run.createdAt = cmp.Or(prev.CreatedAt, now)
	case !hadPrev || joined > 0 && (prev.State == RecoveryStateSkipped || prev.State == RecoveryStateResumed):
		// a fresh loss opens the prompt
		run.state = RecoveryStatePending
		run.createdAt = now
	case prev.State == RecoveryStateSkipped || prev.State == RecoveryStateResumed:
		// only entries the operator already declined stay, no prompt again
		run.state = prev.State
		run.createdAt, run.resolvedAt = prev.CreatedAt, prev.ResolvedAt
	default: // pending, or resuming interrupted by a crash
		run.state = RecoveryStatePending
		run.createdAt = prev.CreatedAt
	}
	m.recovery = run
	m.persistRecoveryLocked()
	m.log.Info("recovery detected", "state", run.state, "sessions", len(run.order))
}

// carriedEntries decodes the previous record's entries in stored order,
// empty when nothing was stored or the payload is unreadable. A starting or
// failed entry reads lost again: the prompt offers it once more.
func (m *Manager) carriedEntries(prev RecoveryRecord, hadPrev bool) ([]string, map[string]*recoveryEntry) {
	entries := make(map[string]*recoveryEntry)
	if !hadPrev {
		return nil, entries
	}
	var payload recoveryPayload
	if err := json.Unmarshal([]byte(prev.Payload), &payload); err != nil {
		m.log.Warn("recovery payload unreadable, starting over", "err", err)
		return nil, entries
	}
	order := make([]string, 0, len(payload.Entries))
	for i := range payload.Entries {
		e := payload.Entries[i]
		if e.Status == RecoveryStatusStarting || e.Status == RecoveryStatusFailed {
			e.Status = RecoveryStatusLost
		}
		if e.SessionID == "" {
			continue
		}
		entries[e.SessionID] = &e
		order = append(order, e.SessionID)
	}
	return order, entries
}

// discoveredSessions names every session discovery lists whose process still
// answers, empty on failure. A record younger than ajent's staleness grace
// lists even when its writer died, so the pid decides liveness here.
func (m *Manager) discoveredSessions() map[string]struct{} {
	live, err := m.discover()
	if err != nil {
		m.log.Warn("discovery during recovery detection failed", "err", err)
		return map[string]struct{}{}
	}
	return bulk.SliceToSetBy(func(in ctl.Instance) string { return in.SessionID },
		bulk.SliceFilter(instanceServing, live))
}

// instanceServing reports whether a discovery record's writer still runs.
func instanceServing(in ctl.Instance) bool {
	return in.PID <= 0 || !pidGone(in.PID)
}

// savedSessionsByID keys the saved-session listing by id, empty on failure.
func (m *Manager) savedSessionsByID() map[string]SavedSession {
	rows, err := m.SavedSessions()
	if err != nil {
		m.log.Warn("saved sessions unreadable during recovery detection", "err", err)
		return map[string]SavedSession{}
	}
	return bulk.SliceToIndexBy(func(row SavedSession) string { return row.ID }, rows)
}

// persistRecoveryLocked writes the record through, unresolved entries only:
// a resolved session needs nothing back after a restart. Best effort, the
// registry stays authoritative. mu must be held.
func (m *Manager) persistRecoveryLocked() {
	if m.recoveryStore == nil || m.recovery == nil {
		return
	}
	run := m.recovery
	payload := recoveryPayload{Version: 1, Entries: []recoveryEntry{}}
	for _, sid := range run.order {
		if e := run.entries[sid]; e.unresolved() {
			payload.Entries = append(payload.Entries, *e)
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		m.log.Warn("recovery payload not encoded", "err", err)
		return
	}
	rec := RecoveryRecord{
		State: run.state, CreatedAt: run.createdAt, UpdatedAt: time.Now().UnixMilli(),
		ResolvedAt: run.resolvedAt, Payload: string(body),
	}
	if err := m.recoveryStore.SaveRecovery(m.storeCtx, rec); err != nil {
		m.log.Warn("recovery not persisted", "err", err)
	}
}

// setRecoveryStatusLocked moves one entry onto a status with its detail,
// never downgrading a resolved entry back to starting. mu must be held.
func (m *Manager) setRecoveryStatusLocked(sessionID, status, detail string) {
	if m.recovery == nil {
		return
	}
	e, ok := m.recovery.entries[sessionID]
	if !ok || e.Status == status {
		return
	}
	if !e.unresolved() && status == RecoveryStatusStarting {
		return // the session already came back, a late launch report loses
	}
	e.Status = status
	e.Detail = detail
	// a launch that settled after the resume goroutine finished closes the
	// record once no other is still starting
	if status != RecoveryStatusStarting && m.recovery.state == RecoveryStateResuming &&
		!m.recovery.resuming {
		m.settleRecoveryLocked()
	}
	m.persistRecoveryLocked()
}

// setRecoveryStatus is setRecoveryStatusLocked under the manager lock.
func (m *Manager) setRecoveryStatus(sessionID, status, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setRecoveryStatusLocked(sessionID, status, detail)
}

// Recovery snapshots the record for the recovery screen: entries in listing
// order, the live chains touching them and the peers those chains name.
func (m *Manager) Recovery() RecoveryReply {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply := RecoveryReply{Entries: []RecoveryEntry{}, Chains: []RecoveryChain{}, Peers: []RecoveryPeer{}}
	if m.recovery == nil {
		return reply
	}
	run := m.recovery
	reply.State = run.state
	reply.CreatedAt = run.createdAt
	reply.ResolvedAt = run.resolvedAt

	// every id an entry stands for, a recreated session answers under both
	alias := make(map[string]int, len(run.order)*2)
	rows := make([]*RecoveryEntry, 0, len(run.order))
	for i, sid := range run.order {
		e := run.entries[sid]
		rows = append(rows, &RecoveryEntry{recoveryEntry: *e})
		alias[sid] = i
		// the group and parks a recreate moved follow the new id
		factsID := sid
		if e.NewSessionID != "" {
			factsID = e.NewSessionID
			alias[e.NewSessionID] = i
		}
		if gid := m.groupOf[factsID]; gid != "" {
			if g := m.groups[gid]; g != nil {
				rows[i].GroupID, rows[i].GroupName, rows[i].GroupColor = gid, g.g.Name, g.g.Color
			}
		}
		if parks := m.restoredParks[factsID]; len(parks) > 0 {
			rows[i].Parked = len(parks)
			rows[i].ParkedPrompt = parkPreview(parks)
		}
	}
	peerIDs := make(map[string]struct{})
	chainIDs := make([]string, 0, len(m.chains))
	for id := range m.chains {
		chainIDs = append(chainIDs, id)
	}
	slices.Sort(chainIDs)
	for _, id := range chainIDs {
		ch := m.chains[id].ch
		if !chainLive(ch.State) {
			continue
		}
		pi, onParent := alias[ch.ParentID]
		ci, onChild := alias[ch.ChildID]
		if !onParent && !onChild {
			continue
		}
		reply.Chains = append(reply.Chains, RecoveryChain{
			ID: ch.ID, ParentID: ch.ParentID, ChildID: ch.ChildID,
			FinalPrompt: recoveryPreview(ch.FinalPrompt), ChildPrompt: recoveryPreview(ch.ChildPrompt),
			State: ch.State, Reason: ch.Reason, StopParent: ch.StopParent,
		})
		if onParent {
			rows[pi].DeliveringTo, rows[pi].DeliveringID = ch.ChildID, ch.ID
		} else {
			peerIDs[ch.ParentID] = struct{}{}
		}
		if onChild {
			rows[ci].ChainedOn, rows[ci].ChainedOnID = ch.ParentID, ch.ID
		} else {
			peerIDs[ch.ChildID] = struct{}{}
		}
	}
	for _, row := range rows {
		reply.Entries = append(reply.Entries, *row)
	}
	if len(peerIDs) > 0 {
		_, live := m.listingLocked()
		workspaces := m.workspacesLocked()
		for _, sid := range slices.Sorted(maps.Keys(peerIDs)) {
			state := "ended"
			if live[sid] {
				state = "live"
			}
			reply.Peers = append(reply.Peers, RecoveryPeer{
				SessionID: sid, Title: m.titles[sid], Workspace: workspaces[sid], State: state,
			})
		}
	}
	return reply
}

// recoveryPreview flattens one prompt to a bounded preview line.
func recoveryPreview(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	runes := []rune(prompt)
	if len(runes) > recoveryPreviewRun {
		return string(runes[:recoveryPreviewRun]) + "…"
	}
	return prompt
}

// ResumeRecovery starts rebuilding the selected lost sessions and answers
// the current status at once. A nil selection takes every lost entry, an
// unknown or inconsistently chained selection refuses, and only a pending
// record accepts a resume.
func (m *Manager) ResumeRecovery(ctx context.Context, sessionIDs []string) (RecoveryReply, error) {
	m.mu.Lock()
	run := m.recovery
	if run == nil || run.state != RecoveryStatePending || run.resuming {
		m.mu.Unlock()
		return m.Recovery(), ErrRecoveryNotPending
	}
	selected, err := m.recoverySelectionLocked(run, sessionIDs)
	if err != nil {
		m.mu.Unlock()
		return RecoveryReply{}, err
	}
	chosen := bulk.SliceToSet(selected)
	for _, sid := range run.order {
		e := run.entries[sid]
		if !e.unresolved() {
			continue
		}
		if _, ok := chosen[sid]; ok {
			e.Status, e.Detail = RecoveryStatusLost, ""
		} else {
			e.Status, e.Detail = RecoveryStatusSkipped, "not selected"
		}
	}
	run.state = RecoveryStateResuming
	run.resolvedAt = 0
	run.resuming = true
	m.persistRecoveryLocked()
	m.mu.Unlock()

	go m.runRecovery(selected)
	return m.Recovery(), nil
}

// recoverySelectionLocked resolves a resume request onto entries in listing
// order. mu must be held.
func (m *Manager) recoverySelectionLocked(run *recoveryRun, ids []string) ([]string, error) {
	if ids == nil {
		ids = make([]string, 0, len(run.order))
		for _, sid := range run.order {
			if run.entries[sid].Status == RecoveryStatusLost {
				ids = append(ids, sid)
			}
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: no sessions selected", ErrRecoverySelection)
	}
	chosen := bulk.SliceToSet(ids)
	for _, sid := range ids {
		e, ok := run.entries[sid]
		switch {
		case !ok:
			return nil, fmt.Errorf("%w: unknown session %s", ErrRecoverySelection, sid)
		case !e.unresolved():
			return nil, fmt.Errorf("%w: session %s is already back", ErrRecoverySelection, sid)
		case e.Blocked:
			return nil, fmt.Errorf("%w: session %s is recorded in a newer format", ErrRecoverySelection, sid)
		}
	}
	// a chained child cannot come back without every parent above it that is
	// still lost, whatever route the chain tree takes to it
	for _, sid := range ids {
		stack := []string{sid}
		seen := bulk.SliceToSet(stack)
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, parent := range m.chainParentsOfLocked(cur) {
				if _, ok := seen[parent]; ok {
					continue // a diamond or a cycle, already walked
				}
				seen[parent] = struct{}{}
				if e, lost := run.entries[parent]; lost && e.unresolved() {
					if _, picked := chosen[parent]; !picked {
						return nil, fmt.Errorf("%w: %s is chained below %s, resume both",
							ErrRecoverySelection, sid, parent)
					}
				}
				stack = append(stack, parent)
			}
		}
	}
	return bulk.SliceFilter(func(sid string) bool { _, ok := chosen[sid]; return ok }, run.order), nil
}

// chainParentsOfLocked names every parent a live chain delivers from into
// child, empty when none does. mu must be held.
func (m *Manager) chainParentsOfLocked(child string) []string {
	var out []string
	for _, run := range m.chains {
		if run.ch.ChildID != child || !chainLive(run.ch.State) {
			continue
		}
		if !slices.Contains(out, run.ch.ParentID) {
			out = append(out, run.ch.ParentID)
		}
	}
	return out
}

// SkipRecovery resolves a pending record without launching anything: the
// lost sessions stay ended and resumable by hand, their chains keep waiting
// on them and their groups stay. Only a pending record accepts a skip.
func (m *Manager) SkipRecovery() (RecoveryReply, error) {
	m.mu.Lock()
	run := m.recovery
	if run == nil || run.state != RecoveryStatePending || run.resuming {
		m.mu.Unlock()
		return m.Recovery(), ErrRecoveryNotPending
	}
	for _, sid := range run.order {
		if e := run.entries[sid]; e.Status == RecoveryStatusLost {
			e.Status, e.Detail = RecoveryStatusSkipped, "skipped"
		}
	}
	run.state = RecoveryStateSkipped
	run.resolvedAt = time.Now().UnixMilli()
	m.persistRecoveryLocked()
	m.mu.Unlock()
	m.log.Info("recovery skipped", "sessions", len(run.order))
	return m.Recovery(), nil
}

// runRecovery rebuilds the selected sessions in listing order, a few at a
// time, then settles the lifecycle. A stopping manager leaves the record
// resuming, so the next startup offers the rest again.
func (m *Manager) runRecovery(selected []string) {
	defer m.finishRecovery()
	slots := make(chan struct{}, recoveryConcurrency)
	var wg sync.WaitGroup
	for _, sid := range selected {
		if m.ctx.Err() != nil {
			break // a stopping manager leaves the rest for the next startup
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			m.recoverSession(sid)
		}()
	}
	wg.Wait() // the record settles only once every launch reported
}

// finishRecovery settles a finished resume, only while the manager runs. A
// launch still replaying keeps the record resuming until it binds or dies.
func (m *Manager) finishRecovery() {
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.recovery
	if run == nil || run.state != RecoveryStateResuming {
		return
	}
	run.resuming = false
	if m.ctx.Err() == nil {
		m.settleRecoveryLocked()
	}
	m.persistRecoveryLocked()
	m.log.Info("recovery finished", "state", run.state)
}

// settleRecoveryLocked closes a resuming record once no launch is still
// starting, so the shell opens only when every outcome is known. mu must be
// held.
func (m *Manager) settleRecoveryLocked() {
	run := m.recovery
	if run == nil || run.state != RecoveryStateResuming {
		return
	}
	for _, sid := range run.order {
		if run.entries[sid].Status == RecoveryStatusStarting {
			return
		}
	}
	run.state = RecoveryStateResumed
	run.resolvedAt = time.Now().UnixMilli()
}

// recoverSession relaunches one lost session: a resumable transcript resumes
// under its own id, a transcript ajent dropped recreates the session and
// rebinds its references, and a launch still replaying at the deadline
// reports starting until it serves or dies.
func (m *Manager) recoverSession(sessionID string) {
	m.mu.Lock()
	if m.recovery == nil {
		m.mu.Unlock()
		return
	}
	entry := *m.recovery.entries[sessionID]
	m.mu.Unlock()
	if entry.SessionID == "" {
		return
	}

	if entry.Resumable {
		res, err := m.Launch(m.ctx, LaunchRequest{
			Workspace: entry.Workspace, Mode: LaunchResume, Target: entry.SessionID,
			Model: entry.Model, CommandPrefix: entry.CommandPrefix, AutoGroup: boolPtr(false),
		})
		switch {
		case err == nil:
			m.setRecoveryStatus(sessionID, RecoveryStatusResumed, "")
			return
		case errors.Is(err, ErrLaunchPending):
			m.setRecoveryStatus(sessionID, RecoveryStatusStarting, "replaying its transcript")
			go m.watchRecoveryStart(res.PID, sessionID)
			return
		case !errors.Is(err, ErrUnknownSaved):
			m.setRecoveryStatus(sessionID, RecoveryStatusFailed, refusalText(err))
			return
		}
		// the transcript vanished since detection, the session recreates below
	}
	if entry.Blocked {
		m.setRecoveryStatus(sessionID, RecoveryStatusSkipped, "recorded in a newer format")
		return
	}
	m.recreateSession(entry)
}

// recreateSession launches a fresh session in the lost one's place and
// rebinds every reference onto its new id. A session that was launched under
// a name recreates under the same name, so whatever targets that name keeps
// reaching it.
func (m *Manager) recreateSession(entry recoveryEntry) {
	req := LaunchRequest{
		Workspace: entry.Workspace, Model: entry.Model,
		CommandPrefix: entry.CommandPrefix, AutoGroup: boolPtr(false),
	}
	if entry.LaunchMode == string(LaunchSession) && entry.LaunchTarget != "" {
		req.Mode, req.Target = LaunchSession, entry.LaunchTarget
	}
	res, err := m.Launch(m.ctx, req)
	newID := res.SessionID
	switch {
	case errors.Is(err, ErrLaunchPending):
		newID = m.awaitLaunchBind(res.PID, recoveryBindWait)
		if newID == "" {
			m.setRecoveryStatus(entry.SessionID, RecoveryStatusFailed, "did not start in time")
			return
		}
	case err != nil:
		m.setRecoveryStatus(entry.SessionID, RecoveryStatusFailed, refusalText(err))
		return
	}
	if err := m.rebindSession(m.storeCtx, entry.SessionID, newID); err != nil {
		m.log.Warn("recreated session not rebound", "session", entry.SessionID, "new", newID, "err", err)
		m.setRecoveryStatus(entry.SessionID, RecoveryStatusFailed,
			fmt.Sprintf("recreated as %s, but its references did not move: %s", newID, refusalText(err)))
		return
	}
	m.setRecoveryStatus(entry.SessionID, RecoveryStatusRecreated, "")
	if a := m.route(newID); a != nil { // parks moved after the actor attached
		select {
		case a.mailbox <- msgRestoreParks{}:
		default:
		}
	}
	m.log.Info("session recreated", "session", entry.SessionID, "new", newID)
}

// rebindSession moves every reference from oldID onto newID, in the store
// first and then across the registries, and releases the chains that waited
// on the old id.
func (m *Manager) rebindSession(ctx context.Context, oldID, newID string) error {
	if err := m.recoveryStore.RebindSession(ctx, oldID, newID); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	m.chainEditMu.Lock()
	defer m.chainEditMu.Unlock()
	m.titlesWriteMu.Lock()
	defer m.titlesWriteMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, run := range m.chains {
		ch := &run.ch
		changed := false
		if ch.ParentID == oldID {
			ch.ParentID = newID
			changed = true
			if chainLive(ch.State) {
				// the old parent's answer went with its transcript, the final
				// prompt runs again on the recreated session
				m.resetChainOnRecreateLocked(run)
			}
		}
		if ch.ChildID == oldID {
			ch.ChildID = newID
			changed = true
		}
		if changed {
			ch.UpdatedAt = now
			m.persistChainLocked(*ch)
		}
	}
	m.rebindGroupMemberLocked(oldID, newID)
	if parks := m.restoredParks[oldID]; len(parks) > 0 {
		m.restoredParks[newID] = append(m.restoredParks[newID], parks...)
		delete(m.restoredParks, oldID)
	}
	if title, ok := m.titles[oldID]; ok {
		m.titles[newID] = title
		delete(m.titles, oldID)
	}
	if _, ok := m.named[oldID]; ok {
		m.named[newID] = struct{}{}
		delete(m.named, oldID)
	}
	if chainID, ok := m.pendingStops[oldID]; ok {
		m.pendingStops[newID] = chainID
		delete(m.pendingStops, oldID)
	}
	if at, ok := m.turnAcks[oldID]; ok {
		m.turnAcks[newID] = at
		delete(m.turnAcks, oldID)
	}
	dialogs := bulk.MapKeysSlice(m.dialogAcks)
	for _, key := range dialogs {
		if key.sessionID == oldID {
			delete(m.dialogAcks, key)
			m.dialogAcks[dialogAckKey{sessionID: newID, pid: key.pid, dialogID: key.dialogID}] = struct{}{}
		}
	}
	m.recoveredAt[newID] = now
	delete(m.recoveredKept, oldID) // the transcript is gone, nothing recorded counts
	if run := m.recovery; run != nil {
		if e, ok := run.entries[oldID]; ok {
			e.NewSessionID, e.Status, e.Detail = newID, RecoveryStatusRecreated, ""
		}
	}
	m.releaseHeldLocked(now, newID)
	m.persistRecoveryLocked()
	return nil
}

// resetChainOnRecreateLocked returns a live chain whose parent was recreated
// to waiting: the answer its collected turn owed went with the transcript, so
// the final prompt runs again on the new session. mu must be held.
func (m *Manager) resetChainOnRecreateLocked(run *chainRun) {
	switch run.ch.State {
	case ChainFinal, ChainHandoff, ChainDelivering:
		run.ch.State = ChainWaiting
		run.ch.Mark, run.ch.FinalAt = "", 0
		run.ch.FinalAttempt++ // the re-run takes a fresh pending id
		run.ch.Composed, run.ch.Reason = "", ""
		run.composed, run.prepared = "", ""
	}
}

// awaitLaunchBind polls one launched child for its session id, empty when
// it never registered within the wait or the manager stopped.
func (m *Manager) awaitLaunchBind(pid int, within time.Duration) string {
	m.mu.Lock()
	cp := m.children[pid]
	m.mu.Unlock()
	if cp == nil {
		return ""
	}
	deadline := time.NewTimer(within)
	defer deadline.Stop()
	tick := time.NewTicker(m.awaitPoll)
	defer tick.Stop()
	for {
		m.mu.Lock()
		sid := cp.rec.SessionID
		m.mu.Unlock()
		if sid != "" {
			return sid
		}
		if reaped(cp) {
			return ""
		}
		select {
		case <-m.ctx.Done():
			return ""
		case <-deadline.C:
			return ""
		case <-tick.C:
		}
	}
}

// watchRecoveryStart follows one starting launch until it binds, which the
// discovery hook resolves, or dies, which fails the entry.
func (m *Manager) watchRecoveryStart(pid int, sessionID string) {
	m.mu.Lock()
	cp := m.children[pid]
	m.mu.Unlock()
	if cp == nil {
		return
	}
	deadline := time.NewTimer(launchFinalizeWait)
	defer deadline.Stop()
	tick := time.NewTicker(m.awaitPoll)
	defer tick.Stop()
	for {
		m.mu.Lock()
		bound := cp.rec.SessionID != ""
		m.mu.Unlock()
		if bound {
			return
		}
		select {
		case <-cp.exit:
			m.setRecoveryStatus(sessionID, RecoveryStatusFailed, "exited before serving")
			return
		case <-m.ctx.Done():
			return
		case <-deadline.C:
			m.setRecoveryStatus(sessionID, RecoveryStatusFailed, "did not start in time")
			return
		case <-tick.C:
		}
	}
}

// noteRecoveredLocked stamps every lost session discovery just started
// tracking as recovered, whatever resumed it, and answers their ids. An
// entry a launch already marked resumed still owes its stamp and release. mu
// must be held.
func (m *Manager) noteRecoveredLocked(starting []ctl.Instance) []string {
	if m.recovery == nil {
		return nil
	}
	var out []string
	for _, inst := range starting {
		if !instanceServing(inst) {
			continue // a stale record its dead writer left, no session came back
		}
		e, ok := m.recovery.entries[inst.SessionID]
		if !ok || m.recoveredAt[inst.SessionID] != 0 {
			continue
		}
		m.recoveredAt[inst.SessionID] = time.Now().UnixMilli()
		m.recoveredKept[inst.SessionID] = struct{}{}
		detail := "resumed by hand"
		if e.Status == RecoveryStatusStarting || !e.unresolved() {
			detail = ""
		}
		m.setRecoveryStatusLocked(inst.SessionID, RecoveryStatusResumed, detail)
		out = append(out, inst.SessionID)
	}
	return out
}

// releaseRecovered re-arms the chains held on sessions that came back and
// settles the record when nothing is left unresolved.
func (m *Manager) releaseRecovered(ids []string) {
	if len(ids) == 0 {
		return
	}
	m.chainEditMu.Lock()
	defer m.chainEditMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseHeldLocked(time.Now().UnixMilli(), ids...)
	if run := m.recovery; run != nil && run.state == RecoveryStatePending {
		for _, sid := range run.order {
			if run.entries[sid].unresolved() {
				return
			}
		}
		run.state = RecoveryStateResumed
		run.resolvedAt = time.Now().UnixMilli()
		m.persistRecoveryLocked()
	}
}

// releaseHeldLocked re-arms every held chain touching ids whose endpoints
// all resolved, with a fresh adoption grace. A parent that came back resumed
// keeps its recorded turn: the pump rebinds the final entry from the
// transcript and re-runs the prompt only when the answer is missing. mu must
// be held.
func (m *Manager) releaseHeldLocked(now int64, ids ...string) {
	for _, run := range m.chains {
		if !run.held || !chainLive(run.ch.State) {
			continue
		}
		if !slices.Contains(ids, run.ch.ParentID) && !slices.Contains(ids, run.ch.ChildID) {
			continue
		}
		if m.lostLocked(run.ch.ParentID) || m.lostLocked(run.ch.ChildID) {
			continue // the other endpoint still owes its part
		}
		run.held = false
		run.restoredAt = now
		m.startPumpLocked(m.ctx, run)
	}
}

// boolPtr answers a pointer to b, for the launch request's optional fields.
func boolPtr(b bool) *bool { return &b }
