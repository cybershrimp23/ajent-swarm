package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-analyze/bulk"
)

// Group bounds. maxGroups caps the registry, maxGroupNameRunes bounds one
// display name, paletteSize is the number of assignable colors, and
// groupAdoptGrace is how long a member without a listing row stays unknown
// after start.
const (
	maxGroups         = 32
	maxGroupNameRunes = 60
	paletteSize       = 8
	groupAdoptGrace   = 30 * time.Second
)

// Group refusals, the API layer maps each onto its coded response.
var (
	ErrGroupInvalid  = errors.New("invalid group")
	ErrGroupNotFound = errors.New("unknown group")
	ErrTooManyGroups = errors.New("too many groups")
)

// GroupStore persists the group registry, so groups survive service restarts.
// nil keeps groups ephemeral.
type GroupStore interface {
	SaveGroup(ctx context.Context, g Group) error
	AssignSessions(ctx context.Context, groupID string, sessionIDs []string) error
	DeleteGroup(ctx context.Context, id string) error
	LoadGroups(ctx context.Context) ([]Group, error)
}

// Group is one colored, optionally named bundle of sessions, the wire record
// verbatim. Membership partitions the live session set: at most one group per
// session, so every row carries exactly one color.
type Group struct {
	ID        string   `json:"id"`
	Name      string   `json:"name,omitempty"`
	Color     int      `json:"color"`     // 1..paletteSize
	Members   []string `json:"members"`   // session ids, oldest first
	CreatedAt int64    `json:"createdAt"` // unix milliseconds
	UpdatedAt int64    `json:"updatedAt"` // unix milliseconds
}

// GroupPatch renames or recolors one group: at least one field, an empty
// name clears it, color is a palette index.
type GroupPatch struct {
	Name  *string
	Color *int
}

// groupRun is one registered group beside its member set for O(1)
// membership. Manager.mu guards the whole struct.
type groupRun struct {
	g       Group
	members map[string]struct{}
}

// snapshot returns the record with a copied member list, safe to hand out
// past the lock.
func (r *groupRun) snapshot() Group {
	g := r.g
	g.Members = slices.Clone(g.Members)
	if g.Members == nil {
		g.Members = []string{} // an empty group still serializes members as []
	}
	return g
}

// loadGroups reads every stored group into the registry. A failed read logs
// and leaves the registry to the chain backfill.
func (m *Manager) loadGroups(ctx context.Context) {
	wctx, cancel := context.WithTimeout(ctx, storeWriteWait)
	defer cancel()
	rows, err := m.groupStore.LoadGroups(wctx)
	if err != nil {
		m.log.Warn("reading groups failed", "err", err)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range rows {
		m.addGroupLocked(g)
	}
}

// addGroupLocked registers one group and its membership edges. mu must be
// held.
func (m *Manager) addGroupLocked(g Group) *groupRun {
	run := &groupRun{g: g, members: bulk.SliceToSet(g.Members)}
	m.groups[g.ID] = run
	for _, id := range g.Members {
		m.groupOf[id] = g.ID
	}
	return run
}

// unregisterGroupLocked drops one group and every membership edge pointing
// at it. mu must be held.
func (m *Manager) unregisterGroupLocked(id string) {
	if run, ok := m.groups[id]; ok {
		for member := range run.members {
			if m.groupOf[member] == id {
				delete(m.groupOf, member)
			}
		}
	}
	delete(m.groups, id)
}

// persistGroupLocked writes one group row to the store, best effort. mu must
// be held.
func (m *Manager) persistGroupLocked(g Group) {
	if m.groupStore == nil {
		return
	}
	if err := m.groupStore.SaveGroup(m.storeCtx, g); err != nil {
		m.log.Warn("group not persisted", "group", g.ID, "err", err)
	}
}

// persistMembersLocked writes one membership move to the store, best effort.
// An empty group id clears membership. mu must be held.
func (m *Manager) persistMembersLocked(groupID string, sessionIDs []string) {
	if m.groupStore == nil {
		return
	}
	if err := m.groupStore.AssignSessions(m.storeCtx, groupID, sessionIDs); err != nil {
		m.log.Warn("group membership not persisted", "group", groupID, "err", err)
	}
}

// dropGroupLocked deletes one group's row from the store, best effort. mu
// must be held.
func (m *Manager) dropGroupLocked(id string) {
	if m.groupStore == nil {
		return
	}
	if err := m.groupStore.DeleteGroup(m.storeCtx, id); err != nil {
		m.log.Warn("group not deleted", "group", id, "err", err)
	}
}

// leastUsedColorLocked picks the palette color carrying the fewest members,
// ties broken by lowest index. mu must be held.
func (m *Manager) leastUsedColorLocked() int {
	counts := make([]int, paletteSize+1)
	for _, run := range m.groups {
		if run.g.Color >= 1 && run.g.Color <= paletteSize {
			counts[run.g.Color] += len(run.members)
		}
	}
	best := 1
	for c := 2; c <= paletteSize; c++ {
		if counts[c] < counts[best] {
			best = c
		}
	}
	return best
}

// newGroupLocked creates one unnamed group with the least-used color over
// members, persisting both rows. A member already grouped leaves its group.
// mu must be held.
func (m *Manager) newGroupLocked(members []string) *groupRun {
	for _, id := range members {
		m.dropMemberLocked(id)
	}

	var seed [4]byte
	rand.Read(seed[:]) // crypto/rand never fails, nothing sensible to answer anyway
	now := time.Now().UnixMilli()
	run := m.addGroupLocked(Group{
		ID:        "grp_" + hex.EncodeToString(seed[:]),
		Color:     m.leastUsedColorLocked(),
		Members:   slices.Clone(members),
		CreatedAt: now,
		UpdatedAt: now,
	})
	m.persistGroupLocked(run.g)
	m.persistMembersLocked(run.g.ID, run.g.Members)
	return run
}

// dropMemberLocked removes one session from its group in the registry and
// persists that group's row, the caller persists the membership. mu must be
// held.
func (m *Manager) dropMemberLocked(sessionID string) {
	run := m.groups[m.groupOf[sessionID]]
	if run == nil {
		return
	}
	delete(run.members, sessionID)
	delete(m.groupOf, sessionID)
	run.g.Members = slices.DeleteFunc(run.g.Members, func(id string) bool { return id == sessionID })
	run.g.UpdatedAt = time.Now().UnixMilli()
	m.persistGroupLocked(run.g)
}

// joinGroupLocked moves the sessions into one registered group, each leaving
// its former group behind. Sessions already inside stay put. mu must be
// held.
func (m *Manager) joinGroupLocked(groupID string, sessionIDs []string) *groupRun {
	run := m.groups[groupID]
	// an owned copy: the filter may answer a view of sessionIDs, and the
	// moves below mutate source rows that can share its backing array
	added := slices.Clone(bulk.SliceFilter(
		func(id string) bool { _, ok := run.members[id]; return !ok }, sessionIDs))
	if len(added) == 0 {
		return run
	}
	for _, id := range added {
		m.dropMemberLocked(id)
		run.members[id] = struct{}{}
		m.groupOf[id] = groupID
	}
	slices.Sort(added) // the batch lands in id order, like the store reads it back
	run.g.Members = append(run.g.Members, added...)
	run.g.UpdatedAt = time.Now().UnixMilli()
	m.persistGroupLocked(run.g)
	m.persistMembersLocked(groupID, added)
	return run
}

// GroupWith groups the anchor session with every named other one. Neither
// grouped creates a group, one grouped has the ungrouped side join, and both
// grouped moves only the others into the anchor's group, its former group
// keeping the members left behind. An ungrouped anchor whose grouped others
// share exactly one group joins that group whole; a batch split across groups
// opens one new group over them all rather than guessing a side. A batch
// already inside one group answers without a write. At least one session in
// the batch must be live: ended rows could only form a group the prune
// dissolves at once.
func (m *Manager) GroupWith(_ context.Context, anchor string, others ...string) (Group, error) {
	anchor = strings.TrimSpace(anchor)
	if anchor == "" {
		return Group{}, ErrGroupInvalid
	}
	ids := make([]string, 0, len(others))
	seen := make(map[string]struct{}, len(others))
	for _, other := range others {
		other = strings.TrimSpace(other)
		if other == "" || other == anchor {
			return Group{}, fmt.Errorf("%w: a session cannot group with itself", ErrGroupInvalid)
		}
		if _, ok := seen[other]; ok {
			continue // duplicates name one session
		}
		seen[other] = struct{}{}
		ids = append(ids, other)
	}
	slices.Sort(ids) // id order, the same one the store reads back

	m.mu.Lock()
	defer m.mu.Unlock()

	// a session without a listing row cannot be grouped
	listed, live := m.listingLocked()
	if !listed[anchor] || slices.ContainsFunc(ids, func(id string) bool { return !listed[id] }) {
		return Group{}, ErrUnknownSession
	}
	if !live[anchor] && !slices.ContainsFunc(ids, func(id string) bool { return live[id] }) {
		return Group{}, fmt.Errorf("%w: every session has ended", ErrGroupInvalid)
	}
	// dead groups reclaim before the cap counts them, and a dead anchor
	// group reads ungrouped, the way the listing already shows it
	m.pruneGroupsWithLocked(listed, live)

	// the distinct former groups of the batch's grouped others: one side is
	// joined whole, several sides split the answer
	sole := ""
	split := false
	for _, id := range ids {
		if gid := m.groupOf[id]; gid != "" && gid != sole {
			if sole != "" {
				split = true
				break
			}
			sole = gid
		}
	}

	var run *groupRun
	changed := false
	if anchorGroup := m.groupOf[anchor]; anchorGroup != "" {
		run = m.groups[anchorGroup]
		// every other already inside answers without a write, any one outside
		// moves the whole batch in at once
		if slices.ContainsFunc(ids, func(id string) bool { _, ok := run.members[id]; return !ok }) {
			run = m.joinGroupLocked(anchorGroup, ids)
			changed = true
		}
	} else if sole != "" && !split {
		// the grouped side wins when it is one group: an ungrouped anchor joins
		// it whole, like a pair drag does
		run = m.joinGroupLocked(sole, append([]string{anchor}, ids...))
		changed = true
	} else {
		// no grouped other, or several sides: one new group opens over them all
		if len(m.groups) >= maxGroups {
			return Group{}, ErrTooManyGroups
		}
		run = m.newGroupLocked(append([]string{anchor}, ids...))
		changed = true
	}
	// every mutation prunes: a move that empties the former group reclaims
	// it at once
	if changed {
		// a real manual group says auto may return, a same-group no-op does not
		m.resumeAutoGroupLocked(append([]string{anchor}, ids...)...)
	}
	m.pruneGroupsWithLocked(listed, live)
	return run.snapshot(), nil
}

// GroupSessions moves every named session into one new group, each leaving its
// former group behind while the members not named stay put. A batch that is
// exactly one whole group answers without a write. At least two distinct
// sessions must be listed and at least one live, the same rule a pair follows.
func (m *Manager) GroupSessions(_ context.Context, sessionIDs []string) (Group, error) {
	members := make([]string, 0, len(sessionIDs))
	seen := make(map[string]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		members = append(members, id)
	}
	if len(members) < 2 {
		return Group{}, fmt.Errorf("%w: at least two sessions are required", ErrGroupInvalid)
	}
	slices.Sort(members) // id order, the same one the store reads back

	m.mu.Lock()
	defer m.mu.Unlock()

	listed, live := m.listingLocked()
	for _, id := range members {
		if !listed[id] {
			return Group{}, ErrUnknownSession
		}
	}
	if !slices.ContainsFunc(members, func(id string) bool { return live[id] }) {
		return Group{}, fmt.Errorf("%w: every session has ended", ErrGroupInvalid)
	}
	m.pruneGroupsWithLocked(listed, live)

	// a batch that is exactly one whole group has nothing to group, so it
	// answers without a write; a subset splits into a new group and leaves the
	// members not named behind
	first := m.groupOf[members[0]]
	split := slices.ContainsFunc(members[1:], func(id string) bool { return m.groupOf[id] != first })
	if first != "" && !split && len(m.groups[first].members) == len(members) {
		return m.groups[first].snapshot(), nil
	}
	if len(m.groups) >= maxGroups {
		return Group{}, ErrTooManyGroups
	}
	run := m.newGroupLocked(members)
	// a real manual group says auto may return, a same-group no-op does not
	m.resumeAutoGroupLocked(members...)
	m.pruneGroupsWithLocked(listed, live) // emptied former groups reclaim
	return run.snapshot(), nil
}

// UpdateGroup applies one patch under a single lock hold: the color's range
// refuses first, so a refused patch leaves the name alone too. Overlong names
// clip instead of poisoning rows.
func (m *Manager) UpdateGroup(_ context.Context, id string, p GroupPatch) (Group, error) {
	if p.Name == nil && p.Color == nil {
		return Group{}, ErrGroupInvalid
	}
	if p.Color != nil && (*p.Color < 1 || *p.Color > paletteSize) {
		return Group{}, ErrGroupInvalid
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.groups[id]
	if !ok {
		return Group{}, ErrGroupNotFound
	}
	if p.Name != nil {
		run.g.Name = clipRunes(strings.TrimSpace(*p.Name), maxGroupNameRunes)
	}
	if p.Color != nil {
		run.g.Color = *p.Color
	}
	run.g.UpdatedAt = time.Now().UnixMilli()
	m.persistGroupLocked(run.g)
	return run.snapshot(), nil
}

// RemoveFromGroup clears one session's membership, a no-op when the session
// is ungrouped. Removing the last live member pauses auto-grouping for that
// workspace when pauseAutoGroup is set, the same way dissolving the group
// would, so the removal stays removed across the next launch. The grouping
// toast's undo clears it instead: reverting one grouping is not an opt-out.
func (m *Manager) RemoveFromGroup(
	_ context.Context, sessionID string, pauseAutoGroup bool,
) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	run := m.groups[m.groupOf[sessionID]]
	if run == nil {
		return "", nil
	}
	listed, live := m.listingLocked()
	// ended members keep a group's row without keeping it alive, so the
	// removal only counts the live ones it leaves behind
	lastLive := true
	for _, member := range run.g.Members {
		if member != sessionID && live[member] {
			lastLive = false
			break
		}
	}
	var paused string
	if lastLive && pauseAutoGroup {
		paused = m.pauseAutoGroupLocked(run, live)
	}
	m.dropMemberLocked(sessionID)
	m.persistMembersLocked("", []string{sessionID})
	m.pruneGroupsWithLocked(listed, live) // a remove that empties the group reclaims it
	return paused, nil
}

// DissolveGroup deletes one group and every membership row, pausing
// auto-grouping for the one workspace its live members shared when
// pauseAutoGroup is set, so a dissolved directory group stays dissolved across
// the next launch. The grouping toast's undo clears it instead.
func (m *Manager) DissolveGroup(
	_ context.Context, id string, pauseAutoGroup bool,
) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	run, ok := m.groups[id]
	if !ok {
		return "", ErrGroupNotFound
	}
	_, live := m.listingLocked()
	var paused string
	if pauseAutoGroup {
		paused = m.pauseAutoGroupLocked(run, live)
	}
	m.unregisterGroupLocked(id)
	m.dropGroupLocked(id)
	return paused, nil
}

// pauseAutoGroupLocked records the one workspace a dissolved group's live
// members share, empty when they span several or none is live. mu must be
// held.
func (m *Manager) pauseAutoGroupLocked(run *groupRun, live map[string]bool) string {
	workspaces := m.workspacesLocked()
	shared := ""
	for _, member := range run.g.Members {
		if !live[member] {
			continue
		}
		raw := strings.TrimSpace(workspaces[member])
		if raw == "" {
			return ""
		}
		ws := filepath.Clean(raw)
		if shared == "" {
			shared = ws
		} else if shared != ws {
			return ""
		}
	}
	if shared == "" {
		return ""
	}
	m.autoGroupPaused[shared] = struct{}{}
	m.persistAutoGroupPausedLocked(m.storeCtx)
	return shared
}

// resumeAutoGroupLocked clears the directory pause for the workspaces of the
// named sessions, so a manual group says auto-grouping may return there. mu
// must be held.
func (m *Manager) resumeAutoGroupLocked(sessionIDs ...string) {
	if len(m.autoGroupPaused) == 0 {
		return
	}
	workspaces := m.workspacesLocked()
	changed := false
	for _, id := range sessionIDs {
		raw := strings.TrimSpace(workspaces[id])
		if raw == "" {
			continue
		}
		ws := filepath.Clean(raw)
		if _, ok := m.autoGroupPaused[ws]; ok {
			delete(m.autoGroupPaused, ws)
			changed = true
		}
	}
	if changed {
		m.persistAutoGroupPausedLocked(m.storeCtx)
	}
}

// Group reads one record by id, false for an unknown group.
func (m *Manager) Group(id string) (Group, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.groups[id]
	if !ok {
		return Group{}, false
	}
	return run.snapshot(), true
}

// groupFold carries one session's group facts onto a listing or digest row.
type groupFold struct {
	groupID string
	name    string
	color   int
}

// groupFolds returns one fold per member of every group with a live member,
// keyed by session id. Before adoption settles every group folds, so startup
// never flashes a group away mid-discovery.
func (m *Manager) groupFolds() map[string]groupFold {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, live := m.listingLocked()
	settled := m.groupsAdopted.Load()

	var out map[string]groupFold
	for _, run := range m.groups {
		if settled && !slices.ContainsFunc(run.g.Members, func(id string) bool { return live[id] }) {
			continue
		}
		for _, id := range run.g.Members {
			if out == nil {
				out = make(map[string]groupFold, len(run.g.Members))
			}
			out[id] = groupFold{groupID: run.g.ID, name: run.g.Name, color: run.g.Color}
		}
	}
	return out
}

// foldGroupFacts applies one fold onto a row, additive beside the row's own
// kind and reason.
func foldGroupFacts(f *digestFacts, fold groupFold) {
	f.GroupID = fold.groupID
	f.GroupName = fold.name
	f.GroupColor = fold.color
}

// listingLocked returns the set of sessions with a listing row and the subset
// whose row reads live, from the same sources Sessions() serves. mu must be
// held.
func (m *Manager) listingLocked() (listed, live map[string]bool) {
	listed, live = make(map[string]bool), make(map[string]bool)
	for _, a := range m.actors {
		id := a.key.sessionID
		listed[id] = true
		if st := a.status.Load(); st != nil &&
			(st.State == ChildOnline || st.State == ChildReconnecting) {
			live[id] = true
		}
	}
	// records speak only for sessions no actor serves, the listing gives an
	// actor's row precedence; a running record lists as reconnecting
	note := func(rec ChildRecord) {
		id := rec.SessionID
		if id != "" && !listed[id] {
			listed[id] = true
			live[id] = rec.ExitedAt.IsZero()
		}
	}
	for _, cp := range m.children {
		note(cp.rec)
	}
	for _, rec := range m.externals {
		note(rec)
	}
	return listed, live
}

// pruneGroupsLocked deletes every group with no live member. A member with
// no listing row counts as unknown until adoption settles, then dead. mu must
// be held.
func (m *Manager) pruneGroupsLocked() {
	listed, live := m.listingLocked()
	m.pruneGroupsWithLocked(listed, live)
}

// pruneGroupsWithLocked is pruneGroupsLocked over a listing snapshot the
// caller read under the same lock hold. A member awaiting recovery keeps its
// group alive, so a session resumed later finds its color where it left it. mu
// must be held.
func (m *Manager) pruneGroupsWithLocked(listed, live map[string]bool) {
	if len(m.groups) == 0 {
		return
	}
	settled := m.groupsAdopted.Load()
	for id, run := range m.groups {
		alive := slices.ContainsFunc(run.g.Members, func(member string) bool {
			return live[member] || (!settled && !listed[member]) || m.lostLocked(member)
		})
		if !alive {
			m.unregisterGroupLocked(id)
			m.dropGroupLocked(id)
		}
	}
}

// rebindGroupMemberLocked moves one session's group membership onto another
// id, the registry side of a recreated session's rebind. A membership the new
// id already carries gives way. mu must be held.
func (m *Manager) rebindGroupMemberLocked(oldID, newID string) {
	if _, grouped := m.groupOf[newID]; grouped {
		m.dropMemberLocked(newID)
	}
	gid := m.groupOf[oldID]
	if gid == "" {
		return
	}
	run := m.groups[gid]
	delete(m.groupOf, oldID)
	if run == nil {
		return
	}
	delete(run.members, oldID)
	run.g.Members = slices.DeleteFunc(run.g.Members, func(id string) bool { return id == oldID })
	run.members[newID] = struct{}{}
	m.groupOf[newID] = gid
	run.g.Members = append(run.g.Members, newID)
	slices.Sort(run.g.Members)
	run.g.UpdatedAt = time.Now().UnixMilli()
	m.persistGroupLocked(run.g)
}

// inheritChainGroup moves the child and its chain descendants into the
// parent's group, or opens a group over both when the parent is ungrouped.
// A store failure only logs, the chain never fails on it. Runs at chain
// creation only: a restart never re-applies it, so a group the user
// dissolved stays dissolved.
func (m *Manager) inheritChainGroup(parent, child string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	target := m.groupOf[parent]
	// the child first, then every session reachable from it through the chain
	// registry
	following := append([]string{child}, m.chainDescendantsLocked(child)...)
	switch target {
	case "":
		if len(m.groups) >= maxGroups {
			m.log.Warn("chain group not created", "parent", parent, "child", child,
				"reason", ErrTooManyGroups.Error())
			return
		}
		members := slices.Sorted(maps.Keys(bulk.SliceToSet(append([]string{parent}, following...))))
		g := m.newGroupLocked(members)
		m.log.Info("chain opened a session group", "group", g.g.ID, "parent", parent, "child", child)
	default:
		m.joinGroupLocked(target, following) // ones already inside stay put
	}
	m.resumeAutoGroupLocked(parent, child) // a chain is a manual grouping too
	m.pruneGroupsLocked()                  // a move that empties the child's former group reclaims it
}

// chainDescendantsLocked returns every session reachable from start through
// chain links naming it as the parent, transitively. mu must be held.
func (m *Manager) chainDescendantsLocked(start string) []string {
	var out []string
	seen := map[string]struct{}{start: {}}
	frontier := []string{start}
	for len(frontier) > 0 {
		cur := frontier[0]
		frontier = frontier[1:]
		for _, run := range m.chains {
			if run.ch.ParentID != cur {
				continue
			}
			child := run.ch.ChildID
			if _, ok := seen[child]; ok {
				continue
			}
			seen[child] = struct{}{}
			out = append(out, child)
			frontier = append(frontier, child)
		}
	}
	return out
}

// workspacesLocked maps every listed session onto its workspace, actors first
// then child and external records, from the same sources Sessions() serves.
// mu must be held.
func (m *Manager) workspacesLocked() map[string]string {
	out := make(map[string]string, len(m.actors)+len(m.children))
	for _, a := range m.actors {
		if st := a.status.Load(); st != nil {
			if ws := strings.TrimSpace(st.Workspace); ws != "" {
				out[a.key.sessionID] = ws
			}
		}
	}
	note := func(rec ChildRecord) {
		if rec.SessionID == "" || rec.Workspace == "" {
			return
		}
		if _, ok := out[rec.SessionID]; !ok { // a live row carries the fresher facts
			out[rec.SessionID] = rec.Workspace
		}
	}
	for _, cp := range m.children {
		note(cp.rec)
	}
	for _, rec := range m.externals {
		note(rec)
	}
	return out
}

// oneshotsLocked maps every listed session onto its one-shot flag, actors
// first then child and external records, from the same sources listingLocked
// serves. mu must be held.
func (m *Manager) oneshotsLocked() map[string]bool {
	out := make(map[string]bool, len(m.actors)+len(m.children))
	for _, a := range m.actors {
		if st := a.status.Load(); st != nil {
			out[a.key.sessionID] = st.Oneshot
		}
	}
	note := func(rec ChildRecord) {
		if rec.SessionID == "" {
			return
		}
		if _, ok := out[rec.SessionID]; !ok { // a live row carries the fresher facts
			out[rec.SessionID] = rec.Oneshot
		}
	}
	for _, cp := range m.children {
		note(cp.rec)
	}
	for _, rec := range m.externals {
		note(rec)
	}
	return out
}

// inheritWorkspaceGroup folds a freshly launched session beside the live
// sessions of its workspace. A directory with exactly one group takes the
// launch in, ungrouped mates open a group over all of them, and a directory
// holding several groups leaves the launch ungrouped rather than guessing.
// A mixed group, one whose members attest another directory even an ended
// one, never absorbs a launch. One-shot
// runs stay outside directory grouping entirely: a transient cli prompt
// neither joins, anchors nor counts toward one. A skipped launch answers why,
// so the client can explain a switch that stood down.
// Runs at launch only, so a restart never re-applies it.
func (m *Manager) inheritWorkspaceGroup(sessionID, workspace string) *LaunchGroup {
	if m.IsRemote(sessionID) {
		return nil
	}
	workspace = strings.TrimSpace(workspace)
	if sessionID == "" || workspace == "" {
		return nil
	}
	workspace = filepath.Clean(workspace)

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.autoGroup {
		return nil // the focused-rail switch stands down new directory groups
	}
	// a registered membership still stands: most plausibly the resume of a
	// grouped session, never yanked into its directory's group instead, and
	// never reported as a skip the rules did not reach
	if _, ok := m.groups[m.groupOf[sessionID]]; ok {
		return nil
	}
	if _, paused := m.autoGroupPaused[workspace]; paused {
		return &LaunchGroup{Action: launchGroupSkipped, Reason: "paused"}
	}
	listed, live := m.listingLocked()
	if !listed[sessionID] || !live[sessionID] {
		return nil // a run that already died cannot keep a group alive either
	}
	// one-shot runs are transient cli prompts: they never group themselves,
	// so an adopted one neither churns the directory's group nor announces it
	oneshot := m.oneshotsLocked()
	if oneshot[sessionID] {
		return nil
	}
	workspaces := m.workspacesLocked()

	candidates := make(map[string]struct{})
	var mates []string
	for id, ws := range workspaces {
		if id == sessionID || !live[id] || oneshot[id] || filepath.Clean(ws) != workspace {
			continue // only live same-workspace sessions group a launch
		}
		groupID := m.groupOf[id]
		if groupID == "" {
			mates = append(mates, id)
			continue
		}
		candidates[groupID] = struct{}{}
	}

	var target *groupRun
	for groupID := range candidates {
		run := m.groups[groupID]
		if run == nil || !m.groupMatchesWorkspaceLocked(run, workspace, workspaces, live, oneshot) {
			continue // a cross-directory group is not the directory's group
		}
		if target != nil {
			// several directory groups: do not guess which one the user meant
			m.log.Info("launch left ungrouped, its directory holds several groups",
				"session", sessionID, "workspace", workspace)
			return &LaunchGroup{Action: launchGroupSkipped, Reason: "multiple_groups"}
		}
		target = run
	}

	switch {
	case target != nil:
		run := m.joinGroupLocked(target.g.ID, []string{sessionID})
		count := m.liveWorkspaceMembersLocked(run, workspace, workspaces, live, oneshot)
		m.log.Info("launch joined its workspace group", "group", run.g.ID,
			"session", sessionID, "workspace", workspace)
		m.pruneGroupsWithLocked(listed, live)
		return &LaunchGroup{ID: run.g.ID, Name: run.g.Name, Action: launchGroupJoined, Members: count}
	case len(mates) > 0:
		if len(m.groups) >= maxGroups {
			m.log.Warn("workspace group not created", "session", sessionID,
				"reason", ErrTooManyGroups.Error())
			return &LaunchGroup{Action: launchGroupSkipped, Reason: "too_many_groups"}
		}
		members := slices.Sorted(maps.Keys(bulk.SliceToSet(append([]string{sessionID}, mates...))))
		run := m.newGroupLocked(members)
		count := m.liveWorkspaceMembersLocked(run, workspace, workspaces, live, oneshot)
		m.log.Info("launch opened a workspace group", "group", run.g.ID,
			"session", sessionID, "workspace", workspace)
		m.pruneGroupsWithLocked(listed, live)
		return &LaunchGroup{ID: run.g.ID, Name: run.g.Name, Action: launchGroupCreated, Members: count}
	case len(candidates) > 0:
		// the directory's only group spans other directories and no ungrouped
		// mate is left to open a directory group with
		return &LaunchGroup{Action: launchGroupSkipped, Reason: "cross_directory"}
	default:
		return nil
	}
}

// liveWorkspaceMembersLocked counts a group's live members running in the
// given workspace, the count an announcement reports. One-shot members never
// count: they leave before the group settles. mu must be held.
func (m *Manager) liveWorkspaceMembersLocked(
	run *groupRun, workspace string, workspaces map[string]string, live, oneshot map[string]bool,
) int {
	count := 0
	for _, member := range run.g.Members {
		if !live[member] || oneshot[member] {
			continue
		}
		if filepath.Clean(strings.TrimSpace(workspaces[member])) == workspace {
			count++
		}
	}
	return count
}

// groupMatchesWorkspaceLocked reports whether one group is purely the given
// workspace's own and may take a launch in it: every member with a known
// workspace runs there, anchored by at least one live non-one-shot member.
// A mixed group, any member attesting another directory even an ended one,
// never absorbs a launch. One-shot members neither anchor nor taint. mu must be held.
func (m *Manager) groupMatchesWorkspaceLocked(
	run *groupRun, workspace string, workspaces map[string]string, live, oneshot map[string]bool,
) bool {
	matched := false
	for _, member := range run.g.Members {
		if oneshot[member] {
			continue // a transient cli prompt neither anchors nor taints
		}
		ws := filepath.Clean(strings.TrimSpace(workspaces[member]))
		if ws == "" {
			if live[member] {
				return false // a running member of unknown directory cannot prove purity
			}
			continue // an ended member without a row attests nothing
		}
		if ws != workspace {
			return false
		}
		if live[member] {
			matched = true
		}
	}
	return matched
}
