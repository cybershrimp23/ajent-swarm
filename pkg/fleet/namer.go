package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/jentfoo/ajent/pkg/session"
)

// Session auto-titling: the first typed prompt triggers one tiny ajent run
// whose label lands in swarm's own title store, keyed by session id, so ajent
// session names and resume targets stay untouched. Every tracked session
// names this way, terminal-started ones included, but a rename always beats
// the labeler. Titling is best effort and never retried.
const (
	namerPromptMax = 2000 // runes of the start prompt shown to the namer

	titleSystem = "You name coding agent sessions. Answer with a short human-readable" +
		" title of at most five words and nothing else. No explanation, no quotes."

	// maxTitleLabelRunes keeps one title comfortably inside tight listing rows,
	// the store's own cap is wider and clips after us anyway.
	maxTitleLabelRunes = 48
)

// namerWait is one labeler attempt's budget: model latency dominates. A var
// so tests can shrink it.
var namerWait = 2 * time.Minute

// maybeNameSession schedules the one titling attempt for an unnamed session
// that just committed its first typed prompt. Terminal-started sessions name
// too: the label lives in swarm's own store, so ajent itself stays untouched.
func (m *Manager) maybeNameSession(a *sessionActor) {
	if a.view == nil {
		return
	}
	m.maybeNameSessionFrom(a, a.view.firstPrompt)
}

// maybeNameSessionFrom titles from an explicit start prompt, the path a queued
// first prompt takes before its run starts. One attempt per session: an
// existing stored title or clear wins, so a rename landing while the labeler
// runs is never overwritten. A one-shot is never titled.
func (m *Manager) maybeNameSessionFrom(a *sessionActor, prompt string) {
	if a.remote || m.bin == "" || m.noNaming || m.titleStore == nil || prompt == "" || a.oneshot.Load() {
		return
	}
	m.mu.Lock()
	_, tried := m.named[a.key.sessionID]
	_, touched := m.titles[a.key.sessionID] // a stored clear counts too
	m.named[a.key.sessionID] = struct{}{}
	sessionID := a.key.sessionID
	m.mu.Unlock()

	if tried || touched {
		return
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		if err := m.autoName(sessionID, prompt); err != nil {
			m.log.Debug("session titling skipped", "session", sessionID, "err", err)
		}
	}()
}

// autoName runs the labeler and stores its answer as the session's display
// title, unless one was set or cleared while it ran. The session's control
// connection is never touched: ajent names stay clean for resume. The run rides
// the manager context, so a stopping manager cancels it instead of waiting out
// its budget.
func (m *Manager) autoName(sessionID, startPrompt string) error {
	title, err := m.sessionTitleFor(m.ctx, startPrompt)
	if err != nil {
		return err
	}
	wrote, err := m.setTitleIfUnset(m.ctx, sessionID, clipRunes(title, maxTitleLabelRunes))
	if err != nil {
		return fmt.Errorf("title not stored: %w", err)
	}
	if !wrote {
		m.log.Debug("session title changed meanwhile; label dropped", "session", sessionID)
		return nil
	}
	m.log.Info("session titled from its first prompt", "session", sessionID, "title", title)
	return nil
}

// sessionTitleFor asks a one-shot ajent run for the label. A configured
// titling model rides along, when the run fails with it, the setting drops
// back to the default (each session's own model) for this naming and beyond.
// The scratch run never touches ajent's own sessions or workspace.
func (m *Manager) sessionTitleFor(ctx context.Context, startPrompt string) (string, error) {
	dir, err := os.MkdirTemp("", "swarm-name-")
	if err != nil {
		return "", fmt.Errorf("namer scratch dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	defer removeScratchTranscript(dir)

	prompt := fmt.Sprintf(
		"A coding agent session started with this request:\n\n%s\n\n"+
			"Reply with a short title for that session, at most five words.",
		clipRunes(startPrompt, namerPromptMax),
	)

	if model := m.TitleModel(); model != "" {
		title, err := runNamer(ctx, m.bin, dir, prompt, model)
		if err == nil {
			return title, nil
		}
		// the model is gone or unusable: switch to the default, then name with
		// it right away so this session still gets a label
		m.log.Info("titling model unavailable; using the session model", "model", model, "err", err)
		if clearErr := m.SetTitleModel(ctx, ""); clearErr != nil {
			m.log.Warn("titling model not cleared", "err", clearErr)
		}
	}
	return runNamer(ctx, m.bin, dir, prompt, "")
}

// removeScratchTranscript deletes the transcript ajent persisted for a namer
// scratch workspace, keeping one-shot titling runs out of saved sessions.
func removeScratchTranscript(dir string) {
	store, err := session.NewStore()
	if err != nil {
		return
	}
	saved, err := store.Dir(dir)
	if err != nil {
		return
	}
	_ = os.RemoveAll(saved)
}

// runNamer executes one one-shot ajent run and sanitizes its answer, model
// selects the labeler's model, empty meaning ajent's own default. Every
// attempt carries its own budget, so the fallback after a failed titling
// model never inherits a spent deadline.
func runNamer(ctx context.Context, bin, dir, prompt, model string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, namerWait)
	defer cancel()
	args := []string{"-p", prompt, "--system", titleSystem, "--no-tools"}
	if model != "" {
		args = append(args, "--model", model)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	// a five-word label needs no reasoning, only latency: the env layer
	// overrides any reasoning.level the operator's config or environment sets.
	// control.oneshot stays off so a labeler run never joins the registry.
	cmd.Env = append(os.Environ(), "AJENT_REASONING_LEVEL=off", "AJENT_CONTROL_ONESHOT=false")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("namer run: %w: %s", err, digestText(string(ee.Stderr)))
		}
		return "", fmt.Errorf("namer run: %w", err)
	}
	title := sanitizeSessionTitle(string(out))
	if title == "" {
		return "", errors.New("namer produced no usable title")
	}
	return title, nil
}

// sanitizeSessionTitle reduces freeform namer output to a display label: the
// first non-empty line after the last bare markup tag, with whitespace runs
// collapsed. Empty means no usable answer.
func sanitizeSessionTitle(s string) string {
	lines := strings.Split(s, "\n")
	// some models answer the titling prompt with an XML-ish tool-call block
	// despite --no-tools, and the real title sits after that markup
	start := 0
	for i, line := range lines {
		tag := strings.TrimSpace(line)
		if len(tag) > 1 && tag[0] == '<' && tag[len(tag)-1] == '>' &&
			!strings.ContainsFunc(tag[1:len(tag)-1], unicode.IsSpace) {
			start = i + 1
		}
	}
	for _, line := range lines[start:] {
		if fields := strings.Fields(line); len(fields) > 0 {
			return strings.Join(fields, " ")
		}
	}
	return ""
}

// clipRunes bounds s to at most n runes.
func clipRunes(s string, n int) string {
	t := strings.TrimSpace(s)
	runes := []rune(t)
	if len(runes) > n {
		return string(runes[:n])
	}
	return t
}
