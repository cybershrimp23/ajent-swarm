package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jentfoo/ajent/pkg/client"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/paths"
	"github.com/jentfoo/ajent/pkg/session"
)

// discoverAt scans one home's control registry the way client.DiscoverLive
// does, pointed at an explicit home so tests never pin AJENT_HOME and can
// run in parallel. Keep in step with client.Discover: parseable records list,
// dead writers drop.
func discoverAt(home string) func() ([]ctl.Instance, error) {
	return func() ([]ctl.Instance, error) {
		live, err := discoverDir(home)
		if err != nil {
			return nil, err
		}
		return slices.DeleteFunc(live, client.InstanceDead), nil
	}
}

// discoverDir reads every registry record under home, sorted by session id.
func discoverDir(home string) ([]ctl.Instance, error) {
	dir := filepath.Join(home, paths.ControlDirName)
	sessions, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []ctl.Instance
	for _, d := range sessions {
		if !d.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(dir, d.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || filepath.Ext(f.Name()) != ".json" {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, d.Name(), f.Name()))
			if err != nil {
				continue
			}
			var in ctl.Instance
			if json.Unmarshal(b, &in) != nil || in.SessionID == "" || in.Socket == "" {
				continue
			}
			out = append(out, in)
		}
	}
	slices.SortFunc(out, func(a, b ctl.Instance) int { return strings.Compare(a.SessionID, b.SessionID) })
	return out, nil
}

// savedAt reads saved sessions from one home's session store, the injected
// twin of client.SavedSessions so tests never pin AJENT_HOME.
func savedAt(home string) func() ([]session.Listed, error) {
	return func() ([]session.Listed, error) {
		return session.StoreAt(filepath.Join(home, "sessions")).ListAll()
	}
}
