package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionTitle(t *testing.T) {
	t.Parallel()

	t.Run("present_and_missing", func(t *testing.T) {
		st := newTestStore(t)
		ctx := t.Context()

		title, ok, err := st.SessionTitle(ctx, "01A")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, title)

		require.NoError(t, st.SetSessionTitle(ctx, "01A", "fix login flow"))
		title, ok, err = st.SessionTitle(ctx, "01A")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "fix login flow", title)
	})

	t.Run("clear_stays_present", func(t *testing.T) {
		st := newTestStore(t)
		ctx := t.Context()
		require.NoError(t, st.SetSessionTitle(ctx, "01A", "human rename"))
		require.NoError(t, st.SetSessionTitle(ctx, "01A", ""))

		// the empty row is the marker the auto-namer reads as a deliberate clear
		title, ok, err := st.SessionTitle(ctx, "01A")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Empty(t, title)
	})
}

func TestSessionTitles(t *testing.T) {
	t.Parallel()

	t.Run("set_and_get", func(t *testing.T) {
		st := newTestStore(t)

		require.NoError(t, st.SetSessionTitle(t.Context(), "01A", "fix login flow"))

		titles, err := st.SessionTitles(t.Context())
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"01A": "fix login flow"}, titles)
	})

	t.Run("upsert_and_clear", func(t *testing.T) {
		st := newTestStore(t)
		ctx := t.Context()

		require.NoError(t, st.SetSessionTitle(ctx, "01A", "first"))
		require.NoError(t, st.SetSessionTitle(ctx, "01A", "second"))
		titles, err := st.SessionTitles(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"01A": "second"}, titles)

		// whitespace-only records a deliberate clear instead of a blank label
		require.NoError(t, st.SetSessionTitle(ctx, "01A", "   "))
		titles, err = st.SessionTitles(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"01A": ""}, titles)
	})

	t.Run("clips_long_input", func(t *testing.T) {
		st := newTestStore(t)

		long := strings.Repeat("x", maxTitleRunes+50)
		require.NoError(t, st.SetSessionTitle(t.Context(), "01A", long))

		titles, err := st.SessionTitles(t.Context())
		require.NoError(t, err)
		assert.Len(t, titles["01A"], maxTitleRunes)
	})

	t.Run("requires_id", func(t *testing.T) {
		st := newTestStore(t)

		err := st.SetSessionTitle(t.Context(), "  ", "title")
		require.Error(t, err)

		titles, err := st.SessionTitles(t.Context())
		require.NoError(t, err)
		assert.Empty(t, titles)
	})
}
