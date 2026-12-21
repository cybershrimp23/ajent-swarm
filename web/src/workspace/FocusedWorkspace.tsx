import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { MouseEvent } from 'react'
import { useSearchParams } from 'react-router'

import { useSwarm } from '../providers/swarm'
import { useAuth } from '../providers/auth'
import { useWorkspace } from '../providers/workspace'
import { useNow } from '../hooks/useNow'
import { useListSelection } from '../hooks/useListSelection'
import SessionView from '../screens/SessionView'
import { RenameControl } from '../session/RenameControl'
import { tildePath } from '../session/names'
import { relativeTime } from '../session/rewind'
import { useSessionNamer } from '../session/useSessionLabel'
import { sessionDrag, useSessionDrag } from '../ui/dndContext'
import { overlayOpen } from '../ui/overlayStack'
import { CheckIcon } from '../ui/icons'
import { GroupDot } from '../ui/GroupDot'
import { groupColorStyle, groupMemberCounts, inGroup } from '../ui/groups'
import type { GroupFilter } from '../ui/groups'
import { Toasts } from '../hooks/Toasts'
import { useGroupWrites } from '../hooks/useGroupWrites'
import { SessionContextMenu, useSessionMenu } from '../session/SessionContextMenu'
import { AutoGroupToggle } from '../ui/AutoGroupToggle'
import { useWorkspaceKeys } from './keys'
import { ShortcutOverlay } from './ShortcutOverlay'
import { GroupFilterBar } from './GroupFilterBar'
import { StatusBadge } from '../session/StatusBadge'
import { OneshotBadge } from '../session/OneshotBadge'
import {
  attentionSectionTitles,
  chainNoticeOf,
  instanceKey,
  isActionable,
  groupPositions,
  sessionBadgeOf,
} from './attention'
import type { AttentionItem, GroupStackPos } from './attention'

// innerControl reports whether a press landed on one of the row's own controls,
// which keep their native gesture under every modifier
function innerControl(ev: MouseEvent): boolean {
  const el = ev.target as Element | null
  // a portal (the rename editor) bubbles through the React tree but not the
  // DOM, so its presses never count as row-body gestures
  if (el === null || !ev.currentTarget.contains(el)) return true
  const control = el.closest('a, button, input, select, textarea, label, [role="button"]')
  return control !== null && control !== ev.currentTarget
}

// FocusedWorkspace answers "what needs me right now": a ranked rail split
// in three queues (states wanting a human answer above, idle agents
// waiting below them, busy sessions last) beside exactly one SessionView.
// Pinned sessions top the rail under their own Pinned section, in pin order
// whatever their live state. Rows are tabbable buttons with an inline
// check-off on actionable ones, matching the j/k shortcuts and mobile's
// switcher rows. Dragging one row onto another groups them: the dropped-on
// row anchors the join or merge, a drag lifted from a picked row carries the
// whole selection, and the rail never reorders beyond the shared clustering.
// A strip of group dots caps the rail and narrows it to one group, or to the
// ungrouped rows, without touching the open view. The selected session
// persists in the layout profile, recently viewed sessions stay warm in the
// store, so swapping rows is instant.
export default function FocusedWorkspace() {
  const { sessions, sessionsLoaded } = useSwarm()
  const auth = useAuth()
  const {
    needs,
    waiting,
    working,
    acknowledgeItem,
    profile,
    selectFocusedSession,
    pinnedSessionIds,
    setGroupDraft,
  } = useWorkspace()
  const { dragging } = useSessionDrag()

  const [searchParams, setSearchParams] = useSearchParams()
  const selected = profile.focused.selectedSessionId
  // the strip's group filter is view state, never persisted, so a reload never
  // opens onto a narrowed rail
  const [groupFilter, setGroupFilter] = useState<GroupFilter | null>(null)

  // Deep links select their session once, then leave the URL clean.
  useEffect(() => {
    const linked = searchParams.get('session')
    if (linked === null) return
    selectFocusedSession(linked)
    setSearchParams({}, { replace: true })
  }, [searchParams, selectFocusedSession, setSearchParams])

  // the live roster in queue order: the rows the strip lists its groups over
  // and the selection keeps through a filter
  const roster = useMemo(() => [...needs, ...waiting, ...working], [needs, waiting, working])
  // a filter whose last row left reads as no filter, so the rail never holds
  // an empty view over nothing. It narrows every queue alike before the pinned
  // split, so a filtered rail keeps its sections and pin order
  const filter = useMemo(
    () =>
      groupFilter !== null && roster.some((item) => inGroup(item, groupFilter))
        ? groupFilter
        : null,
    [roster, groupFilter],
  )
  const queues = useMemo(() => {
    if (filter === null) return { needs, waiting, working }
    const keep = (list: AttentionItem[]) => list.filter((item) => inGroup(item, filter))
    return { needs: keep(needs), waiting: keep(waiting), working: keep(working) }
  }, [needs, waiting, working, filter])

  // Pinned sessions lead the rail in pin order whatever their live state;
  // the queues below keep only the unpinned rest.
  const pinnedRows = useMemo(() => {
    const live = [...queues.needs, ...queues.waiting, ...queues.working].filter((item) =>
      pinnedSessionIds.includes(item.sessionId),
    )
    return live.sort(
      (a, b) => pinnedSessionIds.indexOf(a.sessionId) - pinnedSessionIds.indexOf(b.sessionId),
    )
  }, [queues, pinnedSessionIds])
  const unpinned = useMemo(() => {
    const keep = (rows: AttentionItem[]) =>
      rows.filter((item) => !pinnedSessionIds.includes(item.sessionId))
    return {
      needs: keep(queues.needs),
      waiting: keep(queues.waiting),
      working: keep(queues.working),
    }
  }, [queues, pinnedSessionIds])
  const nameFor = useSessionNamer()

  // the unnamed groups' dots report member counts over the listing, the
  // roster every group write refreshes first
  const groupCounts = useMemo(() => groupMemberCounts(sessions), [sessions])

  // rows is the flat list the keyboard machine reads: cursor
  // fallback, j/k movement, digits and check-off all bind to what renders.
  const rows = useMemo(
    () => [...pinnedRows, ...unpinned.needs, ...unpinned.waiting, ...unpinned.working],
    [pinnedRows, unpinned],
  )
  // the rail is a linear list, so ranges follow row order; the whole roster
  // stays selected through queue moves and a group filter, only a row that
  // leaves prunes
  const rowKeys = useMemo(() => rows.map((item) => instanceKey(item.sessionId, item.pid)), [rows])
  const rosterKeys = useMemo(
    () => roster.map((item) => instanceKey(item.sessionId, item.pid)),
    [roster],
  )
  const selection = useListSelection(rowKeys, rosterKeys, { dismissSelector: '[data-session-id]' })
  // the selection's session ids, twins collapsed: a context menu opened over
  // a picked row acts on every picked session, filtered-out rows included
  const selectedSessionIds = useMemo(() => {
    const idsOf = new Map(
      roster.map((item) => [instanceKey(item.sessionId, item.pid), item.sessionId]),
    )
    return [
      ...new Set(
        selection.selectedKeys
          .map((key) => idsOf.get(key))
          .filter((id): id is string => id !== undefined),
      ),
    ]
  }, [roster, selection.selectedKeys])
  const [cursorId, setCursorId] = useState<string | null>(selected ?? rows[0]?.sessionId ?? null)
  // the cursor outline is a keyboard affordance: a pointer click moves the
  // cursor without leaving an accent outline that reads like a selection
  const [cursorByKeyboard, setCursorByKeyboard] = useState(true)

  // The cursor follows reality through the rows: a row no longer listed
  // (acked, exited) snaps the cursor to the first one, and the selected
  // session stays selected -- the open view never navigates or clears.
  const cursorIndex = Math.max(
    0,
    rows.findIndex((r) => r.sessionId === cursorId),
  )
  const cursor = rows[cursorIndex]?.sessionId ?? null

  const railRef = useRef<HTMLDivElement>(null)
  const mainRef = useRef<HTMLDivElement>(null)
  const [showShortcuts, setShowShortcuts] = useState(false)
  const [groupOver, setGroupOver] = useState<string | null>(null)
  // the open view takes a foreign drop like a rail row: the viewed session is
  // the anchor, so grouping never needs a second stop in the rail
  const [mainOver, setMainOver] = useState(false)
  const mainDroppable = dragging !== null && selected !== undefined && dragging.lead !== selected
  const { menu, openSessionMenu, closeSessionMenu } = useSessionMenu()
  const now = useNow(15_000)
  // grouping writes report through their own stack
  const { group: groupWrite, toasts } = useGroupWrites()

  // focusOpenSession hands the caret to the viewed session: its docked
  // dialog's first answer control when one is up, else the prompt textarea.
  // The selectors stay owned by DialogDock and Composer, and the card scope
  // keeps transient resolved chips from taking the caret. Reports whether
  // the move landed -- a composer disabled while its stream connects takes
  // none.
  const focusOpenSession = useCallback((): boolean => {
    const main = mainRef.current
    if (main === null) return false
    const dialog = main
      .querySelector<HTMLElement>('[aria-label="Open dialogs"] .dialog-card')
      ?.querySelector<HTMLElement>('button:not([disabled]), input:not([disabled])')
    const target = dialog ?? main.querySelector<HTMLElement>('.composer textarea')
    if (target === null) return false
    target.focus()
    return document.activeElement === target
  }, [])

  // the keyboard-open handoff: Enter or Space on a row arms this one-shot and
  // every attempt runs through the effect below. The selected view commits
  // while its stream still connects, so nothing can take focus yet -- the
  // effect then watches for the first target appearing or enabling in the DOM
  // and lands the caret exactly then. Deterministic triggers throughout,
  // never a timeout; pointer selections clear any pending handoff.
  const pendingFocusRef = useRef<string | null>(null)
  const [handoffTick, setHandoffTick] = useState(0)
  useEffect(() => {
    const wanted = pendingFocusRef.current
    if (wanted === null || selected !== wanted) return
    if (focusOpenSession()) {
      pendingFocusRef.current = null
      return
    }
    const main = mainRef.current
    if (main === null) return
    const observer = new MutationObserver(() => {
      if (pendingFocusRef.current !== wanted || !focusOpenSession()) return
      pendingFocusRef.current = null
      observer.disconnect()
    })
    observer.observe(main, {
      subtree: true,
      childList: true,
      attributes: true,
      attributeFilter: ['disabled'],
    })
    return () => observer.disconnect()
  }, [handoffTick, selected, focusOpenSession])

  const open = useCallback(
    (sessionId: string, keyboard = false) => {
      selectFocusedSession(sessionId)
      setCursorId(sessionId)
      setCursorByKeyboard(keyboard)
      if (!keyboard) {
        pendingFocusRef.current = null // pointer selection never moves focus
        return
      }
      pendingFocusRef.current = sessionId
      // re-arming on every keyboard open, same row included, so the effect
      // above owns each attempt
      setHandoffTick((t) => t + 1)
    },
    [selectFocusedSession],
  )

  useWorkspaceKeys({
    onNext: () => {
      setCursorByKeyboard(true)
      setCursorId(rows[Math.min(cursorIndex + 1, rows.length - 1)]?.sessionId ?? null)
    },
    onPrevious: () => {
      setCursorByKeyboard(true)
      setCursorId(rows[Math.max(cursorIndex - 1, 0)]?.sessionId ?? null)
    },
    // the workspace Enter is keyboard activation: it hands focus over too
    onOpen: () => {
      const item = rows[cursorIndex]
      if (!item) return
      selection.pick(instanceKey(item.sessionId, item.pid))
      open(item.sessionId, true)
    },
    onReview: () => {
      setCursorByKeyboard(true)
      const item = rows[cursorIndex]
      if (item) acknowledgeItem(item)
    },
    onDigit: (position) => {
      setCursorByKeyboard(true)
      setCursorId(rows[position - 1]?.sessionId ?? cursor)
    },
    // Escape reaches here only when the viewed session claimed nothing: an
    // interrupt wins first, otherwise the rail row takes the caret
    onEscape: () => {
      // a selection clears first; only an empty one hands the caret back to the
      // cursor row
      if (selection.selectedKeys.length > 0) {
        selection.clear()
        return
      }
      railRef.current?.querySelector<HTMLElement>('[data-cursor="true"]')?.focus()
    },
    onShortcuts: () => setShowShortcuts(true),
  })

  // Keep the keyboard cursor visible while it moves.
  useEffect(() => {
    railRef.current
      ?.querySelector<HTMLElement>('[data-cursor="true"]')
      ?.scrollIntoView({ block: 'nearest' })
  }, [cursor])

  // The rail's sections in display order, the three queues titled from the
  // shared model. Rows badge their own kind, so a queue never encodes state,
  // empty sections render no title at all.
  const railSections = (
    [
      { id: 'pinned', title: 'Pinned', rows: pinnedRows },
      { id: 'needs', title: attentionSectionTitles.needs, rows: unpinned.needs },
      { id: 'waiting', title: attentionSectionTitles.waiting, rows: unpinned.waiting },
      { id: 'working', title: attentionSectionTitles.working, rows: unpinned.working },
    ] as const
  ).filter((section) => section.rows.length > 0)

  const renderRow = (item: AttentionItem, pos: GroupStackPos | undefined) => {
    const key = instanceKey(item.sessionId, item.pid)
    const isCursor = item.sessionId === cursor
    const isSelected = item.sessionId === selected
    const picked = selection.isSelected(key)
    // the stored swarm title leads, its workspace path sits below in small
    // muted text so long titles keep the whole line
    const row = sessions.find((s) => s.sessionId === item.sessionId)
    const label = nameFor(item.sessionId)
    // a drag never marks its own row as the target: self-drops cannot happen
    const droppable = dragging !== null && dragging.lead !== item.sessionId
    return (
      <div
        key={`${item.sessionId}:${item.pid}`}
        role="button"
        tabIndex={0}
        className={`rail-row kind-${item.kind} ${isSelected ? 'selected' : ''} ${
          picked ? 'picked' : ''
        } ${item.groupId !== undefined ? 'grouped' : ''} ${
          groupOver === item.sessionId ? 'group-target' : ''
        }`}
        aria-pressed={picked}
        style={groupColorStyle(item.groupId, item.groupColor)}
        data-group-pos={pos}
        data-cursor={isCursor || undefined}
        data-cursor-keyboard={isCursor && cursorByKeyboard ? true : undefined}
        data-session-id={item.sessionId}
        draggable
        onDragStart={(ev) => {
          // inner controls own their gestures: a rename or check-off press
          // never starts a row drag
          if (ev.target !== ev.currentTarget) return
          ev.dataTransfer.setData('text/plain', item.sessionId) // Firefox drags need data
          ev.dataTransfer.effectAllowed = 'link'
          // a grab on a picked row carries the whole selection with it
          sessionDrag.begin(item.sessionId, picked ? selectedSessionIds : undefined)
        }}
        onDragEnd={() => {
          setGroupOver(null)
          setMainOver(false)
          sessionDrag.end()
        }}
        onDragOver={(ev) => {
          // rail drops only group, they never reorder, so every foreign row
          // highlights as a target while a drag flies
          if (!droppable) return
          ev.preventDefault()
          ev.dataTransfer.dropEffect = 'link'
          setGroupOver(item.sessionId)
        }}
        onDragLeave={(ev) => {
          // leaving for a child control is not leaving the row, the highlight
          // holds while the pointer crosses inner buttons
          if (ev.currentTarget.contains(ev.relatedTarget as Node)) return
          if (groupOver === item.sessionId) setGroupOver(null)
        }}
        onDrop={(ev) => {
          if (!droppable || dragging === null) return
          ev.preventDefault()
          // the dropped-on row anchors; a carried selection moves whole into
          // its group, every named session leaving its former group behind.
          // The anchor itself is already there as the path's session
          groupWrite(
            item.sessionId,
            dragging.ids.filter((id) => id !== item.sessionId),
          )
          setGroupOver(null)
          sessionDrag.end()
        }}
        onMouseDown={(ev) => {
          // a modifier press never text-selects the row; inner controls keep
          // their own gesture
          if ((ev.shiftKey || ev.ctrlKey || ev.metaKey) && !innerControl(ev)) ev.preventDefault()
        }}
        onClick={(ev) => {
          if (!ev.currentTarget.contains(ev.target as Node)) return
          // shift ranges from the anchor, ctrl/cmd toggles the row alone; a
          // plain click picks the row alone and opens the session, so the
          // next shift or ctrl gesture starts from it
          if (selection.modifierClick(key, ev)) {
            ev.preventDefault()
            return
          }
          selection.pick(key)
          open(item.sessionId)
        }}
        onContextMenu={(ev) => {
          if (!ev.currentTarget.contains(ev.target as Node)) return
          // a press on an unpicked row makes it the whole selection, so the
          // menu speaks for that row alone; a picked row keeps every pick
          const ids = picked ? selectedSessionIds : [item.sessionId]
          if (!picked) selection.pick(key)
          openSessionMenu(ev, item.sessionId, ids)
        }}
        onKeyDown={(ev) => {
          // a tabbable row activates itself like the native button it imitates
          // preventDefault stands the global Enter binding down, inner controls
          // keep their own activation; keyboard activation hands focus over.
          // Rows are page content: an open overlay layer owns the keys, the
          // same stand-down the global bindings take
          if (overlayOpen()) return
          if (ev.target !== ev.currentTarget) return
          if (ev.key !== 'Enter' && ev.key !== ' ') return
          ev.preventDefault()
          selection.pick(key)
          open(item.sessionId, true)
        }}
      >
        <span className="rail-top">
          {item.groupId !== undefined && (
            <GroupDot
              name={item.groupName}
              members={groupCounts.get(item.groupId) ?? 1}
              onOpen={() => setGroupDraft({ sessionId: item.sessionId })}
            />
          )}
          <span className="rail-name">{label}</span>
          <RenameControl sessionId={item.sessionId} label={label} />
          <span className="rail-meta">
            {/* the shared badge derivation: a chained wait outranks plain
                waiting, so queued follow-up sessions never read as idle */}
            <StatusBadge status={sessionBadgeOf(item.running, item)} />
            {/* the glyph alone fits the rail row */}
            {item.oneshot === true && <OneshotBadge compact />}
            {/* since=0 is a row without a wait stamp */}
            {item.since > 0 && (
              <span className="muted rail-wait">
                {relativeTime(item.since, now, { bare: true })}
              </span>
            )}
          </span>
        </span>
        {row?.workspace && (
          <span className="rail-path muted" title={row.workspace}>
            {tildePath(row.workspace, auth.home)}
          </span>
        )}
        {/* the check-off mirrors mobile's switcher: one shared ack path,
            settled on every device */}
        <span className="rail-bottom">
          <span className="rail-reason">
            {(chainNoticeOf(item, nameFor) ?? item.reason) ||
              (item.kind === 'working' ? 'working…' : '')}
          </span>
          {isActionable(item.kind) && (
            <button
              type="button"
              className="rail-check icon-btn"
              aria-label={`Mark ${label} reviewed`}
              onClick={(ev) => {
                ev.stopPropagation()
                acknowledgeItem(item)
              }}
            >
              <CheckIcon />
            </button>
          )}
        </span>
      </div>
    )
  }

  return (
    <div className="workspace focused-workspace">
      <div className="focus-rail">
        <GroupFilterBar rows={roster} filter={filter} onChange={setGroupFilter} />
        <div
          className="rail-scroll"
          ref={railRef}
          aria-label="Focus queue"
          onContextMenu={(ev) => {
            // blank rail space owns no session menu: clear the selection and
            // keep the browser's menu out of the surface; a portal's event is
            // not the rail's
            if (!ev.currentTarget.contains(ev.target as Node)) return
            if ((ev.target as Element).closest('[data-session-id]') !== null) return
            ev.preventDefault()
            selection.clear()
          }}
        >
          {railSections.length === 0 ? (
            !sessionsLoaded ? (
              // an empty rail claims nothing before the first roster commits
              <p className="muted" role="status" aria-busy="true">
                Loading sessions…
              </p>
            ) : (
              <p className="muted">No sessions running</p>
            )
          ) : (
            railSections.map((section) => {
              // stack positions are a function of adjacency within the rendered
              // section, computed after the pinned split so pulling a member out
              // re-reads who is first and last for the rows that remain
              const positions = groupPositions(section.rows)
              return (
                <div className="rail-section" key={section.id}>
                  <div className="rail-section-title">
                    {section.title} <span className="muted">({section.rows.length})</span>
                  </div>
                  {section.rows.map((item) =>
                    renderRow(item, positions.get(instanceKey(item.sessionId, item.pid))),
                  )}
                </div>
              )
            })
          )}
        </div>
        {/* the launch grouping switch lives at the rail's foot, outside the
            scroll port, exactly where its effects show up as colored rows */}
        <div className="rail-footer">
          {selection.selectedKeys.length > 1 && (
            <div className="rail-selection">
              <span className="muted">{selection.selectedKeys.length} selected</span>
              <button type="button" onClick={selection.clear}>
                Clear selection
              </button>
            </div>
          )}
          <AutoGroupToggle />
        </div>
      </div>

      <div
        className={`workspace-main ${mainOver ? 'group-target' : ''}`}
        ref={mainRef}
        onDragOver={(ev) => {
          if (!mainDroppable) return
          ev.preventDefault()
          ev.dataTransfer.dropEffect = 'link'
          setMainOver(true)
        }}
        onDragLeave={(ev) => {
          if (mainOver && !ev.currentTarget.contains(ev.relatedTarget as Node)) setMainOver(false)
        }}
        onDrop={(ev) => {
          if (!mainDroppable || dragging === null || selected === undefined) return
          ev.preventDefault()
          // the viewed session anchors; a carried selection moves whole into
          // its group, every named session leaving its former group behind
          groupWrite(
            selected,
            dragging.ids.filter((id) => id !== selected),
          )
          setMainOver(false)
          sessionDrag.end()
        }}
      >
        {selected ? (
          <SessionView sessionId={selected} />
        ) : (
          <div className="workspace-placeholder muted">
            <p>Select a session from the rail.</p>
            <p className="rail-hint">j/k to move · Enter to open · ? for shortcuts</p>
          </div>
        )}
      </div>

      {showShortcuts && <ShortcutOverlay mode="focused" onClose={() => setShowShortcuts(false)} />}
      <SessionContextMenu menu={menu} onClose={closeSessionMenu} />
      <Toasts {...toasts} />
    </div>
  )
}
