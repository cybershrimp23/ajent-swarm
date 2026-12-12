package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// SettingKeyTitleModel stores the model the one-shot session titler runs
// with. Empty (or unknown to the registry at naming time) means each session's
// own model labels it, the pre-config default.
const SettingKeyTitleModel = "title_model"

// SettingKeyAutoGroup stores whether launches group by workspace, written as
// "0" or "1". A missing key reads as on, the default.
const SettingKeyAutoGroup = "auto_group"

// SettingKeyAutoGroupPaused stores the directories whose auto group the user
// dissolved, as a JSON array of cleaned paths. A missing key reads as none.
const SettingKeyAutoGroupPaused = "auto_group_paused"

// ErrNoSettingStore reports a settings write against a manager started
// without a store, which cannot remember anything across restarts.
var ErrNoSettingStore = errors.New("no swarm settings store configured")

// SettingsStore persists swarm-level key/value settings in swarm's own
// database, so a configured titling model survives restarts. A missing key
// reads back as the empty string.
type SettingsStore interface {
	Setting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
}

// loadSettings seeds the settings cache from the manager's store. Each key
// loads on its own, so one failed read leaves the others at their stored
// values. Failures log once and leave that key at its default.
func (m *Manager) loadSettings(ctx context.Context) {
	// under the write-through lock: a setter racing Start must not strand an
	// older value in the cache after this seed lands
	m.settingsWriteMu.Lock()
	defer m.settingsWriteMu.Unlock()

	wctx, cancel := context.WithTimeout(ctx, storeWriteWait)
	defer cancel()

	if model, err := m.settingStore.Setting(wctx, SettingKeyTitleModel); err != nil {
		m.log.Warn("reading swarm settings failed", "key", SettingKeyTitleModel, "err", err)
	} else {
		m.mu.Lock()
		m.titleModel = strings.TrimSpace(model)
		m.mu.Unlock()
	}
	if auto, err := m.settingStore.Setting(wctx, SettingKeyAutoGroup); err != nil {
		m.log.Warn("reading swarm settings failed", "key", SettingKeyAutoGroup, "err", err)
	} else {
		m.mu.Lock()
		m.autoGroup = auto != "0" // a missing row reads as on, the default
		m.mu.Unlock()
	}
	raw, err := m.settingStore.Setting(wctx, SettingKeyAutoGroupPaused)
	if err != nil {
		m.log.Warn("reading swarm settings failed", "key", SettingKeyAutoGroupPaused, "err", err)
		return
	}
	var paused []string
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &paused); err != nil {
			m.log.Warn("reading paused directories failed", "err", err)
			return
		}
	}
	m.mu.Lock()
	m.autoGroupPaused = make(map[string]struct{}, len(paused))
	for _, ws := range paused {
		if ws = filepath.Clean(strings.TrimSpace(ws)); ws != "" {
			m.autoGroupPaused[ws] = struct{}{}
		}
	}
	m.mu.Unlock()
}

// TitleModel returns the configured session titling model, empty when unset.
func (m *Manager) TitleModel() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.titleModel
}

// SetTitleModel writes through the titling model to the store and cache. An
// empty model clears the setting, so sessions name with their own model.
func (m *Manager) SetTitleModel(ctx context.Context, model string) error {
	if m.settingStore == nil {
		return ErrNoSettingStore
	}

	model = strings.TrimSpace(model)
	// the write-through is serialized end to end: two setters may queue here,
	// but neither can update the cache before its own store row landed
	m.settingsWriteMu.Lock()
	defer m.settingsWriteMu.Unlock()

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteWait)
	defer cancel()
	if err := m.settingStore.SetSetting(wctx, SettingKeyTitleModel, model); err != nil {
		return err
	}
	m.mu.Lock()
	m.titleModel = model
	m.mu.Unlock()
	return nil
}

// AutoGroupLaunches reports whether launches group by workspace.
func (m *Manager) AutoGroupLaunches() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.autoGroup
}

// SetAutoGroupLaunches writes through the launch grouping switch to the store
// and cache. Off stands down future launches only, groups already formed stay.
// Turning it on clears every per-directory pause, so off then on is the reset.
func (m *Manager) SetAutoGroupLaunches(ctx context.Context, on bool) error {
	if m.settingStore == nil {
		return ErrNoSettingStore
	}

	value := "1"
	if !on {
		value = "0"
	}
	// serialized like SetTitleModel: the store row lands before the cache moves
	m.settingsWriteMu.Lock()
	defer m.settingsWriteMu.Unlock()

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteWait)
	defer cancel()
	if err := m.settingStore.SetSetting(wctx, SettingKeyAutoGroup, value); err != nil {
		return err
	}
	m.mu.Lock()
	m.autoGroup = on
	if on {
		clear(m.autoGroupPaused)
		m.persistAutoGroupPausedLocked(context.WithoutCancel(ctx))
	}
	m.mu.Unlock()
	return nil
}

// ResumeAutoGroup clears the per-directory pause for one workspace, so a
// directory a dissolve paused groups again. With a session id it also groups
// that session now, the way its launch would have, and reports the outcome so
// the client can announce it with an undo.
func (m *Manager) ResumeAutoGroup(sessionID, workspace string) *LaunchGroup {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return nil
	}
	workspace = filepath.Clean(workspace)

	m.mu.Lock()
	if _, paused := m.autoGroupPaused[workspace]; paused {
		delete(m.autoGroupPaused, workspace)
		m.persistAutoGroupPausedLocked(m.storeCtx)
	}
	m.mu.Unlock()

	if sessionID == "" {
		return nil
	}
	return m.inheritWorkspaceGroup(sessionID, workspace)
}

// persistAutoGroupPausedLocked writes the paused directory set as a JSON
// array of cleaned paths, best effort. The write runs under mu, so it stays
// bounded like every settings write: a wedged store stalls callers for one
// storeWriteWait, never indefinitely. ctx is normally m.storeCtx, since the
// in-memory change already applied and must persist regardless of its caller.
// mu must be held.
func (m *Manager) persistAutoGroupPausedLocked(ctx context.Context) {
	if m.settingStore == nil {
		return
	}
	paths := slices.Sorted(maps.Keys(m.autoGroupPaused))
	if paths == nil {
		paths = []string{} // an empty set persists as [], never null
	}
	raw, err := json.Marshal(paths)
	if err != nil {
		m.log.Warn("encoding paused directories failed", "err", err)
		return
	}
	wctx, cancel := context.WithTimeout(ctx, storeWriteWait)
	defer cancel()
	if err := m.settingStore.SetSetting(wctx, SettingKeyAutoGroupPaused, string(raw)); err != nil {
		m.log.Warn("writing paused directories failed", "err", err)
	}
}
