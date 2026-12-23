package fleet

import (
	"context"
	"time"

	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

// Park bounds: both idle gates share one busy rule, the park window is just
// shorter than the scheduler's job hold, and the cap bounds a burst of queue
// presses.
const (
	parkIdleWindow = time.Minute
	maxParked      = 32
)

// ParkedPrompt is one parked submit as the store sees it.
type ParkedPrompt struct {
	ID        int64 // store-assigned row id, zero before the first save
	SessionID string
	Line      string
	PendingID string
	QueuedAt  time.Time
}

// ParkStore persists parked prompts per session, so lines queued for an idle
// point survive service restarts and rejoin the re-adopted session's actor.
// nil keeps parks ephemeral.
type ParkStore interface {
	// SavePark inserts one row and returns its store-assigned id.
	SavePark(ctx context.Context, p ParkedPrompt) (int64, error)
	// DeletePark removes one row by id, unknown ids stay clean.
	DeletePark(ctx context.Context, id int64) error
	// ClearParks removes every parked prompt of one session.
	ClearParks(ctx context.Context, sessionID string) error
	// LoadParks returns every stored row oldest first.
	LoadParks(ctx context.Context) ([]ParkedPrompt, error)
}

// parkedSubmit is one prompt line parked until its session's provider quiets
// down. id is the store row once persisted, zero while ephemeral or unsaved.
type parkedSubmit struct {
	id       int64
	params   ctl.SubmitParams
	queuedAt time.Time
}

type msgParkSubmit struct {
	params ctl.SubmitParams
	reply  chan error
}

type msgParkRecall struct{ reply chan cmdParkRecall }

// msgRestoreParks hands a session parks moved onto it after its actor
// attached, the rebind a recreated session runs.
type msgRestoreParks struct{}

// cmdParkRecall carries the popped parked prompt, ok is false when the park
// list was empty.
type cmdParkRecall struct {
	params ctl.SubmitParams
	ok     bool
	err    error
}

// msgParkDue is the park timer's tick.
type msgParkDue struct{}

// handleParkSubmit parks one prompt line for its provider's next quiet
// point. A one-shot has no idle point, so it refuses.
func (a *sessionActor) handleParkSubmit(msg msgParkSubmit) {
	if !a.ready() {
		msg.reply <- notReady()
		return
	}
	if a.oneshot.Load() {
		msg.reply <- ctl.Errf(ctl.CodeUnavailable,
			"one-shot run: prompts steer its running turn, nothing waits for an idle point")
		return
	}
	if len(a.parked) >= maxParked {
		msg.reply <- ctl.Errf(ctl.CodeBadRequest, "too many prompts queued for this session")
		return
	}
	msg.reply <- nil // the park itself cannot fail past this point
	a.parked = append(a.parked, parkedSubmit{params: msg.params, queuedAt: time.Now()})
	a.savePark(&a.parked[len(a.parked)-1])
	a.refreshStatus()
	a.schedulePark()
	// a session's first prompt can sit parked for its idle point: name from it
	// now instead of waiting for the run that may be minutes away
	if a.view.firstPrompt == "" {
		if line := command.ParseLine(msg.params.Line); line.Kind == command.KindPrompt {
			a.mgr.maybeNameSessionFrom(a, line.Rest)
		}
	}
}

// handleParkRecall pops the newest parked prompt for edit-and-resubmit.
func (a *sessionActor) handleParkRecall(msg msgParkRecall) {
	if !a.ready() {
		msg.reply <- cmdParkRecall{err: notReady()}
		return
	}
	if len(a.parked) == 0 {
		msg.reply <- cmdParkRecall{}
		return
	}
	last := a.parked[len(a.parked)-1]
	a.parked = a.parked[:len(a.parked)-1]
	a.dropPark(last)
	msg.reply <- cmdParkRecall{params: last.params, ok: true}
	a.refreshStatus()
	a.schedulePark()
}

// modelProvider names the provider this session's flushes gate on, from its
// current model key. An unknown key gates on the whole fleet.
func (a *sessionActor) modelProvider() string {
	if a.view == nil {
		if a.remote {
			return a.hostID + "\x00"
		}
		return ""
	}
	provider := ProviderOf(a.view.model.Key)
	if a.remote {
		return a.hostID + "\x00" + provider
	}
	return provider
}

// schedulePark arms the flush timer off the parked lines' quiet target: the
// oldest park, the provider's busy moment or a release or reconnect floor,
// whichever is latest, plus the window. Only the actor goroutine calls this.
func (a *sessionActor) schedulePark() {
	if a.parkTimer != nil {
		a.parkTimer.Stop()
		a.parkTimer = nil
	}
	if len(a.parked) == 0 {
		return
	}
	a.parkTimer = time.AfterFunc(time.Until(a.parkQuietAt()), a.parkWake)
}

// parkQuietAt is the earliest moment a flush may run: every busy moment must
// age past the park window first, whether observed on this session's
// provider, hidden by a reconnect or caused by an earlier release here. The
// shared rule behind ProviderBusyAt covers this session too.
func (a *sessionActor) parkQuietAt() time.Time {
	target := a.parked[0].queuedAt
	if at := a.mgr.ProviderBusyAt(a.modelProvider()); at.After(target) {
		target = at
	}
	if a.busyFloor.After(target) {
		target = a.busyFloor
	}
	return target.Add(a.mgr.parkWindow)
}

// parkWake lands the timer tick on the actor mailbox; a stopped actor drops it.
func (a *sessionActor) parkWake() {
	select {
	case a.mailbox <- msgParkDue{}:
	case <-a.ctx.Done():
	}
}

// handleParkDue releases the oldest parked line once this session's provider
// has been quiet for the park window and this actor wins that provider's one
// idle point. Everything behind it waits out a fresh idle point, so released
// turns never pile onto one quiet moment. A still-busy provider re-arms, a
// dropped connection waits out the reconnect (which raises the busy floor),
// an inbound chain holds until its handoff lands, and a refused line retries
// after its own fresh window.
func (a *sessionActor) handleParkDue() {
	a.parkTimer = nil
	if len(a.parked) == 0 || !a.ready() {
		return
	}
	if time.Now().Before(a.parkQuietAt()) {
		a.schedulePark()
		return
	}
	// a chained session's queue defers to its inbound link: the handoff line
	// lands first, and that turn's own provider activity paces this flush
	// behind its end. The hold re-arms on a fresh window so the tick does not
	// spin while the chain waits.
	if a.mgr.chainInboundHeld(a.key.sessionID) {
		a.busyFloor = time.Now()
		a.schedulePark()
		return
	}
	// one idle point serves one release: losing the claim re-arms behind the
	// winner, a won claim spends it even on a refusal
	if !a.mgr.ClaimRelease(a.modelProvider(), a.mgr.parkWindow) {
		a.schedulePark()
		return
	}
	first := a.parked[0]
	if err := a.submitUpstream(first.params); err != nil {
		a.log.Warn("parked prompt refused at its idle point", "err", err, "parked", len(a.parked))
	} else {
		a.recordRecallSubmit(first.params)
		a.parked = a.parked[1:]
		a.dropPark(first) // the line landed, its row must not resubmit after a restart
		a.refreshStatus()
	}
	// a release's turn is not observable yet, so it counts as busy until the
	// facts catch up; a refused line retries past the same fresh window
	a.busyFloor = time.Now()
	a.schedulePark()
}

// clearParked drops every parked prompt and disarms the timer, their stored
// rows go with them: nothing can flush past an exit.
func (a *sessionActor) clearParked() {
	if len(a.parked) > 0 && a.mgr.parkStore != nil {
		if err := a.mgr.parkStore.ClearParks(a.mgr.storeCtx, a.key.sessionID); err != nil {
			a.log.Warn("parked prompts not cleared", "session", a.key.sessionID, "err", err)
		}
	}
	a.parked = nil
	if a.parkTimer != nil {
		a.parkTimer.Stop()
		a.parkTimer = nil
	}
}

// savePark persists one parked line, best effort: a wedged store logs and
// leaves the in-memory queue authoritative.
func (a *sessionActor) savePark(row *parkedSubmit) {
	if a.mgr.parkStore == nil {
		return
	}
	id, err := a.mgr.parkStore.SavePark(a.mgr.storeCtx, ParkedPrompt{
		SessionID: a.key.sessionID,
		Line:      row.params.Line,
		PendingID: row.params.PendingID,
		QueuedAt:  row.queuedAt,
	})
	if err != nil {
		a.log.Warn("parked prompt not persisted", "session", a.key.sessionID, "err", err)
		return
	}
	row.id = id
}

// dropPark removes one flushed or recalled line's stored row, so a restart
// never resubmits it. Best effort: a lost delete resubmits the line once.
func (a *sessionActor) dropPark(row parkedSubmit) {
	if a.mgr.parkStore == nil || row.id == 0 {
		return
	}
	if err := a.mgr.parkStore.DeletePark(a.mgr.storeCtx, row.id); err != nil {
		a.log.Warn("parked prompt not removed", "session", a.key.sessionID, "err", err)
	}
}

// restoreParks rejoins the parked lines this session queued before the last
// restart. One-shot runs refuse parks, so their stored rows drop instead.
// restoreParks hands one session's persisted parks to its actor exactly
// once per call: at the first prepare after a restart, and again when a
// rebind moved rows onto a session whose actor already attached.
func (a *sessionActor) restoreParks() {
	rows := a.mgr.takeRestoredParks(a.key.sessionID)
	if len(rows) == 0 {
		return
	}
	if a.oneshot.Load() {
		for _, row := range rows {
			a.dropPark(row)
		}
		return
	}
	// the restart may hide provider activity the queue never saw, the fresh
	// busy floor below waits one full window before any of it flushes
	a.parked = append(a.parked, rows...)
	a.log.Info("parked prompts restored", "session", a.key.sessionID, "count", len(rows))
}

// handleRestoreParks applies a rebind's moved parks onto a live actor.
func (a *sessionActor) handleRestoreParks() {
	a.restoreParks()
	if len(a.parked) > 0 {
		a.busyFloor = time.Now()
	}
	a.refreshStatus()
	a.schedulePark()
}

// parkPreview returns the oldest parked prompt's display text, secrets
// withheld, empty when no parked line is a plain prompt.
func parkPreview(rows []parkedSubmit) string {
	if len(rows) == 0 {
		return ""
	}
	line := command.ParseLine(rows[0].params.Line)
	if line.Kind != command.KindPrompt {
		return ""
	}
	if session.HasSecretPrefix(recallSecretPrefix, line.Rest) {
		return "secret prompt"
	}
	return digestText(line.Rest)
}

// parkRows names every parked prompt for the snapshot payload, oldest first.
// Only plain prompts travel: shell and slash lines queued without a pendingId
// have no optimistic row to resolve, and secrets redact to empty text.
func parkRows(rows []parkedSubmit) []ctl.QueueRow {
	out := make([]ctl.QueueRow, 0, len(rows))
	for _, row := range rows {
		if row.params.PendingID == "" {
			continue
		}
		line := command.ParseLine(row.params.Line)
		if line.Kind != command.KindPrompt {
			continue
		}
		var text string
		if !session.HasSecretPrefix(recallSecretPrefix, line.Rest) {
			text = digestText(line.Rest)
		}
		out = append(out, ctl.QueueRow{ID: row.params.PendingID, Text: text})
	}
	return out
}

// serveState pairs the reconciled view with swarm's own facts, the shape
// init frames and snapshot polls both carry.
func (a *sessionActor) serveState() SessionState {
	st := SessionState{State: a.view.snapshot(), Oneshot: a.oneshot.Load()}
	if len(a.parked) > 0 {
		st.ParkedRows = parkRows(a.parked)
	}
	return st
}

// QueueSubmit parks one prompt line on the session until its model's provider
// has been quiet for the park window, then submits it as typed. Lines record
// into the workspace recall mirror once they land.
func (m *Manager) QueueSubmit(ctx context.Context, sessionID string, params ctl.SubmitParams) error {
	a := m.route(sessionID)
	if a == nil {
		return ErrUnknownSession
	}
	err, _ := mailboxCommand(ctx, a, func(reply chan error) actorMsg {
		return msgParkSubmit{params: params, reply: reply}
	})
	return err
}

// QueueRecall pops the newest parked prompt for edit-and-resubmit. ok is
// false when nothing is parked.
func (m *Manager) QueueRecall(ctx context.Context, sessionID string) (ctl.SubmitParams, bool, error) {
	a := m.route(sessionID)
	if a == nil {
		return ctl.SubmitParams{}, false, ErrUnknownSession
	}
	res, err := mailboxCommand(ctx, a, func(reply chan cmdParkRecall) actorMsg {
		return msgParkRecall{reply: reply}
	})
	if err != nil {
		return ctl.SubmitParams{}, false, err
	}
	return res.params, res.ok, res.err
}

// loadParks mirrors the parked rows persisted before this manager started,
// grouped by session so a re-adopted session's actor can pick its queue back
// up. Best effort: unreadable rows log and stay lost.
func (m *Manager) loadParks(ctx context.Context) {
	rows, err := m.parkStore.LoadParks(ctx)
	if err != nil {
		m.log.Warn("reading parked prompts failed", "err", err)
		return
	}
	for _, p := range rows {
		m.restoredParks[p.SessionID] = append(m.restoredParks[p.SessionID], parkedSubmit{
			id:       p.ID,
			params:   ctl.SubmitParams{Line: p.Line, PendingID: p.PendingID},
			queuedAt: p.QueuedAt,
		})
	}
}

// takeRestoredParks hands one session's persisted parks to its actor exactly
// once, at the first prepare after a restart. Live actors own their queues:
// nothing reloads while the manager runs.
func (m *Manager) takeRestoredParks(sessionID string) []parkedSubmit {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.restoredParks[sessionID]
	delete(m.restoredParks, sessionID)
	return rows
}
