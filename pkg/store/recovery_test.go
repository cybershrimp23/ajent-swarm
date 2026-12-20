package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecovery(t *testing.T) {
	t.Parallel()

	t.Run("load_without_row", func(t *testing.T) {
		t.Parallel()
		st := newTestStore(t)

		rec, ok, err := st.LoadRecovery(t.Context())
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, rec.State)
	})

	t.Run("save_upserts_singleton", func(t *testing.T) {
		t.Parallel()
		st := newTestStore(t)
		ctx := t.Context()

		require.NoError(t, st.SaveRecovery(ctx, Recovery{
			State: "pending", CreatedAt: 100, UpdatedAt: 100, Payload: `{"v":1}`,
		}))
		require.NoError(t, st.SaveRecovery(ctx, Recovery{
			State: "resumed", CreatedAt: 100, UpdatedAt: 200, ResolvedAt: 200, Payload: `{"v":2}`,
		}))

		rec, ok, err := st.LoadRecovery(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "resumed", rec.State)
		assert.Equal(t, int64(100), rec.CreatedAt)
		assert.Equal(t, int64(200), rec.UpdatedAt)
		assert.Equal(t, int64(200), rec.ResolvedAt)
		assert.Equal(t, `{"v":2}`, rec.Payload)

		var rows int
		require.NoError(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM recovery`).Scan(&rows))
		assert.Equal(t, 1, rows)
	})
}

func TestRunSuccessors(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := t.Context()

	start := func(sessionID string) {
		t.Helper()
		_, err := st.BeginManualRun(ctx, 0, false, 10, Run{
			SessionID: sessionID, Prompt: "p", Trigger: "manual", Status: RunOK,
			StartedAt: time.UnixMilli(1),
		})
		require.NoError(t, err)
	}
	start("01OLD")
	start("01KEEP")

	// a session recreated twice walks onto its newest successor
	require.NoError(t, st.RebindSession(ctx, "01OLD", "01NEW"))
	require.NoError(t, st.RebindSession(ctx, "01NEW", "01NEWER"))

	runs, err := st.Runs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	byID := make(map[string]Run, len(runs))
	for _, r := range runs {
		byID[r.SessionID] = r
	}
	assert.Equal(t, "01NEWER", byID["01OLD"].SuccessorID)
	assert.Equal(t, "01OLD", byID["01OLD"].SessionID)
	assert.Empty(t, byID["01KEEP"].SuccessorID)

	run, err := st.RunByID(ctx, byID["01OLD"].ID)
	require.NoError(t, err)
	assert.Equal(t, "01NEWER", run.SuccessorID)
}

func TestRebindSession(t *testing.T) {
	t.Parallel()

	// seed lays every session-keyed reference onto the old id and a few rows
	// that must stay put, then answers the store.
	seed := func(t *testing.T) *Store {
		t.Helper()
		st := newTestStore(t)
		ctx := t.Context()
		require.NoError(t, st.SaveChain(ctx, Chain{
			ID: "chn_down", ParentID: "01OLD", ChildID: "01C", ChildPrompt: "go", State: "waiting",
			CreatedAt: 1, UpdatedAt: 1,
		}))
		require.NoError(t, st.SaveChain(ctx, Chain{
			ID: "chn_up", ParentID: "01P", ChildID: "01OLD", ChildPrompt: "go", State: "waiting",
			CreatedAt: 1, UpdatedAt: 1,
		}))
		require.NoError(t, st.SaveGroup(ctx, Group{ID: "grp_1", Color: 2, CreatedAt: 1, UpdatedAt: 1}))
		require.NoError(t, st.AssignSessions(ctx, "grp_1", []string{"01OLD", "01P"}))
		_, err := st.SavePark(ctx, Park{SessionID: "01OLD", Line: "next", QueuedAt: 5})
		require.NoError(t, err)
		require.NoError(t, st.SetSessionTitle(ctx, "01OLD", "Old title"))
		require.NoError(t, st.AckDialog(ctx, "01OLD", 7, 9, time.UnixMilli(5)))
		require.NoError(t, st.AckTurn(ctx, "01OLD", 50, time.UnixMilli(5)))
		_, err = st.CreateChild(ctx, Child{PID: 1, SessionID: "01OLD", StartedAt: time.UnixMilli(1)})
		require.NoError(t, err)
		// two resume jobs reach the old session, by id and by transcript
		// path; a named job reaches a name and never moves
		for _, job := range []Job{
			{Name: "by id", SpawnMode: "resume", SessionTarget: "01OLD"},
			{Name: "by path", SpawnMode: "resume", SessionTarget: "/home/you/.ajent/sessions/01OLD.jsonl"},
			{Name: "by name", SpawnMode: "session", SessionTarget: "daily"},
		} {
			_, err = st.CreateJob(ctx, job)
			require.NoError(t, err)
		}
		return st
	}

	t.Run("moves_every_reference", func(t *testing.T) {
		t.Parallel()
		st := seed(t)
		ctx := t.Context()

		require.NoError(t, st.RebindSession(ctx, "01OLD", "01NEW"))

		chains, err := st.LoadChains(ctx)
		require.NoError(t, err)
		require.Len(t, chains, 2)
		assert.Equal(t, "01NEW", chains[0].ParentID) // the downstream link follows
		assert.Equal(t, "01NEW", chains[1].ChildID)  // the upstream link follows
		assert.Equal(t, "01C", chains[0].ChildID)

		groups, err := st.LoadGroups(ctx)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		assert.ElementsMatch(t, []string{"01NEW", "01P"}, groups[0].Members)

		parks, err := st.LoadParks(ctx)
		require.NoError(t, err)
		require.Len(t, parks, 1)
		assert.Equal(t, "01NEW", parks[0].SessionID)

		title, ok, err := st.SessionTitle(ctx, "01NEW")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "Old title", title)
		_, ok, err = st.SessionTitle(ctx, "01OLD")
		require.NoError(t, err)
		assert.False(t, ok)

		dialogs, err := st.DialogAcks(ctx)
		require.NoError(t, err)
		require.Len(t, dialogs, 1)
		assert.Equal(t, "01NEW", dialogs[0].SessionID)
		turns, err := st.TurnAcks(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(50), turns["01NEW"])
		assert.NotContains(t, turns, "01OLD")

		// the child row is history, it keeps the id it served under
		children, err := st.Children(ctx)
		require.NoError(t, err)
		require.Len(t, children, 1)
		assert.Equal(t, "01OLD", children[0].SessionID)

		// resume jobs follow onto the new id, a named job keeps its name
		jobs, err := st.Jobs(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 3)
		byID, byPath, byName := jobs[0], jobs[1], jobs[2]
		assert.Equal(t, "by id", byID.Name)
		assert.Equal(t, "01NEW", byID.SessionTarget)
		assert.Equal(t, "by path", byPath.Name)
		assert.Equal(t, "01NEW", byPath.SessionTarget)
		assert.Equal(t, "by name", byName.Name)
		assert.Equal(t, "daily", byName.SessionTarget)

		// the rebind itself is recorded, so history links follow the successor
		runs, err := st.Runs(ctx, 0, 10)
		require.NoError(t, err)
		assert.Empty(t, runs)
	})

	t.Run("replaces_rows_on_the_new_id", func(t *testing.T) {
		t.Parallel()
		st := seed(t)
		ctx := t.Context()
		require.NoError(t, st.SetSessionTitle(ctx, "01NEW", "Fresh label"))
		require.NoError(t, st.AckTurn(ctx, "01NEW", 10, time.UnixMilli(6)))

		require.NoError(t, st.RebindSession(ctx, "01OLD", "01NEW"))

		title, ok, err := st.SessionTitle(ctx, "01NEW")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "Old title", title)
		turns, err := st.TurnAcks(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(50), turns["01NEW"])
	})

	t.Run("untitled_old_keeps_new_title", func(t *testing.T) {
		t.Parallel()
		st := newTestStore(t)
		ctx := t.Context()
		require.NoError(t, st.SetSessionTitle(ctx, "01NEW", "Fresh label"))

		require.NoError(t, st.RebindSession(ctx, "01OLD", "01NEW"))

		title, ok, err := st.SessionTitle(ctx, "01NEW")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "Fresh label", title)
	})

	t.Run("refuses_empty_or_equal_ids", func(t *testing.T) {
		t.Parallel()
		st := newTestStore(t)
		require.Error(t, st.RebindSession(t.Context(), "", "01NEW"))
		require.Error(t, st.RebindSession(t.Context(), "01OLD", ""))
		require.Error(t, st.RebindSession(t.Context(), "01SAME", "01SAME"))
	})
}
