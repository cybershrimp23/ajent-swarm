package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// storeWriteWait bounds one write-through to swarm's SQLite store, WAL
// answers fast, so anything slower means the store is wedged.
const storeWriteWait = 5 * time.Second

// ErrNoTitleStore reports a rename against a manager started without a store,
// which cannot remember titles across restarts.
var ErrNoTitleStore = errors.New("no session title store configured")

// TitleStore persists swarm-side display titles keyed by session id, so a
// rename from any surface survives restarts and never touches ajent's own
// session names or resume targets.
type TitleStore interface {
	SetSessionTitle(ctx context.Context, sessionID, title string) error
	SessionTitles(ctx context.Context) (map[string]string, error)
}

// maxTitleRunes bounds one display title at the fleet boundary, the store
// clips too, but a bounded write keeps the cache and the store in step.
const maxTitleRunes = 120

// loadTitles reads every stored title into the manager's cache on start.
// Failures log once and leave the cache empty: labels fall back to names and
// paths until a rename writes through.
func (m *Manager) loadTitles(ctx context.Context) {
	// write lock held: a concurrent rename's cache entry must survive this seed
	m.titlesWriteMu.Lock()
	defer m.titlesWriteMu.Unlock()

	wctx, cancel := context.WithTimeout(ctx, storeWriteWait)
	defer cancel()
	titles, err := m.titleStore.SessionTitles(wctx)
	if err != nil {
		m.log.Warn("reading session titles failed", "err", err)
		return
	}
	m.mu.Lock()
	m.titles = titles
	m.mu.Unlock()
}

// titleFor looks one cached display title up, empty when none is stored.
func (m *Manager) titleFor(sessionID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.titles[sessionID]
}

// SetTitle writes through one display title to the store and cache. An empty
// title clears it, falling back to names and paths everywhere.
func (m *Manager) SetTitle(ctx context.Context, sessionID, title string) error {
	if strings.TrimSpace(sessionID) == "" {
		return ErrUnknownSession
	}
	if m.titleStore == nil {
		return ErrNoTitleStore
	}

	// serialized with setTitleIfUnset so its unset check reads one store state
	m.titlesWriteMu.Lock()
	defer m.titlesWriteMu.Unlock()

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteWait)
	defer cancel()
	return m.writeStoredTitle(wctx, sessionID, title)
}

// setTitleIfUnset stores one auto label only while the session still has no
// display title, so a rename landing during the namer's run wins. It reports
// whether the label was stored.
func (m *Manager) setTitleIfUnset(ctx context.Context, sessionID, title string) (bool, error) {
	if m.titleStore == nil {
		return false, ErrNoTitleStore
	}

	m.titlesWriteMu.Lock()
	defer m.titlesWriteMu.Unlock()

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteWait)
	defer cancel()

	// stored titles stay authoritative: a failed start seed leaves the cache
	// cold over surviving rows
	stored, err := m.titleStore.SessionTitles(wctx)
	if err != nil {
		return false, fmt.Errorf("read session titles: %w", err)
	}
	if _, ok := stored[sessionID]; ok { // a rename landed during the namer's run
		return false, nil
	}
	if err := m.writeStoredTitle(wctx, sessionID, title); err != nil {
		return false, err
	}
	return true, nil
}

// writeStoredTitle writes one display title through to the store and cache.
// An empty title clears it. titlesWriteMu must be held: the check that chose
// this write read the same serialized state.
func (m *Manager) writeStoredTitle(wctx context.Context, sessionID, title string) error {
	title = clipRunes(title, maxTitleRunes)
	if err := m.titleStore.SetSessionTitle(wctx, sessionID, title); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if title == "" {
		delete(m.titles, sessionID)
	} else {
		m.titles[sessionID] = title
	}
	return nil
}
