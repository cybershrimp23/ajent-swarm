import { useEffect, useImperativeHandle, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { ClipboardEvent, KeyboardEvent, PointerEvent, ReactNode, Ref, RefObject } from 'react'

import { completions, sessions } from '../api/endpoints'
import type { FileSuggestion } from '../api/types'
import { MenuPopover } from './MenuPopover'
import { atTokenBefore } from './atCompletion'
import { matchCommands, slashQuery, type CommandDoc } from './commands'
import { killLineEnd, killLineStart, yank } from './editKeys'
import type { EditState, KillSnapshot } from './editKeys'
import { HistorySearchOverlay } from './HistorySearchOverlay'
import {
  currentMatch,
  matchOffset,
  openSearch,
  searchKey,
  withItems,
  type HistorySearch,
  type SearchKey,
} from './historySearch'
import { touchKeyboard } from './touchKeyboard'

// maxRows and minRows bound the autosize cap, capShare of the visible viewport
// in line boxes picking the count between them: a tall window keeps every row,
// a phone with its keyboard open leaves the transcript the rest.
const maxRows = 12
const minRows = 4
const capShare = 0.3

// fallbackRowPx degrades the cap when computed styles are unreadable: the
// coarse-pointer line box (16px font x 1.5), today's constant.
const fallbackRowPx = 24

// recallPage bounds one built-in recall read, matching the session composer's
// workspace mirror page.
const recallPage = 1500

// emptyItems holds one stable empty source so an unset recall never makes the
// search's derived state churn between renders.
const emptyItems: readonly string[] = []

// PromptSource names where a prompt line will execute, so completion and
// recall can resolve the directory before the session exists: a live session
// serves its own working directory, a workspace path serves a session that has
// not launched yet (chain follow-ups and jobs).
export type PromptSource =
  { kind: 'session'; sessionId: string } | { kind: 'workspace'; workspace: string }

// sessionSource wraps a live session id, undefined for an unset one so a field
// with no target stays a plain textarea.
export function sessionSource(sessionId: string): PromptSource | undefined {
  return sessionId === '' ? undefined : { kind: 'session', sessionId }
}

// workspaceSource wraps a workspace path, undefined for an unset one so a field
// with no target stays a plain textarea.
export function workspaceSource(workspace: string): PromptSource | undefined {
  const trimmed = workspace.trim()
  return trimmed === '' ? undefined : { kind: 'workspace', workspace: trimmed }
}

// PromptRecall wires a prompt field's history search: items are the recall
// source newest first, accept places a chosen match into the field and returns
// the landed text, refresh re-reads the source so a later search sees what
// other surfaces submitted since mount. Hold one items reference until the
// contents change: an open search refilters any new reference and restarts at
// its newest hit. Absent, the editor reads the source's workspace recall
// itself.
export interface PromptRecall {
  items: readonly string[]
  accept: (text: string, current: string) => string
  refresh: () => void
}

// PromptEditorHandle exposes the editor's keyboard surfaces to a host that
// renders its own affordance for them: openSearch is the toolbar entry on
// touch keyboards, where Ctrl+R has no chord.
export interface PromptEditorHandle {
  openSearch: () => void
}

// PromptEditorProps are the host's side of the shared prompt field: the draft
// and its change path, where the line will execute, the optional recall
// source, and the textarea's presentation. See PromptEditor for the behavior.
export interface PromptEditorProps {
  value: string
  onChange: (text: string) => void
  // source resolves @-completion and the default recall listing; absent leaves
  // both off, so a field with no target stays a plain textarea
  source?: PromptSource
  // recall overrides the source-derived recall, for hosts that merge a richer
  // listing (the session composer's transcript prompts)
  recall?: PromptRecall
  disabled?: boolean
  placeholder?: string
  // rows sizes a fixed field, autosize grows it with the draft instead
  rows?: number
  autosize?: boolean
  // leading renders before the textarea inside the field's flex row, e.g. the
  // composer's shell-mode marker
  leading?: ReactNode
  className?: string
  // popoverClassName lifts the portaled menus for their host layer, so a
  // dialog's popovers clear its backdrop
  popoverClassName?: string
  // textareaRef hands the host the field element for its own press handling
  textareaRef?: RefObject<HTMLTextAreaElement | null>
  // anchorRef widens the popovers' anchor past the textarea, e.g. to the
  // composer row that also holds its action buttons
  anchorRef?: RefObject<HTMLElement | null>
  // onEnter claims a plain Enter (no Shift, no open menu or search). Absent,
  // Enter keeps its native newline meaning.
  onEnter?: (draft: string) => void
  // onPaste sees pastes while no search is open, so the host can lift images
  // into its own attach path and leave plain text to the textarea
  onPaste?: (ev: ClipboardEvent<HTMLTextAreaElement>) => void
  // onSearchOpenChange reports every open and close of the history search
  onSearchOpenChange?: (open: boolean) => void
  'aria-label'?: string
  'aria-invalid'?: boolean
  'aria-describedby'?: string
}

// PromptEditor is the shared prompt textarea: @-path completion against the
// line's executing directory, the slash-command menu, the Ctrl+R reverse
// history search with its arrow browsing, Ctrl/Cmd+J newlines and the
// Ctrl+K/U/Y kill and yank chords, all under the same key rules whether the
// line lands in a live session now or in one that has not launched yet. The
// host owns the draft and the submit path: onEnter claims a plain Enter (its
// absence leaves Enter a newline), and every edit reaches onChange exactly
// once. autosize grows the field with the draft, capped against the visible
// viewport; rows sizes a fixed field instead.
export function PromptEditor({
  ref,
  value,
  onChange,
  source,
  recall,
  disabled = false,
  placeholder,
  rows = 3,
  autosize = false,
  leading,
  className,
  popoverClassName = 'composer-pop',
  textareaRef,
  anchorRef,
  onEnter,
  onPaste,
  onSearchOpenChange,
  'aria-label': ariaLabel,
  'aria-invalid': ariaInvalid,
  'aria-describedby': ariaDescribedBy,
}: PromptEditorProps & { ref?: Ref<PromptEditorHandle> }) {
  const innerRef = useRef<HTMLTextAreaElement>(null)
  const areaRef = textareaRef ?? innerRef
  const anchor = anchorRef ?? areaRef

  // Ctrl+R reverse search over the recall source. The machine state holds the
  // list it opened with, every render refilters against the current one, so a
  // fresh source landing under an open search joins the matches without an
  // effect (historySearch.withItems). null while closed.
  const [rawSearch, setRawSearch] = useState<HistorySearch | null>(null)

  // The source resolves to scalar keys so effects re-run only when the target
  // really changes, never because the caller rebuilt its source object.
  const sessionId = source?.kind === 'session' ? source.sessionId : undefined
  const workspace = source?.kind === 'workspace' ? source.workspace : undefined
  const sourceKey =
    sessionId !== undefined ? `s:${sessionId}` : workspace !== undefined ? `w:${workspace}` : ''
  const hasSource = sessionId !== undefined || workspace !== undefined

  // Built-in recall reads the source's workspace listing, so a dialog's prompt
  // field offers the same history the session composer does. The read waits
  // for the first search to open rather than costing every mount a lookup,
  // and a refresh re-reads it for the next search.
  const [sourceRecall, setSourceRecall] = useState<{ key: string; items: string[] } | null>(null)
  const [recallNonce, setRecallNonce] = useState(0)
  const hasRecallProp = recall !== undefined
  useEffect(() => {
    if (hasRecallProp || recallNonce === 0 || !hasSource) return
    const controller = new AbortController()
    fetchRecallLines(sessionId, workspace, controller.signal)
      .then((items) => setSourceRecall({ key: sourceKey, items }))
      .catch(() => {}) // aborted or failed: the search stays quiet
    return () => controller.abort()
  }, [hasRecallProp, recallNonce, hasSource, sessionId, workspace, sourceKey])
  const recallItems = hasRecallProp
    ? recall.items
    : sourceRecall !== null && sourceRecall.key === sourceKey
      ? sourceRecall.items
      : emptyItems
  const acceptRecall = hasRecallProp ? recall.accept : replaceAccept
  const hasRecall = hasRecallProp || hasSource

  const search = useMemo(
    () =>
      rawSearch === null || rawSearch.items === recallItems
        ? rawSearch
        : withItems(rawSearch, recallItems),
    [rawSearch, recallItems],
  )

  // valueRef mirrors the controlled prop so edits compare against what the
  // field holds now, not at render time. The layout effect commits with its
  // render, before a reply's task can interleave.
  const valueRef = useRef(value)
  // promptNav holds the armed arrow browse after a recall: the list snapshot,
  // the position inside it, the draft to restore at the end, and the text the
  // last recall step wrote. Every non-recall replacement disarms it via the
  // value check below (ajent's fragile-by-design browsing rule: an edge arrow
  // must never restore held state over fresh content).
  const promptNav = useRef<{
    items: readonly string[]
    index: number
    stash: string
    expected: string
  } | null>(null)
  // killYank holds the last kill's restore point and the value that kill
  // wrote: Ctrl+Y restores and consumes it, any other edit drops it,
  // editor.go's one-level undo rule.
  const killYank = useRef<KillSnapshot | null>(null)
  useLayoutEffect(() => {
    valueRef.current = value
    if (promptNav.current !== null && value !== promptNav.current.expected) promptNav.current = null
    if (killYank.current !== null && value !== killYank.current.expected) killYank.current = null
  })

  // While the search is open the textarea IS the query line, the way ajent's
  // TUI swaps the editor over: claimed keydowns feed the machine directly,
  // and everything a keyboard can deliver without a usable keydown (virtual
  // keys, IME composition, autocorrect) lands here as one value change.
  const shown = search !== null ? search.query : value

  // @-path completion: the caret's token drives a debounced files lookup.
  // Tab or an arrow-moved Enter accepts and drops the caret after the token,
  // a plain Enter sends as typed, and a Tab with no live menu re-completes
  // (ajent's Esc-dismissed menu comes back). The token is derived, so a
  // closed menu never holds stale state or intercepts keys.
  const [caret, setCaret] = useState(0)
  // suggestions tag their rows with the source and query they answered, so
  // rows fetched for an earlier token or directory never render while the
  // fresh lookup is debounced or in flight, and fresh rows appear the moment
  // they land.
  const [suggestions, setSuggestions] = useState<{
    key: string
    items: FileSuggestion[]
  } | null>(null)
  // pick scopes the highlight and navigation to one menu query: a new query
  // derives fresh defaults, so no effect ever resets stale selection state.
  // Keys carry the menu's identity, so the @-menu and the command menu share
  // the one machine without colliding.
  const [pick, setPick] = useState({ key: '', index: 0, moved: false })
  // dismissed names one hidden menu identity, good until its query changes
  const [dismissed, setDismissed] = useState<string | null>(null)
  // forcedQuery names the @ lookup Tab demanded now: a Tab with no live menu
  // re-completes at once (ajent's Esc-dismissed menu comes back), skipping the
  // typing debounce instead of waiting it out.
  const [forcedQuery, setForcedQuery] = useState<string | null>(null)
  const token = atTokenBefore(value, caret)
  const query = token?.query
  // itemKey is the @ menu's one identity: files replies are tagged with it and
  // dismissal stores it, so Escape or an opened search hides a reply still in
  // flight for that query, not only rows already rendered
  const itemKey = token !== null ? atMenuKey(sourceKey, token.query) : ''
  const items = suggestions !== null && suggestions.key === itemKey ? suggestions.items : []
  // slash-command completion rides the same key rules over a table held as
  // data (commands.ts): the menu opens the moment a line-initial `/` starts
  // the draft, narrows per keystroke, and never blocks a hand-typed line.
  const slash = slashQuery(value, caret)
  const commands = slash !== null ? matchCommands(slash) : []
  const slashKey = slash !== null ? `cmd:${slash}` : ''
  // the completion menus and the history search never show together: the
  // search claims the field's keys until it closes, so a late files reply
  // cannot reopen a menu underneath it
  const atOpen = search === null && token !== null && items.length > 0 && itemKey !== dismissed
  const commandOpen =
    search === null && slash !== null && commands.length > 0 && slashKey !== dismissed

  // pendingSelection carries an accepted completion's caret across the
  // controlled value commit, which drops the DOM selection to end of text.
  const pendingSelectionRef = useRef<{ text: string; caret: number } | null>(null)
  useLayoutEffect(() => {
    const pending = pendingSelectionRef.current
    if (!pending) return
    pendingSelectionRef.current = null
    const el = areaRef.current
    // A superseded commit (e.g. a send cleared the draft in the same tick)
    // no longer owns the caret.
    if (!el || el.value !== pending.text) return
    const pos = Math.min(pending.caret, el.value.length)
    el.setSelectionRange(pos, pos)
  }, [value, areaRef])

  // One lookup per token query, debounced while typing. Tab forces its token's
  // lookup through with no delay; later queries debounce again.
  useEffect(() => {
    if (query === undefined || !hasSource) return
    const controller = new AbortController()
    const timer = setTimeout(
      () => {
        fetchFiles(sessionId, workspace, query, controller.signal)
          .then((rows) => setSuggestions({ key: atMenuKey(sourceKey, query), items: rows }))
          .catch(() => {}) // a failed lookup just leaves the menu quiet
      },
      query === forcedQuery ? 0 : 120,
    )
    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [sessionId, workspace, sourceKey, query, forcedQuery, hasSource])

  // The cap rides the real line box and the visible viewport, both re-read on
  // resize. A phone's visual viewport shrinks under the keyboard and pans while
  // the caret scrolls, so its resize and scroll events re-measure too, and an
  // unreadable line box degrades to fallbackRowPx.
  const [rowPx, setRowPx] = useState(fallbackRowPx)
  const [viewportPx, setViewportPx] = useState(viewportHeight)
  useEffect(() => {
    if (!autosize) return
    const el = areaRef.current
    if (!el) return
    const measure = () => {
      const px = Number.parseFloat(window.getComputedStyle(el).lineHeight)
      if (Number.isFinite(px) && px > 0) setRowPx(px)
      setViewportPx(viewportHeight())
    }
    measure()
    const vv = window.visualViewport
    window.addEventListener('resize', measure)
    vv?.addEventListener('resize', measure)
    vv?.addEventListener('scroll', measure)
    return () => {
      window.removeEventListener('resize', measure)
      vv?.removeEventListener('resize', measure)
      vv?.removeEventListener('scroll', measure)
    }
  }, [autosize, areaRef])
  const rowCap = Math.min(maxRows, Math.max(minRows, Math.floor((viewportPx * capShare) / rowPx)))

  // Autosize with what the textarea displays, capped at rowCap line boxes. Past
  // the cap the height stays there and the field scrolls inside instead of the
  // transcript yielding, the capped class switching that overflow on. The class
  // rides the deps too, so a classic scrollbar appearing or leaving re-measures
  // under the width the text actually has.
  const [capped, setCapped] = useState(false)
  useEffect(() => {
    if (!autosize) return
    const el = areaRef.current
    if (!el) return
    el.style.height = 'auto'
    const capPx = rowCap * rowPx
    el.style.height = `${Math.min(el.scrollHeight, capPx)}px`
    setCapped(el.scrollHeight > capPx)
  }, [autosize, areaRef, shown, rowPx, rowCap, capped])

  // The host reads the open state for affordances that must stand down while
  // the search holds the field, like the composer's file drop target.
  const searchOpen = search !== null
  const onSearchOpenChangeRef = useRef(onSearchOpenChange)
  useEffect(() => {
    onSearchOpenChangeRef.current = onSearchOpenChange
  })
  useEffect(() => {
    onSearchOpenChangeRef.current?.(searchOpen)
  }, [searchOpen])

  // One completion menu can be open at most: a line-initial `/` leaves no
  // whitespace an @ token needs before it, and an @ at line start leaves no
  // leading `/`. The key rules below run off these three values, so the two
  // menus can never drift apart.
  const menuKey = atOpen ? itemKey : commandOpen ? slashKey : ''
  const menuCount = atOpen ? items.length : commandOpen ? commands.length : 0

  // accept replaces the token with the highlighted suggestion: directories
  // keep their separator so completion continues, files end the token. The
  // tracked caret and DOM selection land after the insertion (past a file's
  // trailing space) once the controlled commit reaches the textarea.
  const accept = (suggestion: FileSuggestion): string => {
    if (token === null) return value
    const insert = `${suggestion.path}${suggestion.dir ? '' : ' '}`
    const nextCaret = token.start + 1 + insert.length
    const next = `${value.slice(0, token.start)}@${insert}${value.slice(caret)}`
    pendingSelectionRef.current = { text: next, caret: nextCaret }
    setCaret(nextCaret)
    // a following Enter submits instead of completing again
    setPick({ key: '', index: 0, moved: false })
    onChange(next)
    return next
  }

  // acceptCommand splices the chosen command over the slash query, the
  // trailing space ends the token since most commands take an argument, and
  // the next Enter submits. Returns the draft it produced so a moved Enter
  // can send it in one press.
  const acceptCommand = (cmd: CommandDoc): string => {
    if (slash === null) return value
    const insert = `/${cmd.name} `
    const next = `${insert}${value.slice(caret)}`
    pendingSelectionRef.current = { text: next, caret: insert.length }
    setCaret(insert.length)
    // a following Enter submits instead of completing again
    setPick({ key: '', index: 0, moved: false })
    onChange(next)
    return next
  }
  const acceptRow = (i: number): string =>
    atOpen ? accept(items[i] ?? items[0]) : acceptCommand(commands[i] ?? commands[0])
  const highlight = menuKey !== '' && pick.key === menuKey ? pick.index : 0
  const moved = menuKey !== '' && pick.key === menuKey && pick.moved

  // openSearchOverlay arms the blank Ctrl+R surface and dismisses every menu a
  // pending completion could resurrect when the search closes without an
  // accept: the @ lookup's key covers a reply still in flight even with no
  // menu rendered yet, menuKey keeps an open slash menu hidden.
  const openSearchOverlay = () => {
    setSuggestions(null)
    setPick({ key: '', index: 0, moved: false })
    setDismissed(itemKey || menuKey)
    setRawSearch(openSearch(recallItems))
    if (hasRecallProp) recall.refresh()
    else setRecallNonce((n) => n + 1)
    areaRef.current?.focus({ preventScroll: true }) // touch opens from a button; typing starts now
  }

  // closeSearch drops the search without an accept, like Esc with no match:
  // blur and outside presses both land here, the held draft stays untouched.
  const closeSearch = () => setRawSearch(null)

  // applySearchKey feeds one machine key and resolves its outcome: accept
  // places the highlighted match, anything else updates the overlay state or
  // tears it down (the first Esc with no match closes only, draft untouched).
  const applySearchKey = (key: SearchKey): void => {
    if (search === null) return
    const { search: next, outcome } = searchKey(search, key)
    if (outcome === 'close') {
      setRawSearch(null)
      return
    }
    setRawSearch(next)
    if (outcome === 'accept') acceptSearchMatch(currentMatch(next)!, next.query)
  }

  // routeSearchKey maps one keydown onto the machine, reporting whether the
  // overlay claimed it. Unclaimed keys (a modified chord, PageUp) close the
  // overlay and fall through to the field's own handling, ajent's searchPass.
  // Shift stays a text gesture: an uppercase rune joins the query, while
  // Shift+Enter passes through. A lone modifier press is not a chord, so it
  // never closes anything, and an IME mid-composition keeps its keys while the
  // overlay waits.
  const routeSearchKey = (ev: KeyboardEvent<HTMLTextAreaElement>): boolean => {
    if (search === null || ev.nativeEvent.isComposing) return search !== null
    switch (ev.key) {
      case 'Shift':
      case 'Control':
      case 'Alt':
      case 'Meta':
        return true
    }
    let key: SearchKey | undefined
    if (!ev.ctrlKey && !ev.metaKey && !ev.altKey) {
      switch (ev.key) {
        case 'Enter':
          // Enter accepts without sending, the first Esc selects the same way
          if (!ev.shiftKey) key = { type: 'accept' }
          break
        case 'Escape':
          key = { type: 'accept' }
          break
        case 'Backspace':
          key = { type: 'backspace' }
          break
        case 'ArrowUp':
          if (!ev.shiftKey) key = { type: 'highlight', delta: -1 }
          break
        case 'ArrowDown':
          if (!ev.shiftKey) key = { type: 'highlight', delta: 1 }
          break
        default:
          if (ev.key.length === 1) key = { type: 'input', text: ev.key }
      }
    }
    if (key === undefined) {
      setRawSearch(null) // unclaimed: close and let the press proceed
      return false
    }
    ev.preventDefault()
    applySearchKey(key)
    return true
  }

  // acceptSearchMatch closes the overlay and places the match into the draft
  // through the recall's accept rule, the caret landing on the match
  // occurrence (falling back to the end when the offset cannot be located,
  // the same degradation the highlight takes). Arrow browsing restarts from
  // the list's newest entry after any accept.
  const acceptSearchMatch = (text: string, query: string) => {
    setRawSearch(null)
    const next = acceptRecall(text, valueRef.current)
    const at = matchOffset(text, query)
    pendingSelectionRef.current = {
      text: next,
      caret: Math.min(at === -1 ? next.length : at, next.length),
    }
    promptNav.current = null
    onChange(next)
  }

  // recallStep walks the armed list: delta 1 recalls older, -1 newer, and
  // past the newest the held draft comes back. Only an up arrow at the
  // draft's edge arms a fresh episode, always from the list's newest entry.
  const recallStep = (delta: 1 | -1): boolean => {
    let nav = promptNav.current
    if (nav === null) {
      if (delta !== 1 || recallItems.length === 0) return false
      nav = { items: recallItems, index: -1, stash: valueRef.current, expected: valueRef.current }
    }
    const at = nav.index + delta
    if (at >= nav.items.length) {
      promptNav.current = nav // already holding the oldest prompt
      return true
    }
    if (at < 0) {
      promptNav.current = null // the live buffer is back, the episode ends
      replaceDraft(nav.stash)
      return true
    }
    const text = nav.items[at]
    promptNav.current = { ...nav, index: at, expected: text }
    replaceDraft(text)
    return true
  }

  // replaceDraftAt lands one deliberate edit (recall fill, kill, yank)
  // through the draft path: the tracked caret and DOM selection park where
  // the edit leaves them once the controlled commit reaches the textarea.
  const replaceDraftAt = (next: EditState): void => {
    pendingSelectionRef.current = { text: next.value, caret: next.selectionStart }
    setCaret(next.selectionStart)
    onChange(next.value)
  }

  // replaceDraft applies one recall fill: the caret parks at the end like
  // every programmatic fill.
  const replaceDraft = (text: string) => {
    replaceDraftAt({ value: text, selectionStart: text.length, selectionEnd: text.length })
  }

  // applyKillKey runs one TUI kill/yank chord over the live textarea, the
  // math stays pure (editKeys.ts). An empty kill touches nothing so an older
  // snapshot stays held, a restore consumes its snapshot, and the layout
  // effect above drops it on any other edit.
  const applyKillKey = (key: 'k' | 'u' | 'y', el: HTMLTextAreaElement): void => {
    const current = valueRef.current
    const state: EditState = {
      value: current,
      selectionStart: el.selectionStart ?? current.length,
      selectionEnd: el.selectionEnd ?? current.length,
    }
    if (key !== 'y') {
      const killed = key === 'k' ? killLineEnd(state) : killLineStart(state)
      if (killed === undefined) return
      killYank.current = killed.snapshot
      replaceDraftAt(killed.next)
      return
    }
    const restored = yank(killYank.current)
    if (restored === undefined) return
    killYank.current = null // the restore consumes the snapshot
    replaceDraftAt(restored)
  }

  // A fresh tap focuses before the browser's default action so WebKit's
  // keyboard reveal scroll never runs: it fights the inset lift and can land
  // the view at the page top (preventScroll is iOS 15.5+). A focused field
  // keeps native caret placement.
  const focusFreshTap = (ev: PointerEvent<HTMLTextAreaElement>) => {
    if (ev.button !== 0) return
    if (document.activeElement !== ev.currentTarget) ev.currentTarget.focus({ preventScroll: true })
  }

  // Stepping past the command menu's fold keeps the highlighted row visible,
  // the same guarantee the history search's list gives its cursor.
  const activeCommandRef = useRef<HTMLButtonElement | null>(null)
  useEffect(() => {
    if (commandOpen) activeCommandRef.current?.scrollIntoView({ block: 'nearest' })
  }, [commandOpen, highlight])

  useImperativeHandle(ref, () => ({ openSearch: openSearchOverlay }))

  const onKeyDown = (ev: KeyboardEvent<HTMLTextAreaElement>) => {
    // Ctrl+R opens the reverse search with preventDefault (it reloads on some
    // browsers), while open the same press steps to older matches, the
    // overlay's only stepping key. A field with no recall source claims the
    // chord and does nothing, since a reload would cost the draft.
    if (ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.shiftKey && ev.key.toLowerCase() === 'r') {
      if (ev.nativeEvent.isComposing) return
      ev.preventDefault()
      if (!hasRecall) return
      if (search !== null) applySearchKey({ type: 'step-older' })
      else openSearchOverlay()
      return
    }
    if (search !== null && routeSearchKey(ev)) return
    if (menuKey !== '') {
      // an IME mid-composition keeps its keys: candidates and cancel ride them
      if (ev.nativeEvent.isComposing) return
      switch (ev.key) {
        case 'Tab':
          ev.preventDefault()
          acceptRow(highlight)
          return
        case 'ArrowDown':
          ev.preventDefault()
          setPick((p) => ({
            key: menuKey,
            index: Math.min(p.key === menuKey ? p.index + 1 : 1, menuCount - 1),
            moved: true,
          }))
          return
        case 'ArrowUp':
          ev.preventDefault()
          setPick((p) => ({
            key: menuKey,
            index: Math.max(p.key === menuKey ? p.index - 1 : 0, 0),
            moved: true,
          }))
          return
        case 'Enter':
          // Shift+Enter keeps its newline meaning while a menu is open. On
          // touch, Enter accepts the highlighted row so completion keeps
          // working without modifiers, on desktop a moved selection completes
          // first, then sends, and an un-moved one falls through to the plain
          // Enter rule below (the TUI overlay's key rules).
          if (!ev.shiftKey) {
            if (touchKeyboard) {
              ev.preventDefault()
              acceptRow(highlight)
              return
            }
            if (moved) {
              ev.preventDefault()
              const next = acceptRow(highlight)
              onEnter?.(next)
              return
            }
          }
          break
        case 'Escape':
          ev.preventDefault()
          setDismissed(menuKey) // the same query stays hidden until it changes
          return
      }
    }
    // Tab with a completable token and no live menu brings completion back:
    // ajent's Esc-dismissed menu reopens on the next Tab (complete.go), so the
    // dismissal lifts, an @ lookup skips its debounce, and focus stays in the
    // field. An empty result is an acknowledged no-op like the TUI rule flash;
    // with nothing completable at all the browser keeps its focus move.
    if (
      search === null &&
      ev.key === 'Tab' &&
      !ev.shiftKey &&
      !ev.nativeEvent.isComposing &&
      (token !== null || slash !== null)
    ) {
      ev.preventDefault()
      setDismissed(null)
      setPick({ key: '', index: 0, moved: false })
      if (query !== undefined && hasSource) setForcedQuery(query)
      return
    }
    // Ctrl/Cmd+J mirrors Shift+Enter's newline because Chrome, Firefox and
    // Safari deliver the press to the page. Ctrl+Shift+J (DevTools) and AltGr
    // stay with the browser, a completion menu and an IME mid-composition keep
    // their keys. The caret lands through pendingSelectionRef like accept()'s.
    if (
      menuKey === '' &&
      (ev.ctrlKey || ev.metaKey) &&
      !ev.altKey &&
      !ev.shiftKey &&
      ev.key.toLowerCase() === 'j'
    ) {
      if (ev.nativeEvent.isComposing) return
      ev.preventDefault()
      const el = ev.currentTarget
      const start = el.selectionStart ?? value.length
      const end = el.selectionEnd ?? value.length
      const next = `${value.slice(0, start)}\n${value.slice(end)}`
      pendingSelectionRef.current = { text: next, caret: start + 1 }
      setCaret(start + 1)
      onChange(next)
      return
    }
    // Ctrl+K / Ctrl+U / Ctrl+Y carry the TUI's kill/yank into the prompt
    // (literal Ctrl only, so Meta stays with the browser and AltGr passes
    // through). The completion menus and the history search keep their keys,
    // and an IME mid-composition is left alone. The chord is claimed even
    // when a kill removes nothing: Ctrl+K and Ctrl+U are browser chords
    // (address bar search, view source) that must not fire from the prompt.
    if (
      search === null &&
      menuKey === '' &&
      ev.ctrlKey &&
      !ev.metaKey &&
      !ev.altKey &&
      !ev.shiftKey &&
      !ev.nativeEvent.isComposing
    ) {
      const killKey = ev.key.toLowerCase()
      if (killKey === 'k' || killKey === 'u' || killKey === 'y') {
        ev.preventDefault()
        applyKillKey(killKey, ev.currentTarget)
        return
      }
    }
    // Plain arrows browse the recall list, an episode always arming from its
    // newest entry, including right after a search accept. Cursor-first like
    // ajent: on the first visual row Up moves the caret to the prompt's start
    // and only a press already on the very first character recalls older, Down
    // mirrors this at the end. A recalled multi-line prompt is editable text,
    // so its caret must reach an edge before the next step, and any edit
    // landing a different draft disarms the browse.
    if (!ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.shiftKey) {
      const el = ev.currentTarget
      const from = el.selectionStart
      if (from === el.selectionEnd && from !== null) {
        const firstBreak = value.indexOf('\n')
        const rowStart = value.lastIndexOf('\n') + 1
        if (ev.key === 'ArrowUp') {
          if (from === 0) {
            if (recallStep(1)) {
              ev.preventDefault()
              return
            }
          } else if (from <= (firstBreak === -1 ? value.length : firstBreak)) {
            // already on the first visual row: jump to the prompt's start
            ev.preventDefault()
            el.setSelectionRange(0, 0)
            return
          }
        } else if (ev.key === 'ArrowDown') {
          if (from === value.length) {
            if (recallStep(-1)) {
              ev.preventDefault()
              return
            }
          } else if (from >= rowStart) {
            // already on the last visual row: jump to the prompt's end
            ev.preventDefault()
            el.setSelectionRange(value.length, value.length)
            return
          }
        }
      }
    }
    if (ev.key !== 'Enter' || ev.shiftKey) return
    if (ev.nativeEvent.isComposing) return // an IME mid-composition is not a send
    if (touchKeyboard) return // Enter stays a newline; the host's button submits
    if (onEnter === undefined) return // a dialog field keeps Enter a newline
    ev.preventDefault()
    onEnter(value)
  }

  const textareaClass = [className, capped ? 'capped' : ''].filter(Boolean).join(' ') || undefined

  return (
    <>
      {atOpen && (
        <MenuPopover
          anchorRef={anchor}
          matchWidth
          restoreFocus={false}
          className={popoverClassName}
          onClose={() => setDismissed(itemKey)}
        >
          <ul className="at-menu" role="listbox" aria-label="Path suggestions">
            {/* one activation path per row: the prevented pointerdown keeps
                the textarea's caret, click accepts exactly once for touch
                and mouse, and the keyboard stays owned by the textarea's
                key rules */}
            {items.map((item, i) => (
              <li key={item.path}>
                <button
                  type="button"
                  role="option"
                  aria-selected={i === highlight}
                  className={i === highlight ? 'active' : ''}
                  onPointerDown={(ev) => ev.preventDefault()}
                  onClick={() => accept(item)}
                  onMouseEnter={() => setPick({ key: itemKey, index: i, moved: true })}
                >
                  {item.path}
                </button>
              </li>
            ))}
          </ul>
        </MenuPopover>
      )}
      {commandOpen && (
        <MenuPopover
          anchorRef={anchor}
          matchWidth
          restoreFocus={false}
          className={popoverClassName}
          onClose={() => setDismissed(slashKey)}
        >
          <ul className="at-menu slash-menu" role="listbox" aria-label="Commands">
            {commands.map((cmd, i) => (
              <li key={cmd.name}>
                <button
                  type="button"
                  role="option"
                  aria-selected={i === highlight}
                  className={i === highlight ? 'active' : ''}
                  ref={i === highlight ? activeCommandRef : undefined}
                  onPointerDown={(ev) => ev.preventDefault()}
                  onClick={() => acceptCommand(cmd)}
                  onMouseEnter={() => setPick({ key: slashKey, index: i, moved: true })}
                >
                  <span className="slash-name">/{cmd.name}</span>
                  <span className="slash-desc">{cmd.description}</span>
                </button>
              </li>
            ))}
          </ul>
        </MenuPopover>
      )}
      {search !== null && (
        // rows keep the caret through prevented pointerdown, so blur only
        // fires when focus truly left the field
        <MenuPopover
          anchorRef={anchor}
          matchWidth
          restoreFocus={false}
          className={popoverClassName}
          onClose={closeSearch}
        >
          <HistorySearchOverlay
            search={search}
            onHighlight={(delta) => applySearchKey({ type: 'highlight', delta })}
            onAccept={(text) => acceptSearchMatch(text, search.query)}
            onClose={() => applySearchKey({ type: 'close' })}
          />
        </MenuPopover>
      )}
      {leading}
      <textarea
        ref={areaRef}
        rows={autosize ? 1 : rows}
        className={textareaClass}
        value={shown}
        placeholder={placeholder}
        aria-label={ariaLabel}
        aria-invalid={ariaInvalid}
        aria-describedby={ariaDescribedBy}
        disabled={disabled}
        onChange={(ev) => {
          if (search !== null) {
            applySearchKey({ type: 'replace', query: ev.target.value })
            return // the draft never changes while the search holds the keys
          }
          onChange(ev.target.value)
        }}
        onPaste={(ev) => {
          // a paste joins the query, never the draft, while the search is
          // open, so its images never upload into a query
          if (search !== null) {
            ev.preventDefault()
            applySearchKey({ type: 'input', text: ev.clipboardData.getData('text') })
            return
          }
          onPaste?.(ev)
        }}
        onKeyDown={onKeyDown}
        onBlur={closeSearch} // focus out without an accept tears the search down
        onPointerDown={focusFreshTap}
        onSelect={(ev) => setCaret(ev.currentTarget.selectionStart ?? 0)}
      />
    </>
  )
}

// replaceAccept is the default recall accept: a history match replaces the
// field, the way a shell reverse search lands its match on the line.
function replaceAccept(text: string): string {
  return text
}

// atMenuKey names one @ completion menu identity: the source plus token text.
function atMenuKey(source: string, query: string): string {
  return `${source}\u0000${query}`
}

// fetchFiles answers one @-completion lookup against the source: a live
// session resolves its own cwd, a workspace path lists directly.
function fetchFiles(
  sessionId: string | undefined,
  workspace: string | undefined,
  query: string,
  signal: AbortSignal,
): Promise<FileSuggestion[]> {
  const reply =
    sessionId !== undefined
      ? sessions.files(sessionId, query, signal)
      : completions.files(workspace ?? '', query, signal)
  return reply.then((res) => res.items ?? [])
}

// fetchRecallLines answers one recall listing against the source, newest
// first as the wire serves it.
function fetchRecallLines(
  sessionId: string | undefined,
  workspace: string | undefined,
  signal: AbortSignal,
): Promise<string[]> {
  const reply =
    sessionId !== undefined
      ? sessions.recallLines(sessionId, '', recallPage, signal)
      : completions.recallLines(workspace ?? '', '', recallPage, signal)
  return reply.then((res) => (res.items ?? []).map((row) => row.text))
}

// viewportHeight reports the height the field can be seen in: the visual
// viewport excludes a phone keyboard, innerHeight stands in without one.
function viewportHeight(): number {
  return window.visualViewport?.height ?? window.innerHeight
}
