package app

import (
	"context"
	"errors"
	"time"

	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	"github.com/jentfoo/ajent-swarm/pkg/store"
)

// childStore adapts the SQLite store to fleet's ChildStore interface, so
// neither package carries the other's types.
type childStore struct{ st *store.Store }

func (a childStore) CreateChild(ctx context.Context, rec fleet.ChildRecord) (int64, error) {
	return a.st.CreateChild(ctx, childRow(rec))
}

func (a childStore) CreateChildIfAbsent(ctx context.Context, rec fleet.ChildRecord) (int64, bool, error) {
	return a.st.CreateChildIfAbsent(ctx, childRow(rec))
}

func (a childStore) UpdateChild(ctx context.Context, rec fleet.ChildRecord) error {
	return a.st.UpdateChild(ctx, childRow(rec))
}

func (a childStore) DeleteChild(ctx context.Context, id int64) error {
	return a.st.DeleteChild(ctx, id)
}

// childRow maps fleet's record onto the store row: identity, origin and
// spawn facts ride the insert, exit facts the update.
func childRow(rec fleet.ChildRecord) store.Child {
	return store.Child{
		ID:            rec.ID,
		PID:           rec.PID,
		SessionID:     rec.SessionID,
		SessionName:   rec.SessionName,
		Workspace:     rec.Workspace,
		Argv:          rec.Argv,
		LogPath:       rec.LogPath,
		StartedAt:     rec.StartedAt,
		ExitedAt:      rec.ExitedAt,
		ExitCode:      rec.ExitCode,
		ExitNote:      rec.ExitNote,
		LogTail:       rec.LogTail,
		Origin:        rec.Origin,
		Oneshot:       rec.Oneshot,
		LaunchMode:    rec.LaunchMode,
		LaunchTarget:  rec.LaunchTarget,
		Model:         rec.Model,
		CommandPrefix: rec.CommandPrefix,
	}
}

func (a childStore) Children(ctx context.Context) ([]fleet.ChildRecord, error) {
	rows, err := a.st.Children(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.ChildRecord, 0, len(rows))
	for _, ch := range rows {
		out = append(out, fleet.ChildRecord{
			ID:            ch.ID,
			PID:           ch.PID,
			SessionID:     ch.SessionID,
			SessionName:   ch.SessionName,
			Workspace:     ch.Workspace,
			Argv:          ch.Argv,
			LogPath:       ch.LogPath,
			StartedAt:     ch.StartedAt,
			ExitedAt:      ch.ExitedAt,
			ExitCode:      ch.ExitCode,
			ExitNote:      ch.ExitNote,
			LogTail:       ch.LogTail,
			Origin:        ch.Origin,
			Oneshot:       ch.Oneshot,
			LaunchMode:    ch.LaunchMode,
			LaunchTarget:  ch.LaunchTarget,
			Model:         ch.Model,
			CommandPrefix: ch.CommandPrefix,
		})
	}
	return out, nil
}

// titleStore adapts the SQLite store to fleet's TitleStore interface.
type titleStore struct{ st *store.Store }

func (a titleStore) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	return a.st.SetSessionTitle(ctx, sessionID, title)
}

func (a titleStore) SessionTitles(ctx context.Context) (map[string]string, error) {
	return a.st.SessionTitles(ctx)
}

func (a titleStore) SessionTitle(ctx context.Context, sessionID string) (string, bool, error) {
	return a.st.SessionTitle(ctx, sessionID)
}

// settingsStore adapts the SQLite store to fleet's SettingsStore interface.
type settingsStore struct{ st *store.Store }

func (a settingsStore) Setting(ctx context.Context, key string) (string, error) {
	return a.st.Setting(ctx, key)
}

func (a settingsStore) SetSetting(ctx context.Context, key, value string) error {
	return a.st.SetSetting(ctx, key, value)
}

// recallStore adapts the SQLite store to fleet's RecallStore interface.
type recallStore struct{ st *store.Store }

func (a recallStore) RecordRecallLine(ctx context.Context,
	workspace, text string, at time.Time,
) (int64, error) {
	return a.st.RecordRecallLine(ctx, workspace, text, at)
}

func (a recallStore) ScrubRecallLine(ctx context.Context, id int64) error {
	err := a.st.ScrubRecallLine(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil // the cap already pruned the row, nothing to withhold
	}
	return err
}

func (a recallStore) RecallLines(ctx context.Context,
	workspace, query string, limit int,
) ([]fleet.RecallLine, error) {
	rows, err := a.st.RecallLines(ctx, workspace, query, limit)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.RecallLine, len(rows))
	for i, r := range rows {
		out[i] = fleet.RecallLine{ID: r.ID, Text: r.Text, CreatedAt: r.CreatedAt}
	}
	return out, nil
}

// ackStore adapts the SQLite store to fleet's AckStore interface.
type ackStore struct{ st *store.Store }

func (a ackStore) AckDialog(ctx context.Context,
	sessionID string, pid int, dialogID uint64, at time.Time,
) error {
	return a.st.AckDialog(ctx, sessionID, pid, dialogID, at)
}

func (a ackStore) AckTurn(ctx context.Context,
	sessionID string, turnEnd int64, at time.Time,
) error {
	return a.st.AckTurn(ctx, sessionID, turnEnd, at)
}

func (a ackStore) DialogAcks(ctx context.Context) ([]fleet.DialogAck, error) {
	rows, err := a.st.DialogAcks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.DialogAck, len(rows))
	for i, r := range rows {
		out[i] = fleet.DialogAck{
			SessionID: r.SessionID, PID: r.PID,
			DialogID: r.DialogID, AckedAt: r.AckedAt,
		}
	}
	return out, nil
}

func (a ackStore) TurnAcks(ctx context.Context) (map[string]int64, error) {
	return a.st.TurnAcks(ctx)
}

// chainStore adapts the SQLite store to fleet's ChainStore interface.
type chainStore struct{ st *store.Store }

func (a chainStore) SaveChain(ctx context.Context, ch fleet.Chain) error {
	return a.st.SaveChain(ctx, chainRow(ch))
}

func (a chainStore) DeleteChain(ctx context.Context, id string) error {
	return a.st.DeleteChain(ctx, id)
}

func (a chainStore) LoadChains(ctx context.Context) ([]fleet.Chain, error) {
	rows, err := a.st.LoadChains(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.Chain, len(rows))
	for i, ch := range rows {
		out[i] = fleet.Chain{
			ID: ch.ID, ParentID: ch.ParentID, ChildID: ch.ChildID,
			FinalPrompt: ch.FinalPrompt, ChildPrompt: ch.ChildPrompt, Command: ch.Command,
			StopParent: ch.StopParent, PendingID: ch.PendingID, FinalAt: ch.FinalAt,
			State: ch.State, Reason: ch.Reason, Mark: ch.Mark,
			CreatedAt: ch.CreatedAt, UpdatedAt: ch.UpdatedAt,
		}
	}
	return out, nil
}

// chainRow maps fleet's record onto the store row verbatim.
func chainRow(ch fleet.Chain) store.Chain {
	return store.Chain{
		ID: ch.ID, ParentID: ch.ParentID, ChildID: ch.ChildID,
		FinalPrompt: ch.FinalPrompt, ChildPrompt: ch.ChildPrompt, Command: ch.Command,
		StopParent: ch.StopParent, PendingID: ch.PendingID, FinalAt: ch.FinalAt,
		State: ch.State, Reason: ch.Reason, Mark: ch.Mark,
		CreatedAt: ch.CreatedAt, UpdatedAt: ch.UpdatedAt,
	}
}

// parkStore adapts the SQLite store to fleet's ParkStore interface.
type parkStore struct{ st *store.Store }

func (a parkStore) SavePark(ctx context.Context, p fleet.ParkedPrompt) (int64, error) {
	return a.st.SavePark(ctx, store.Park{
		SessionID: p.SessionID, Line: p.Line, PendingID: p.PendingID,
		QueuedAt: p.QueuedAt.UnixMilli(),
	})
}

func (a parkStore) DeletePark(ctx context.Context, id int64) error {
	return a.st.DeletePark(ctx, id)
}

func (a parkStore) ClearParks(ctx context.Context, sessionID string) error {
	return a.st.ClearParks(ctx, sessionID)
}

func (a parkStore) LoadParks(ctx context.Context) ([]fleet.ParkedPrompt, error) {
	rows, err := a.st.LoadParks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.ParkedPrompt, len(rows))
	for i, p := range rows {
		var queuedAt time.Time
		if p.QueuedAt != 0 {
			queuedAt = time.UnixMilli(p.QueuedAt)
		}
		out[i] = fleet.ParkedPrompt{
			ID: p.ID, SessionID: p.SessionID, Line: p.Line,
			PendingID: p.PendingID, QueuedAt: queuedAt,
		}
	}
	return out, nil
}

// groupStore adapts the SQLite store to fleet's GroupStore interface.
type groupStore struct{ st *store.Store }

func (a groupStore) SaveGroup(ctx context.Context, g fleet.Group) error {
	return a.st.SaveGroup(ctx, groupRow(g))
}

func (a groupStore) AssignSessions(ctx context.Context, groupID string, sessionIDs []string) error {
	return a.st.AssignSessions(ctx, groupID, sessionIDs)
}

func (a groupStore) DeleteGroup(ctx context.Context, id string) error {
	return a.st.DeleteGroup(ctx, id)
}

func (a groupStore) LoadGroups(ctx context.Context) ([]fleet.Group, error) {
	rows, err := a.st.LoadGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.Group, len(rows))
	for i, g := range rows {
		out[i] = fleet.Group{
			ID: g.ID, Name: g.Name, Color: g.Color, Members: g.Members,
			CreatedAt: g.CreatedAt, UpdatedAt: g.UpdatedAt,
		}
	}
	return out, nil
}

// groupRow maps fleet's record onto the store row verbatim.
func groupRow(g fleet.Group) store.Group {
	return store.Group{
		ID: g.ID, Name: g.Name, Color: g.Color,
		CreatedAt: g.CreatedAt, UpdatedAt: g.UpdatedAt,
	}
}

// recoveryStore adapts the SQLite store to fleet's RecoveryStore interface.
type recoveryStore struct{ st *store.Store }

func (a recoveryStore) LoadRecovery(ctx context.Context) (fleet.RecoveryRecord, bool, error) {
	rec, ok, err := a.st.LoadRecovery(ctx)
	return fleet.RecoveryRecord{
		State: rec.State, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
		ResolvedAt: rec.ResolvedAt, Payload: rec.Payload,
	}, ok, err
}

func (a recoveryStore) SaveRecovery(ctx context.Context, rec fleet.RecoveryRecord) error {
	return a.st.SaveRecovery(ctx, store.Recovery{
		State: rec.State, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
		ResolvedAt: rec.ResolvedAt, Payload: rec.Payload,
	})
}

func (a recoveryStore) RebindSession(ctx context.Context, oldID, newID string) error {
	return a.st.RebindSession(ctx, oldID, newID)
}
