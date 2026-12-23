package fleet

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

func TestRemoteBackfillBounds(t *testing.T) {
	t.Parallel()

	entries := make([]session.Entry, 500)
	for i := range entries {
		entries[i] = session.Entry{ID: fmt.Sprintf("e%03d", i), Type: session.TypeNotice,
			TS: int64(i + 1), Data: json.RawMessage(`{"text":"entry"}`)}
	}
	entries[0].ParentID = ""
	for i := 1; i < len(entries); i++ {
		entries[i].ParentID = entries[i-1].ID
	}
	backfill, err := BoundRemoteBackfill(RemoteBackfill{
		State:   ctl.State{Session: ctl.Session{ID: "native"}, Head: entries[len(entries)-1].ID},
		Entries: entries, Watermark: 50,
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(backfill.Entries), initMaxEntries)
	assert.Equal(t, entries[len(entries)-1].ID, backfill.Entries[len(backfill.Entries)-1].ID)
	assert.NotEmpty(t, backfill.Cursor)

	page := PageRemoteTranscript(entries, "", backfill.Cursor, 100)
	assert.Len(t, page.Entries, 100)
	assert.Equal(t, "e099", page.Entries[len(page.Entries)-1].ID)
	assert.Empty(t, page.Cursor) // the walk reached the transcript root
}

func TestRemoteTranscriptPaging(t *testing.T) {
	t.Parallel()
	entries := []session.Entry{
		{ID: "e1", Type: session.TypeNotice},
		{ID: "e2", ParentID: "e1", Type: session.TypeNotice},
		{ID: "e3", ParentID: "e2", Type: session.TypeNotice},
		{ID: "e4", ParentID: "e3", Type: session.TypeNotice},
	}
	first := PageRemoteTranscript(entries, "e4", "", 2)
	require.Len(t, first.Entries, 2)
	assert.Equal(t, "e3", first.Entries[0].ID)
	assert.Equal(t, "e3", first.Cursor)
	second := PageRemoteTranscript(entries, "e4", first.Cursor, 2)
	require.Len(t, second.Entries, 2)
	assert.Equal(t, "e1", second.Entries[0].ID)
	assert.Empty(t, second.Cursor)
	assert.Empty(t, PageRemoteTranscript(entries, "e4", "missing", 2).Entries)
}

func TestRemoteApplyEventWatermark(t *testing.T) {
	t.Parallel()
	m := New(Options{Log: testLogger(), Discover: func() ([]ctl.Instance, error) { return nil, nil }})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	a := newSessionActor(m, ctl.Instance{SessionID: "remote"})
	a.remote = true
	a.view = buildView(ctl.State{}, nil, 10)
	sub := &subscription{sessionID: "remote", q: make(chan []byte, 4), closed: make(chan struct{}), deliver: func([]byte) {}, onDrop: func() {}}
	a.hub.attach(sub)

	a.applyEvent(ctl.NewEvent(ctl.EventNotice, 10, ctl.NoticeData{Text: "stale"}))
	assert.Equal(t, uint64(10), a.view.seq)
	assert.Empty(t, a.hub.snapshot()[0].q)
	a.applyEvent(ctl.NewEvent(ctl.EventNotice, 11, ctl.NoticeData{Text: "fresh"}))
	assert.Equal(t, uint64(11), a.view.seq)
	assert.Len(t, a.hub.snapshot()[0].q, 1)
}

func TestModelProviderWithoutView(t *testing.T) {
	t.Parallel()
	a := &sessionActor{}
	assert.Empty(t, a.modelProvider())
	a.remote = true
	a.hostID = "host-a"
	assert.Equal(t, "host-a\x00", a.modelProvider())
}

func TestRemoteProviderScope(t *testing.T) {
	t.Parallel()
	assert.True(t, providerTouches("host-a\x00anthropic", "host-a\x00anthropic"))
	assert.False(t, providerTouches("host-a\x00anthropic", "host-b\x00anthropic"))
	assert.False(t, providerTouches("host-a\x00anthropic", "anthropic"))
	assert.True(t, providerTouches("host-a\x00", "host-a\x00openai"))
	assert.True(t, providerTouches("host-a\x00openai", "host-a\x00"))
	assert.True(t, providerTouches("anthropic", "anthropic"))
	assert.False(t, providerTouches("anthropic", "openai"))
	assert.True(t, providerTouches("", "openai"))
}

func TestRemoteDrainDefersAttach(t *testing.T) {
	t.Parallel()
	m := New(Options{Log: testLogger(), Discover: func() ([]ctl.Instance, error) { return nil, nil }})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	a := newSessionActor(m, ctl.Instance{SessionID: "remote"})
	a.remote = true
	attach := msgRemoteAttach{reply: make(chan error, 1)}
	a.mailbox <- attach
	a.drainRemoteUpstream()
	queued := <-a.mailbox
	assert.Equal(t, attach, queued)
}
