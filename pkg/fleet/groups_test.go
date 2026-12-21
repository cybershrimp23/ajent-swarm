package fleet

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
)

// memGroupStore is an in-memory GroupStore for manager-level tests. The
// manager touches it from handler goroutines and the start path, so every
// access locks.
type memGroupStore struct {
	mu      sync.Mutex
	groups  map[string]Group
	members map[string]string // session id -> group id
	addedAt map[string]int64  // session id -> assignment stamp, orders members
	next    int64
}

func newMemGroupStore() *memGroupStore {
	return &memGroupStore{
		groups:  make(map[string]Group),
		members: make(map[string]string),
		addedAt: make(map[string]int64),
	}
}

func (s *memGroupStore) SaveGroup(_ context.Context, g Group) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := g
	row.Members = nil // members are written separately, like the SQLite store
	s.groups[g.ID] = row
	return nil
}

func (s *memGroupStore) AssignSessions(_ context.Context, groupID string, sessionIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range sessionIDs {
		if groupID == "" {
			delete(s.members, id)
			continue
		}
		s.members[id] = groupID
		s.next++
		s.addedAt[id] = s.next
	}
	return nil
}

func (s *memGroupStore) DeleteGroup(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.groups, id)
	for sessionID, groupID := range s.members {
		if groupID == id {
			delete(s.members, sessionID)
		}
	}
	return nil
}

func (s *memGroupStore) LoadGroups(_ context.Context) ([]Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]Group, 0, len(s.groups))
	for id := range s.groups {
		out = append(out, s.rowOfLocked(id))
	}
	slices.SortFunc(out, func(a, b Group) int { return int(a.CreatedAt - b.CreatedAt) })
	return out, nil
}

// rowOfLocked reads one stored record beside its membership for assertions.
// An unknown id answers a zero record.
func (s *memGroupStore) rowOfLocked(id string) Group {
	row := s.groups[id]
	row.Members = []string{}
	for sessionID, groupID := range s.members {
		if groupID == id {
			row.Members = append(row.Members, sessionID)
		}
	}
	slices.SortFunc(row.Members, func(a, b string) int {
		return int(s.addedAt[a] - s.addedAt[b])
	})
	return row
}

// rowOf reads one stored record beside its membership.
func (s *memGroupStore) rowOf(id string) Group {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rowOfLocked(id)
}

// newGroupFleet starts a fast manager with the given group store plus one
// serving stub named parent.
func newGroupFleet(t *testing.T, gs GroupStore) (*Manager, *fleettest.Stub, string) {
	t.Helper()
	home := testutil.IsolateDir(t)
	m := New(Options{
		Log:           testLogger(),
		Discover:      discoverAt(home),
		SavedSessions: savedAt(home),
		PollInterval:  testPoll,
		BackoffBase:   testBackoff,
		BackoffMax:    testBackoffHi,
		GroupStore:    gs,
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	f := fleettest.New(t, home, fleettest.Options{SessionID: "01PARENTSESSION00000A"})
	f.SetSnapshot(ctl.State{Session: ctl.Session{ID: f.SessionID()}})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	return m, f, home
}

// groupOfSession finds the registry record naming one session through the
// membership index.
func groupOfSession(t *testing.T, m *Manager, sessionID string) (Group, bool) {
	t.Helper()
	m.mu.Lock()
	id := m.groupOf[sessionID]
	m.mu.Unlock()
	if id == "" {
		return Group{}, false
	}
	return m.Group(id)
}

// ptr builds one optional patch field from a plain value.
func ptr[T any](v T) *T { return &v }

// endStub ends one stub's run and waits for its listing row to read exited.
func endStub(t *testing.T, m *Manager, f *fleettest.Stub) {
	t.Helper()
	f.Exit("done")
	require.Eventually(t, func() bool {
		for _, st := range m.Sessions() {
			if st.SessionID == f.SessionID() {
				return st.State == ChildExited
			}
		}
		return false
	}, 2*time.Second, testPoll)
}

// addChainRow registers one chain record without starting its pump, so group
// tests script links deterministically.
func addChainRow(m *Manager, id, parent, child string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chains[id] = &chainRun{seq: m.nextChainSeqLocked(), ch: Chain{
		ID: id, ParentID: parent, ChildID: child, State: ChainDone,
	}}
}

func TestGroupWith(t *testing.T) {
	t.Parallel()
	t.Run("creates_a_group", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		assert.Empty(t, g.Name) // auto groups start unnamed
		assert.Equal(t, 1, g.Color)
		assert.ElementsMatch(t,
			[]string{parent.SessionID(), child.SessionID()}, g.Members)

		// the row and its membership persisted together
		row := store.rowOf(g.ID)
		assert.ElementsMatch(t,
			[]string{parent.SessionID(), child.SessionID()}, row.Members)
	})

	t.Run("joins_in_both_directions", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		_, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		// an ungrouped anchor joins the grouped side
		third := chainStub(t, m, home, "01THIRDSESSION000000C")
		g, err := m.GroupWith(t.Context(), third.SessionID(), parent.SessionID())
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{
			parent.SessionID(), child.SessionID(), third.SessionID()}, g.Members)

		// a grouped anchor absorbs the ungrouped session
		fourth := chainStub(t, m, home, "01FOURTHSESSION00000D")
		g, err = m.GroupWith(t.Context(), parent.SessionID(), fourth.SessionID())
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{
			parent.SessionID(), child.SessionID(), third.SessionID(),
			fourth.SessionID()}, g.Members)

		assert.Len(t, store.rowOf(g.ID).Members, 4) // every join wrote through
	})

	t.Run("moves_only_the_dragged", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		_, err = m.UpdateGroup(t.Context(), first.ID, GroupPatch{Name: ptr("the task"), Color: ptr(2)})
		require.NoError(t, err)

		x := chainStub(t, m, home, "01FIFTHSESSION000000E")
		y := chainStub(t, m, home, "01SIXTHSESSION0000000F")
		second, err := m.GroupWith(t.Context(), x.SessionID(), y.SessionID())
		require.NoError(t, err)

		g, err := m.GroupWith(t.Context(), parent.SessionID(), x.SessionID())
		require.NoError(t, err)
		assert.Equal(t, first.ID, g.ID) // the anchor's group survives
		assert.Equal(t, "the task", g.Name)
		assert.Equal(t, 2, g.Color)
		// the dragged session joins alone, its former group keeps y behind
		assert.ElementsMatch(t, []string{
			parent.SessionID(), child.SessionID(), x.SessionID()}, g.Members)

		left, ok := m.Group(second.ID)
		require.True(t, ok)
		assert.Equal(t, []string{y.SessionID()}, left.Members)
	})

	t.Run("reverse_drag_moves_the_dragged", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		x := chainStub(t, m, home, "01FIFTHSESSION000000E")
		y := chainStub(t, m, home, "01SIXTHSESSION0000000F")
		second, err := m.GroupWith(t.Context(), x.SessionID(), y.SessionID())
		require.NoError(t, err)

		// dragging the named group's member onto the other side moves it alone
		// too: whichever way the drag runs, only the dragged session migrates
		g, err := m.GroupWith(t.Context(), x.SessionID(), parent.SessionID())
		require.NoError(t, err)
		assert.Equal(t, second.ID, g.ID) // the dropped-on group survives
		assert.ElementsMatch(t, []string{
			x.SessionID(), y.SessionID(), parent.SessionID()}, g.Members)

		left, ok := m.Group(first.ID)
		require.True(t, ok)
		assert.Equal(t, []string{child.SessionID()}, left.Members)
	})

	t.Run("emptied_former_group_reclaims", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		x := chainStub(t, m, home, "01FIFTHSESSION000000E")
		m.mu.Lock()
		second := m.newGroupLocked([]string{x.SessionID()}).g.ID
		m.mu.Unlock()

		g, err := m.GroupWith(t.Context(), parent.SessionID(), x.SessionID())
		require.NoError(t, err)
		assert.Equal(t, first.ID, g.ID)

		// the move emptied x's former group and reclaimed it at once
		_, ok := m.Group(second)
		assert.False(t, ok)
		assert.Empty(t, store.rowOf(second).Members)
	})

	t.Run("same_group_answers_without_a_write", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		again, err := m.GroupWith(t.Context(), child.SessionID(), parent.SessionID())
		require.NoError(t, err)
		assert.Equal(t, first.UpdatedAt, again.UpdatedAt)
		assert.Equal(t, first.UpdatedAt, store.rowOf(first.ID).UpdatedAt) // nothing wrote through
	})

	t.Run("moves_a_selection_into_the_anchors_group", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		x := chainStub(t, m, home, "01THIRDSESSION000000C")
		y := chainStub(t, m, home, "01FOURTHSESSION00000D")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		_, err = m.UpdateGroup(t.Context(), first.ID, GroupPatch{Name: ptr("the task"), Color: ptr(2)})
		require.NoError(t, err)

		// one write moves the whole carried selection into the anchor's group,
		// keeping its name and color
		g, err := m.GroupWith(t.Context(), parent.SessionID(), x.SessionID(), y.SessionID())
		require.NoError(t, err)
		assert.Equal(t, first.ID, g.ID) // the anchor's group survives with its facts
		assert.Equal(t, "the task", g.Name)
		assert.Equal(t, 2, g.Color)
		assert.ElementsMatch(t, []string{
			parent.SessionID(), child.SessionID(), x.SessionID(), y.SessionID()}, g.Members)
		assert.ElementsMatch(t, g.Members, store.rowOf(g.ID).Members)
	})

	t.Run("ungrouped_anchor_joins_a_sole_group", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		x := chainStub(t, m, home, "01THIRDSESSION000000C")
		y := chainStub(t, m, home, "01FOURTHSESSION00000D")
		first, err := m.GroupWith(t.Context(), x.SessionID(), y.SessionID())
		require.NoError(t, err)
		_, err = m.UpdateGroup(t.Context(), first.ID, GroupPatch{Name: ptr("the task"), Color: ptr(3)})
		require.NoError(t, err)

		// the grouped side wins: an ungrouped anchor with one grouped and one
		// ungrouped other joins that group whole, like a pair drag does
		g, err := m.GroupWith(t.Context(), parent.SessionID(), x.SessionID(), child.SessionID())
		require.NoError(t, err)
		assert.Equal(t, first.ID, g.ID)
		assert.Equal(t, "the task", g.Name)
		assert.ElementsMatch(t, []string{
			parent.SessionID(), child.SessionID(), x.SessionID(), y.SessionID()}, g.Members)

		row := store.rowOf(g.ID)
		assert.ElementsMatch(t, g.Members, row.Members)
	})

	t.Run("split_sides_open_one_new_group", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		x := chainStub(t, m, home, "01THIRDSESSION000000C")
		y := chainStub(t, m, home, "01FOURTHSESSION00000D")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		second, err := m.GroupWith(t.Context(), x.SessionID(), y.SessionID())
		require.NoError(t, err)

		// an ungrouped batch member with the others split across two groups
		// opens one new group over them all instead of guessing a side
		z := chainStub(t, m, home, "01FIFTHSESSION000000E")
		g, err := m.GroupWith(t.Context(), z.SessionID(), parent.SessionID(), x.SessionID())
		require.NoError(t, err)
		assert.NotEqual(t, first.ID, g.ID)
		assert.NotEqual(t, second.ID, g.ID)
		assert.ElementsMatch(t, []string{
			z.SessionID(), parent.SessionID(), x.SessionID()}, g.Members)

		// the members left behind keep their former groups, in the registry and
		// on disk
		left, ok := m.Group(first.ID)
		require.True(t, ok)
		assert.Equal(t, []string{child.SessionID()}, left.Members)
		left, ok = m.Group(second.ID)
		require.True(t, ok)
		assert.Equal(t, []string{y.SessionID()}, left.Members)
	})

	t.Run("same_group_selection_answers_without_a_write", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		x := chainStub(t, m, home, "01THIRDSESSION000000C")
		_, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		first, err := m.GroupWith(t.Context(), parent.SessionID(), x.SessionID())
		require.NoError(t, err)

		// a drag whose whole selection already shares the anchor's group is a
		// no-op that never clears an auto-group pause either
		again, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID(), x.SessionID())
		require.NoError(t, err)
		assert.Equal(t, first.ID, again.ID)
		assert.Equal(t, first.UpdatedAt, again.UpdatedAt)
		assert.Equal(t, first.UpdatedAt, store.rowOf(first.ID).UpdatedAt) // nothing wrote through
	})

	t.Run("refuses_self_and_unknown_sessions", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		_, err := m.GroupWith(t.Context(), parent.SessionID(), parent.SessionID())
		require.ErrorIs(t, err, ErrGroupInvalid)

		// a selection naming the anchor refuses too: the pair form's rule holds
		// for any batch shape
		_, err = m.GroupWith(t.Context(), parent.SessionID(), child.SessionID(), parent.SessionID())
		require.ErrorIs(t, err, ErrGroupInvalid)

		// one unknown member refuses the whole batch before any move lands
		_, err = m.GroupWith(t.Context(), parent.SessionID(), child.SessionID(), "01MISSING000000000")
		require.ErrorIs(t, err, ErrUnknownSession)
	})

	t.Run("refuses_two_ended_sessions", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		endStub(t, m, child)
		endStub(t, m, parent)

		// the listing keeps both rows, but a group over two ended sessions
		// would dissolve in the same breath
		_, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.ErrorIs(t, err, ErrGroupInvalid)
		_, ok := groupOfSession(t, m, parent.SessionID())
		assert.False(t, ok)
	})

	t.Run("refuses_past_the_cap", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		m.mu.Lock()
		for i := range maxGroups {
			m.newGroupLocked([]string{"01FILLER0000000" + string(rune('a'+i))})
		}
		m.mu.Unlock()

		_, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.ErrorIs(t, err, ErrTooManyGroups)
	})

	t.Run("dead_groups_reclaim_before_the_cap_counts", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		m.groupsAdopted.Store(true)
		m.mu.Lock()
		for i := range maxGroups {
			m.newGroupLocked([]string{"01GONE000000000" + string(rune('a'+i))}) // no listing row
		}
		m.mu.Unlock()

		// the sweep has not run, yet the ended registry never crowds out a live one
		_, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
	})
}

func TestGroupSessions(t *testing.T) {
	t.Parallel()
	t.Run("moves_only_the_named_sessions", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		x := chainStub(t, m, home, "01THIRDSESSION000000C")
		y := chainStub(t, m, home, "01FOURTHSESSION00000D")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		second, err := m.GroupWith(t.Context(), x.SessionID(), y.SessionID())
		require.NoError(t, err)

		// a duplicate in the batch names one session, not two
		g, err := m.GroupSessions(t.Context(), []string{
			parent.SessionID(), x.SessionID(), parent.SessionID(),
		})
		require.NoError(t, err)
		assert.NotEqual(t, first.ID, g.ID)
		assert.NotEqual(t, second.ID, g.ID)
		assert.Empty(t, g.Name) // auto groups start unnamed
		assert.ElementsMatch(t, []string{parent.SessionID(), x.SessionID()}, g.Members)
		assert.ElementsMatch(t, []string{parent.SessionID(), x.SessionID()}, store.rowOf(g.ID).Members)

		// the members left behind keep their former groups, in the registry and
		// on disk
		left, ok := m.Group(first.ID)
		require.True(t, ok)
		assert.Equal(t, []string{child.SessionID()}, left.Members)
		assert.Equal(t, []string{child.SessionID()}, store.rowOf(first.ID).Members)
		left, ok = m.Group(second.ID)
		require.True(t, ok)
		assert.Equal(t, []string{y.SessionID()}, left.Members)
		assert.Equal(t, []string{y.SessionID()}, store.rowOf(second.ID).Members)
	})

	t.Run("dedupes_and_refuses_small_batches", func(t *testing.T) {
		t.Parallel()
		m, parent, _ := newGroupFleet(t, nil)

		_, err := m.GroupSessions(t.Context(), []string{parent.SessionID(), parent.SessionID(), " "})
		require.ErrorIs(t, err, ErrGroupInvalid)
		_, err = m.GroupSessions(t.Context(), nil)
		require.ErrorIs(t, err, ErrGroupInvalid)
	})

	t.Run("refuses_unknown_and_all_ended", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		_, err := m.GroupSessions(t.Context(), []string{parent.SessionID(), "01MISSING000000000"})
		require.ErrorIs(t, err, ErrUnknownSession)

		endStub(t, m, child)
		endStub(t, m, parent)
		_, err = m.GroupSessions(t.Context(), []string{parent.SessionID(), child.SessionID()})
		require.ErrorIs(t, err, ErrGroupInvalid)
	})

	t.Run("same_group_answers_without_a_write", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		again, err := m.GroupSessions(t.Context(), []string{parent.SessionID(), child.SessionID()})
		require.NoError(t, err)
		assert.Equal(t, first.ID, again.ID)
		assert.Equal(t, first.UpdatedAt, again.UpdatedAt)
		assert.Equal(t, first.UpdatedAt, store.rowOf(first.ID).UpdatedAt) // nothing wrote through
	})

	t.Run("splits_a_subset_out_of_a_group", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		third := chainStub(t, m, home, "01THIRDSESSION000000C")
		first, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		_, err = m.GroupWith(t.Context(), parent.SessionID(), third.SessionID())
		require.NoError(t, err)

		// two of the three members form a new group, the third stays behind
		g, err := m.GroupSessions(t.Context(), []string{parent.SessionID(), child.SessionID()})
		require.NoError(t, err)
		assert.NotEqual(t, first.ID, g.ID)
		assert.ElementsMatch(t, []string{parent.SessionID(), child.SessionID()}, g.Members)
		left, ok := m.Group(first.ID)
		require.True(t, ok)
		assert.Equal(t, []string{third.SessionID()}, left.Members)
		assert.Equal(t, []string{third.SessionID()}, store.rowOf(first.ID).Members)
	})

	t.Run("refuses_past_the_cap", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		m.mu.Lock()
		for i := range maxGroups {
			m.newGroupLocked([]string{"01FILLER0000000" + string(rune('a'+i))})
		}
		m.mu.Unlock()

		_, err := m.GroupSessions(t.Context(), []string{parent.SessionID(), child.SessionID()})
		require.ErrorIs(t, err, ErrTooManyGroups)
	})
}

func TestGroupChainInherit(t *testing.T) {
	t.Parallel()
	t.Run("parent_grouped_takes_the_child", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		mate := chainStub(t, m, home, "01THIRDSESSION000000C")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), mate.SessionID())
		require.NoError(t, err)

		addChainRow(m, "chn_1", parent.SessionID(), child.SessionID())
		m.inheritChainGroup(parent.SessionID(), child.SessionID())

		got, ok := groupOfSession(t, m, child.SessionID())
		require.True(t, ok)
		assert.Equal(t, g.ID, got.ID)
		assert.ElementsMatch(t, []string{
			parent.SessionID(), mate.SessionID(), child.SessionID()}, got.Members)
	})

	t.Run("parent_ungrouped_opens_one", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		addChainRow(m, "chn_1", parent.SessionID(), child.SessionID())
		m.inheritChainGroup(parent.SessionID(), child.SessionID())

		got, ok := groupOfSession(t, m, child.SessionID())
		require.True(t, ok)
		assert.Empty(t, got.Name)
		assert.ElementsMatch(t,
			[]string{parent.SessionID(), child.SessionID()}, got.Members)

		row := store.rowOf(got.ID)
		assert.ElementsMatch(t,
			[]string{parent.SessionID(), child.SessionID()}, row.Members)
	})

	t.Run("descendants_follow_and_mates_stay", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		deep := chainStub(t, m, home, "01THIRDSESSION000000C")
		mate := chainStub(t, m, home, "01FOURTHSESSION00000D")
		witness := chainStub(t, m, home, "01FIFTHSESSION000000E")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), mate.SessionID())
		require.NoError(t, err)
		deepGroup, err := m.GroupWith(t.Context(), deep.SessionID(), witness.SessionID())
		require.NoError(t, err)

		addChainRow(m, "chn_1", parent.SessionID(), child.SessionID())
		addChainRow(m, "chn_2", child.SessionID(), deep.SessionID())
		m.inheritChainGroup(parent.SessionID(), child.SessionID())

		got, ok := groupOfSession(t, m, deep.SessionID())
		require.True(t, ok)
		assert.Equal(t, g.ID, got.ID) // the user-grouped descendant follows too
		assert.ElementsMatch(t, []string{
			parent.SessionID(), mate.SessionID(), child.SessionID(),
			deep.SessionID()}, got.Members)

		// deep's former groupmate stays behind in its own group
		left, ok := m.Group(deepGroup.ID)
		require.True(t, ok)
		assert.Equal(t, []string{witness.SessionID()}, left.Members)
	})

	t.Run("create_chain_opens_a_group", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newChainFleet(t)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		_, err := m.CreateChain(t.Context(), parent.SessionID(), child.SessionID(),
			ChainParams{ChildPrompt: "continue"})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			g, ok := groupOfSession(t, m, child.SessionID())
			return ok && slices.Contains(g.Members, parent.SessionID())
		}, 2*time.Second, testPoll)
	})
}

func TestGroupWorkspaceInherit(t *testing.T) {
	t.Parallel()
	t.Run("no_mate_stays_ungrouped", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, _ := newGroupFleet(t, store)

		// the lone session of its directory lists ungrouped, nothing writes
		assert.Nil(t, m.inheritWorkspaceGroup(parent.SessionID(), "/repo"))
		_, ok := groupOfSession(t, m, parent.SessionID())
		assert.False(t, ok)
		assert.Empty(t, store.groups) // no row and no membership ever landed
	})

	t.Run("joins_the_directory_group", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		mate2 := chainStubWorkspace(t, m, home, "01MATE2SESSION00000B", dir)

		// the directory's own group takes the launch in
		g, err := m.GroupWith(t.Context(), mate.SessionID(), mate2.SessionID())
		require.NoError(t, err)

		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "joined", got.Action)
		assert.Equal(t, g.ID, got.ID)
		assert.Equal(t, 3, got.Members)

		grp, ok := groupOfSession(t, m, fresh.SessionID())
		require.True(t, ok)
		assert.Equal(t, g.ID, grp.ID)
		assert.ElementsMatch(t,
			[]string{mate.SessionID(), mate2.SessionID(), fresh.SessionID()}, grp.Members)

		// the session elsewhere stays out, and the row wrote through
		_, ok = groupOfSession(t, m, parent.SessionID())
		assert.False(t, ok)
		assert.ElementsMatch(t, grp.Members, store.rowOf(g.ID).Members)
	})

	t.Run("cross_directory_group_left_alone", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)

		// a manual group spanning directories is not the directory's group
		outsider := chainStub(t, m, home, "01OTHERSESSION0000B")
		_, err := m.GroupWith(t.Context(), mate.SessionID(), outsider.SessionID())
		require.NoError(t, err)

		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "cross_directory", got.Reason)
		_, ok := groupOfSession(t, m, fresh.SessionID())
		assert.False(t, ok)
	})

	t.Run("mixed_group_left_alone", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		other := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		away := activeStubWorkspace(t, m, home, "01AWAYMEMBER00000B", other)

		_, err := m.GroupWith(t.Context(), mate.SessionID(), away.SessionID())
		require.NoError(t, err)
		endStub(t, m, away)

		// the group's live members all sit in dir, but its ended member ran
		// elsewhere: mixed groups never absorb a launch
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "cross_directory", got.Reason)
		_, ok := groupOfSession(t, m, fresh.SessionID())
		assert.False(t, ok)

		// the mixed group stands with its own members alone
		grp, ok := groupOfSession(t, m, mate.SessionID())
		require.True(t, ok)
		assert.ElementsMatch(t,
			[]string{mate.SessionID(), away.SessionID()}, grp.Members)
	})

	t.Run("oneshot_mate_stays_out", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, _, home := newGroupFleet(t, store)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		oneshotStubWorkspace(t, m, home, "01ONESHOTSTUB0000D", dir)

		// the transient cli run in the same directory is not a mate: the group
		// opens over the real sessions alone and counts what it holds
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "created", got.Action)
		assert.Equal(t, 2, got.Members)

		grp, ok := groupOfSession(t, m, fresh.SessionID())
		require.True(t, ok)
		assert.ElementsMatch(t,
			[]string{mate.SessionID(), fresh.SessionID()}, grp.Members)
	})

	t.Run("oneshot_never_anchors_or_counts", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, _, home := newGroupFleet(t, store)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		transient := oneshotStubWorkspace(t, m, home, "01ONESHOTSTUB0000D", dir)

		// the manual group still anchors on its real member; the transient
		// member neither blocks the match nor counts in the announcement
		g, err := m.GroupWith(t.Context(), mate.SessionID(), transient.SessionID())
		require.NoError(t, err)

		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "joined", got.Action)
		assert.Equal(t, g.ID, got.ID)
		assert.Equal(t, 2, got.Members)
	})

	t.Run("oneshot_launch_stays_out", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, _, home := newGroupFleet(t, store)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		transient := oneshotStubWorkspace(t, m, home, "01ONESHOTSTUB0000D", dir)

		// an adopted transient groups nothing and announces nothing, whatever
		// its directory holds
		assert.Nil(t, m.inheritWorkspaceGroup(transient.SessionID(), dir))
		_, ok := groupOfSession(t, m, transient.SessionID())
		assert.False(t, ok)
		_, ok = groupOfSession(t, m, mate.SessionID())
		assert.False(t, ok) // the real session was never grouped either
	})

	t.Run("multiple_directory_groups_left_alone", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		c := chainStubWorkspace(t, m, home, "01MATECSESSION00000C", dir)
		d := chainStubWorkspace(t, m, home, "01MATEDSESSION00000D", dir)
		_, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		_, err = m.GroupWith(t.Context(), c.SessionID(), d.SessionID())
		require.NoError(t, err)

		// two directory groups is a split the user made, do not guess one
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000E", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "multiple_groups", got.Reason)
		_, ok := groupOfSession(t, m, fresh.SessionID())
		assert.False(t, ok)
	})

	t.Run("ungrouped_mates_open_one", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		dir := t.TempDir()
		first := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)

		// the directory's second launch groups with its ungrouped mate
		second := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(second.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "created", got.Action)
		assert.Equal(t, 2, got.Members)

		grp, ok := groupOfSession(t, m, second.SessionID())
		require.True(t, ok)
		assert.Empty(t, grp.Name) // auto groups start unnamed
		assert.ElementsMatch(t,
			[]string{first.SessionID(), second.SessionID()}, grp.Members)

		// a different workspace never joins in, and the row wrote through
		_, ok = groupOfSession(t, m, parent.SessionID())
		assert.False(t, ok)
		assert.ElementsMatch(t, grp.Members, store.rowOf(grp.ID).Members)
	})

	t.Run("ended_mate_left_alone", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		endStub(t, m, mate)

		// an ended row is not a session to group with any more
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		assert.Nil(t, m.inheritWorkspaceGroup(fresh.SessionID(), dir))
		_, ok := groupOfSession(t, m, fresh.SessionID())
		assert.False(t, ok)
	})

	t.Run("ended_same_directory_member_still_joins", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, _, home := newGroupFleet(t, store)
		dir := t.TempDir()
		liveMate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		deadMate := activeStubWorkspace(t, m, home, "01DEADMATE0000000C", dir)

		g, err := m.GroupWith(t.Context(), liveMate.SessionID(), deadMate.SessionID())
		require.NoError(t, err)
		endStub(t, m, deadMate)

		// a pure group stays the directory's even after a member ends: the
		// launch joins and the announcement counts the live ones only
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000D", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "joined", got.Action)
		assert.Equal(t, g.ID, got.ID)
		assert.Equal(t, 2, got.Members)

		grp, ok := groupOfSession(t, m, fresh.SessionID())
		require.True(t, ok)
		assert.ElementsMatch(t,
			[]string{liveMate.SessionID(), deadMate.SessionID(), fresh.SessionID()}, grp.Members)
	})

	t.Run("stored_membership_survives_resume", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		dir := t.TempDir()
		mate := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)

		outsider := chainStub(t, m, home, "01OTHERSESSION0000B")
		g, err := m.GroupWith(t.Context(), parent.SessionID(), outsider.SessionID())
		require.NoError(t, err)
		before := store.rowOf(g.ID).UpdatedAt

		// relaunching into another workspace keeps the registered membership:
		// the launch never yanks a grouped session out of its group
		assert.Nil(t, m.inheritWorkspaceGroup(parent.SessionID(), dir))

		got, ok := groupOfSession(t, m, parent.SessionID())
		require.True(t, ok)
		assert.Equal(t, g.ID, got.ID)
		assert.ElementsMatch(t,
			[]string{parent.SessionID(), outsider.SessionID()}, got.Members)
		_, ok = groupOfSession(t, m, mate.SessionID())
		assert.False(t, ok)
		assert.Equal(t, before, store.rowOf(g.ID).UpdatedAt) // nothing wrote through
	})

	t.Run("dissolved_directory_stays_dissolved", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, _, home := newGroupFleet(t, store)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		g, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)

		paused, err := m.DissolveGroup(t.Context(), g.ID, true)
		require.NoError(t, err)
		assert.Equal(t, filepath.Clean(dir), paused)

		// the next launch in the dissolved directory stays ungrouped, and the
		// skipped answer names the pause so the client can explain it
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "paused", got.Reason)
		_, ok := groupOfSession(t, m, fresh.SessionID())
		assert.False(t, ok)

		// a manual group says auto-grouping may return there
		_, err = m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		fresh2 := chainStubWorkspace(t, m, home, "01FRESH2SESSION0000D", dir)
		got = m.inheritWorkspaceGroup(fresh2.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "joined", got.Action)
	})

	t.Run("same_group_noop_keeps_pause", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		c := chainStubWorkspace(t, m, home, "01MATECSESSION00000C", dir)
		d := chainStubWorkspace(t, m, home, "01MATEDSESSION00000D", dir)
		_, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		g2, err := m.GroupWith(t.Context(), c.SessionID(), d.SessionID())
		require.NoError(t, err)
		_, err = m.DissolveGroup(t.Context(), g2.ID, true)
		require.NoError(t, err)
		m.mu.Lock()
		_, paused := m.autoGroupPaused[filepath.Clean(dir)]
		m.mu.Unlock()
		require.True(t, paused)

		// dragging two sessions already in one group changes nothing, so the
		// dissolve pause stands
		_, err = m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		m.mu.Lock()
		_, paused = m.autoGroupPaused[filepath.Clean(dir)]
		m.mu.Unlock()
		assert.True(t, paused)

		// a real join is a manual group, so auto-grouping may return
		_, err = m.GroupWith(t.Context(), a.SessionID(), c.SessionID())
		require.NoError(t, err)
		m.mu.Lock()
		_, paused = m.autoGroupPaused[filepath.Clean(dir)]
		m.mu.Unlock()
		assert.False(t, paused)
	})

	t.Run("last_member_removal_pauses", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		_, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)

		paused, err := m.RemoveFromGroup(t.Context(), b.SessionID(), true)
		require.NoError(t, err)
		assert.Empty(t, paused) // one live member still holds the group
		paused, err = m.RemoveFromGroup(t.Context(), a.SessionID(), true)
		require.NoError(t, err)
		assert.Equal(t, filepath.Clean(dir), paused) // the last member paused

		// the next launch in that directory stays ungrouped
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "paused", got.Reason)
	})

	t.Run("last_live_removal_pauses", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		_, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		endStub(t, m, b)

		// the ended mate still holds a row, so only the live one counts
		paused, err := m.RemoveFromGroup(t.Context(), a.SessionID(), true)
		require.NoError(t, err)
		assert.Equal(t, filepath.Clean(dir), paused)
	})

	t.Run("grouped_session_in_a_paused_directory_reports_no_skip", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		_, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		m.mu.Lock()
		m.autoGroupPaused[filepath.Clean(dir)] = struct{}{}
		m.mu.Unlock()

		// the membership still stands, so the pause is no skip to explain
		assert.Nil(t, m.inheritWorkspaceGroup(a.SessionID(), dir))
	})

	t.Run("undo_dissolve_keeps_auto_grouping", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		g, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)

		// the toast's undo reverts the grouping without opting the directory out
		paused, err := m.DissolveGroup(t.Context(), g.ID, false)
		require.NoError(t, err)
		assert.Empty(t, paused)
		m.mu.Lock()
		_, still := m.autoGroupPaused[filepath.Clean(dir)]
		m.mu.Unlock()
		assert.False(t, still)

		// so the next launch groups again
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "created", got.Action)
	})

	t.Run("resume_groups_the_session", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		g, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		_, err = m.DissolveGroup(t.Context(), g.ID, true)
		require.NoError(t, err)

		// the paused directory stands the next launch down
		fresh := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		got := m.inheritWorkspaceGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)

		// resuming from that toast clears the pause and groups the session now
		got = m.ResumeAutoGroup(fresh.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "created", got.Action)
		assert.Equal(t, 3, got.Members)
		m.mu.Lock()
		_, paused := m.autoGroupPaused[filepath.Clean(dir)]
		m.mu.Unlock()
		assert.False(t, paused)
		grp, ok := groupOfSession(t, m, fresh.SessionID())
		require.True(t, ok)
		assert.Equal(t, got.ID, grp.ID)
	})

	t.Run("paused_directory_survives_restart", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		settings := newSettingsMemStore()
		m := New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(home),
			SavedSessions: savedAt(home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			GroupStore:    newMemGroupStore(),
			SettingStore:  settings,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)
		dir := t.TempDir()
		a := chainStubWorkspace(t, m, home, "01MATEASESSION00000A", dir)
		b := chainStubWorkspace(t, m, home, "01MATEBSESSION00000B", dir)
		g, err := m.GroupWith(t.Context(), a.SessionID(), b.SessionID())
		require.NoError(t, err)
		_, err = m.DissolveGroup(t.Context(), g.ID, true)
		require.NoError(t, err)
		m.Stop()

		// a fresh manager over the same settings store loads the pause
		reborn := New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(home),
			SavedSessions: savedAt(home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			GroupStore:    newMemGroupStore(),
			SettingStore:  settings,
		})
		reborn.Start(t.Context())
		t.Cleanup(reborn.Stop)
		mate := chainStubWorkspace(t, reborn, home, "01MATECSESSION00000C", dir)
		got := reborn.inheritWorkspaceGroup(mate.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "paused", got.Reason)
	})

	t.Run("switch_off_stands_down", func(t *testing.T) {
		t.Parallel()
		store := newSettingsMemStore()
		home := testutil.IsolateDir(t)
		m := New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(home),
			SavedSessions: savedAt(home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			AjentBin:      fakeNamerBinOnly(t),
			SettingStore:  store,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)
		dir := t.TempDir()
		first := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		second := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)

		// the flip only stands down future launches, nothing reorganizes rows
		require.NoError(t, m.SetAutoGroupLaunches(t.Context(), false))
		assert.Nil(t, m.inheritWorkspaceGroup(second.SessionID(), dir))
		_, ok := groupOfSession(t, m, first.SessionID())
		assert.False(t, ok)
		_, ok = groupOfSession(t, m, second.SessionID())
		assert.False(t, ok)

		// flipping back on groups the next launch again
		require.NoError(t, m.SetAutoGroupLaunches(t.Context(), true))
		third := chainStubWorkspace(t, m, home, "01THIRDSESSION0000D", dir)
		got := m.inheritWorkspaceGroup(third.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "created", got.Action)
		grp, ok := groupOfSession(t, m, third.SessionID())
		require.True(t, ok)
		assert.ElementsMatch(t,
			[]string{first.SessionID(), second.SessionID(), third.SessionID()}, grp.Members)
	})

	t.Run("past_the_cap_leaves_ungrouped", func(t *testing.T) {
		t.Parallel()
		m, _, home := newGroupFleet(t, nil)
		dir := t.TempDir()
		first := chainStubWorkspace(t, m, home, "01MATESESSION00000A", dir)
		second := chainStubWorkspace(t, m, home, "01FRESHSESSION0000C", dir)
		m.mu.Lock()
		for i := range maxGroups {
			m.newGroupLocked([]string{"01FILLER0000000" + string(rune('a'+i))})
		}
		m.mu.Unlock()

		got := m.inheritWorkspaceGroup(second.SessionID(), dir)
		require.NotNil(t, got)
		assert.Equal(t, "skipped", got.Action)
		assert.Equal(t, "too_many_groups", got.Reason)
		_, ok := groupOfSession(t, m, second.SessionID())
		assert.False(t, ok)
		_, ok = groupOfSession(t, m, first.SessionID())
		assert.False(t, ok)
	})
}

func TestGroupUpdate(t *testing.T) {
	t.Parallel()
	t.Run("renames_recolors_and_clears", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		updated, err := m.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr("  the task  "), Color: ptr(3)})
		require.NoError(t, err)
		assert.Equal(t, "the task", updated.Name) // trimmed like a title
		assert.Equal(t, 3, updated.Color)
		assert.Equal(t, updated, store.rowOf(g.ID)) // the row wrote through whole

		updated, err = m.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr("")})
		require.NoError(t, err)
		assert.Empty(t, updated.Name)
		assert.Equal(t, 3, updated.Color) // an untouched field stays
	})

	t.Run("clips_overlong_names", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		updated, err := m.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr(strings.Repeat("é", 80))})
		require.NoError(t, err)
		assert.Len(t, []rune(updated.Name), maxGroupNameRunes)
	})

	t.Run("refused_patches_write_nothing", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")
		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		before := store.rowOf(g.ID)

		_, err = m.UpdateGroup(t.Context(), g.ID, GroupPatch{})
		require.ErrorIs(t, err, ErrGroupInvalid)
		_, err = m.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr("x"), Color: ptr(0)})
		require.ErrorIs(t, err, ErrGroupInvalid)
		_, err = m.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr("x"), Color: ptr(paletteSize + 1)})
		require.ErrorIs(t, err, ErrGroupInvalid)
		assert.Equal(t, before, store.rowOf(g.ID))

		_, err = m.UpdateGroup(t.Context(), "grp_missing", GroupPatch{Name: ptr("x")})
		require.ErrorIs(t, err, ErrGroupNotFound)
	})
}

func TestGroupPrune(t *testing.T) {
	t.Parallel()
	t.Run("all_ended_dissolves", func(t *testing.T) {
		t.Parallel()
		store := newMemGroupStore()
		m, parent, home := newGroupFleet(t, store)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		endStub(t, m, child)
		endStub(t, m, parent)
		m.groupsAdopted.Store(true)
		m.mu.Lock()
		m.pruneGroupsLocked()
		m.mu.Unlock()

		_, ok := m.Group(g.ID)
		assert.False(t, ok)
		assert.Empty(t, store.rowOf(g.ID).Members)
	})

	t.Run("one_live_member_persists", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		endStub(t, m, child)
		m.groupsAdopted.Store(true)
		m.mu.Lock()
		m.pruneGroupsLocked()
		m.mu.Unlock()

		_, ok := m.Group(g.ID) // the live member keeps the group by design
		assert.True(t, ok)
	})

	t.Run("unknown_members_wait_out_the_grace", func(t *testing.T) {
		t.Parallel()
		m, _, _ := newGroupFleet(t, nil)

		// a membership row naming no listed session: unknown until discovery settles
		var g Group
		m.mu.Lock()
		g = m.newGroupLocked([]string{"01UNKNOWN00000000"}).snapshot()
		m.mu.Unlock()

		m.groupsAdopted.Store(false)
		m.mu.Lock()
		m.pruneGroupsLocked()
		m.mu.Unlock()
		_, ok := m.Group(g.ID)
		assert.True(t, ok)

		m.groupsAdopted.Store(true)
		m.mu.Lock()
		m.pruneGroupsLocked()
		m.mu.Unlock()
		_, ok = m.Group(g.ID)
		assert.False(t, ok)
	})

	t.Run("remove_emptying_the_group_reclaims_it", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newGroupFleet(t, nil)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		paused, err := m.RemoveFromGroup(t.Context(), child.SessionID(), true)
		require.NoError(t, err)
		assert.Empty(t, paused)
		_, ok := m.Group(g.ID) // the live member still holds it
		require.True(t, ok)
		paused, err = m.RemoveFromGroup(t.Context(), parent.SessionID(), true)
		require.NoError(t, err)
		assert.Empty(t, paused) // these stubs carry no workspace to pause

		_, ok = m.Group(g.ID)
		assert.False(t, ok)
	})
}

func TestGroupFactsFold(t *testing.T) {
	t.Parallel()
	t.Run("listing_and_attention_carry_the_facts", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newChainFleet(t)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		g, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)
		_, err = m.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr("the task"), Color: ptr(3)})
		require.NoError(t, err)

		for _, st := range m.Sessions() {
			if st.SessionID != parent.SessionID() && st.SessionID != child.SessionID() {
				continue
			}
			assert.Equal(t, g.ID, st.GroupID)
			assert.Equal(t, "the task", st.GroupName)
			assert.Equal(t, 3, st.GroupColor)
		}
		for _, row := range m.Attention() {
			if row.SessionID != parent.SessionID() && row.SessionID != child.SessionID() {
				continue
			}
			assert.Equal(t, g.ID, row.GroupID)
			assert.Equal(t, "the task", row.GroupName)
			assert.Equal(t, 3, row.GroupColor)
		}
	})

	t.Run("fully_ended_group_folds_nothing", func(t *testing.T) {
		t.Parallel()
		m, parent, home := newChainFleet(t)
		child := chainStub(t, m, home, "01CHILDSESSION00000B")

		_, err := m.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
		require.NoError(t, err)

		endStub(t, m, child)
		endStub(t, m, parent)
		m.groupsAdopted.Store(true)

		for _, st := range m.Sessions() {
			if st.SessionID != parent.SessionID() && st.SessionID != child.SessionID() {
				continue
			}
			assert.Empty(t, st.GroupID)
			assert.Zero(t, st.GroupColor)
		}
	})
}

func TestGroupPersistence(t *testing.T) {
	t.Parallel()
	store := newMemGroupStore()
	m1, parent, home := newGroupFleet(t, store)
	child := chainStub(t, m1, home, "01CHILDSESSION00000B")

	g, err := m1.GroupWith(t.Context(), parent.SessionID(), child.SessionID())
	require.NoError(t, err)
	_, err = m1.UpdateGroup(t.Context(), g.ID, GroupPatch{Name: ptr("kept name"), Color: ptr(4)})
	require.NoError(t, err)
	m1.Stop()

	// a fresh manager over the same store loads its groups at Start
	m2 := New(Options{
		Log: testLogger(), PollInterval: testPoll,
		BackoffBase: testBackoff, BackoffMax: testBackoffHi,
		GroupStore: store,
	})
	m2.Start(t.Context())
	t.Cleanup(m2.Stop)

	rows, err := store.LoadGroups(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, g.ID, rows[0].ID)
	assert.Equal(t, "kept name", rows[0].Name)
	assert.Equal(t, 4, rows[0].Color)
	assert.ElementsMatch(t,
		[]string{parent.SessionID(), child.SessionID()}, rows[0].Members)

	// the membership index answers reads too
	got, ok := groupOfSession(t, m2, child.SessionID())
	require.True(t, ok)
	assert.Equal(t, g.ID, got.ID)
	assert.Equal(t, "kept name", got.Name)
}

// oneshotStubWorkspace stubs a transient cli-prompted run in one workspace:
// the registry record and hello both mark it one-shot.
func oneshotStubWorkspace(t *testing.T, m *Manager, home, sessionID, workspace string) *fleettest.Stub {
	t.Helper()
	f := fleettest.New(t, home, fleettest.Options{
		SessionID: sessionID,
		Oneshot:   true,
	})
	f.SetSnapshot(ctl.State{
		Session: ctl.Session{ID: sessionID}, Workspace: workspace, Cwd: workspace,
	})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	return f
}

// activeStubWorkspace stubs a workspace session that did something: the
// transcript keeps its ended row listed in that workspace instead of dropping
// as an empty run.
func activeStubWorkspace(t *testing.T, m *Manager, home, sessionID, workspace string) *fleettest.Stub {
	t.Helper()
	f := fleettest.New(t, home, fleettest.Options{SessionID: sessionID})
	f.SetSnapshot(ctl.State{
		Session: ctl.Session{ID: sessionID}, Workspace: workspace, Cwd: workspace,
	})
	f.WriteTranscript(t, assistantEntry(t, sessionID+"A", "", "earlier work"))
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	return f
}
