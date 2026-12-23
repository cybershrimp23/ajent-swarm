// The switcher's pure model: launcher rows derived from the fleet listing
// plus the shared attention digest. Alive rows rank like the desktop rail and
// carry the queue they render under, with pinned sessions pulled ahead under
// their own Pinned heading in pin order whatever their live state (the same
// split the desktop focus rail renders), and a trailing Recent section of ended
// runs so a fresh exit stays one tap from resume: at least minEndedRows
// always, plus every exit inside the recent window however many ran.
import { childEnded, type SessionStatus } from '../api/types'
import type { SessionGrouping } from '../workspace/sessionGrouping'
import { groupSessionRows } from '../workspace/sessionGrouping'
import {
  anchorChained,
  attentionQueue,
  attentionSectionTitles,
  clusterGrouped,
  compareAttention,
  instanceKey,
  isActionable,
  sessionBadgeOf,
  type AttentionItem,
  type AttentionQueue,
  type AttentionSort,
  type SessionBadge,
} from '../workspace/attention'

// The ended tail keeps at least minEndedRows rows, older runs beyond that
// drop off, staying reachable through saved sessions and their transcripts.
const minEndedRows = 4

// Everything ended within this window stays listed beside the minimum. This
// mirrors pkg/fleet's listing cap, so both surfaces agree by construction.
const endedWindowMs = 2 * 60 * 60 * 1000

type SwitcherStatus = SessionBadge | 'ended'

// SwitcherSection mirrors the desktop rail's queues: pinned sessions lead
// under Pinned, states wanting a human answer render under Needs input, idle
// agents under Waiting, busy and digest-less rows under Working, and the
// exited tail last.
type SwitcherSection = AttentionQueue | 'ended' | 'pinned'

export interface SwitcherRow {
  sessionId: string
  pid?: number // instance discriminator: twin rows share a session id
  label: string // rendered through the shared display-name helper upstream
  status: SwitcherStatus
  section: SwitcherSection // rail queue or pin pull-ahead, fixed at build time
  reason: string // one-line digest reason when attention knows this session
  queued: number // prompts waiting in the session's queue; badged on launcher rows
  checkOff: boolean // a row that may be acknowledged; waiting rows refuse
  workspace?: string // carried from the listing, the resume target directory
  exitedAt?: number // unix milliseconds, ended sessions
  oneshot?: boolean // a one-shot (cli prompted) run
  model?: string // launch facts the resume path hands back
  commandPrefix?: string
  chainedOn?: string // the session this row waits behind, drives Working anchoring
  // group facts, the listing's first and the digest's while the listing lags;
  // a row without a group omits all three
  groupId?: string
  groupName?: string
  groupColor?: number // palette index 1..8
  state: string // lifecycle used by the optional host/state view grouping
  spawnedBy: SessionStatus['spawnedBy']
  hostId?: string
  hostName?: string
}

// GroupedSwitcherRows is one rendered queue: its id keys and styles the
// block, the title heads it, and the rows keep their incoming order.
interface GroupedSwitcherRows {
  section: string
  title: string
  rows: SwitcherRow[]
}

const sectionOrder: readonly SwitcherSection[] = ['pinned', 'needs', 'waiting', 'working', 'ended']

// buildSwitcherRows folds the listing and attention items into launcher rows.
// Attention is optional: a missing digest merely drops badges and reasons
// until its next poll. Digests pair with their own instance when both sides
// know the pid, otherwise any digest for the session stands in.
export function buildSwitcherRows(
  sessions: readonly SessionStatus[],
  labelFor: (s: SessionStatus) => string,
  items?: readonly AttentionItem[],
  pinnedSessionIds?: readonly string[],
): SwitcherRow[] {
  const byInstance = new Map(items?.map((i) => [instanceKey(i.sessionId, i.pid), i]))
  const bySession = new Map(items?.map((i) => [i.sessionId, i]))
  const digestFor = (s: SessionStatus): AttentionItem | undefined =>
    (s.pid !== undefined ? byInstance.get(instanceKey(s.sessionId, s.pid)) : undefined) ??
    bySession.get(s.sessionId)

  const alive: AliveRow[] = []
  const exited: SwitcherRow[] = []
  for (const s of sessions) {
    if (childEnded(s.state)) {
      exited.push({
        sessionId: s.sessionId,
        pid: s.pid,
        label: labelFor(s),
        status: 'ended',
        section: 'ended',
        reason: s.detail ?? '',
        queued: 0, // waiting work cannot outlive the run
        checkOff: false,
        workspace: s.workspace,
        exitedAt: s.exitedAt,
        oneshot: s.oneshot,
        model: s.model,
        commandPrefix: s.commandPrefix,
        groupId: s.groupId,
        groupName: s.groupName,
        groupColor: s.groupColor,
        state: s.state,
        spawnedBy: s.spawnedBy,
        hostId: s.hostId,
        hostName: s.hostName,
      })
      continue
    }
    const item = digestFor(s)
    const entry: AttentionSort = {
      sessionId: s.sessionId,
      kind: item?.kind,
      since: item?.since,
      queuedAt: item?.queuedAt,
      parked: item?.parked,
      parkedAt: item?.parkedAt,
      chainedOn: item?.chainedOn,
    }
    alive.push({
      ...entry,
      row: {
        sessionId: s.sessionId,
        pid: s.pid,
        label: labelFor(s),
        status: sessionBadgeOf(s.running, item),
        // the row's rail queue: digest-less rows share Working, exactly as
        // attentionRank places them
        section: attentionQueue(entry),
        reason: item?.reason ?? '',
        queued: s.queued,
        workspace: s.workspace,
        oneshot: s.oneshot ?? item?.oneshot,
        checkOff: item !== undefined && isActionable(item.kind),
        chainedOn: item?.chainedOn,
        // the listing leads, the digest stands in while it lags behind
        groupId: s.groupId ?? item?.groupId,
        groupName: s.groupName ?? item?.groupName,
        groupColor: s.groupColor ?? item?.groupColor,
        state: s.state,
        spawnedBy: s.spawnedBy,
        hostId: s.hostId,
        hostName: s.hostName,
      },
    })
  }

  // Pinned alive rows leave their queue and lead in pin order, ended ones
  // stay put; the queues below keep only the unpinned rest. Twin instances
  // share a session id, so both follow it.
  const pins = pinnedSessionIds ?? []
  const pinned = alive.filter((a) => pins.includes(a.row.sessionId))
  const rest = alive.filter((a) => !pins.includes(a.row.sessionId))
  pinned.sort((a, b) => pins.indexOf(a.row.sessionId) - pins.indexOf(b.row.sessionId))
  rest.sort(compareAttention)
  exited.sort((a, b) => (b.exitedAt ?? 0) - (a.exitedAt ?? 0))
  return [
    ...pinned.map((a) => ({ ...a.row, section: 'pinned' as const })),
    ...rest.map((a) => a.row),
    ...capEnded(exited),
  ]
}

// capEnded keeps the pinned minimum plus every exit inside the recent window
// rows arrive most-recent-first, so everything past the window drops as one
// tail. Rows without a timestamp rank oldest and only fill the minimum.
function capEnded(rows: readonly SwitcherRow[]): SwitcherRow[] {
  if (rows.length <= minEndedRows) return [...rows]
  const now = Date.now()
  let kept = minEndedRows
  while (
    kept < rows.length &&
    rows[kept].exitedAt !== undefined &&
    now - rows[kept].exitedAt! <= endedWindowMs
  ) {
    kept++
  }
  return rows.slice(0, kept)
}

// switcherRoute picks the mobile route for one switcher row: ended sessions
// read their transcript read-only, alive ones join the live session view.
// Every mobile surface that opens a switcher row navigates through this, so
// the two routes can never drift apart.
export function switcherRoute(row: SwitcherRow): string {
  const base = row.status === 'ended' ? '/m/read/' : '/s/'
  return `${base}${encodeURIComponent(row.sessionId)}`
}

// groupSwitcherRows slices rows into rail-ordered queues for rendering without
// re-sorting, so mobile and desktop can never disagree. Working anchors chained
// rows below the session they wait behind, then every section but Pinned
// clusters group members at their earliest-ranked row, the same two passes the
// desktop rail runs. The ended cap runs first, so clustering never rescues a
// row the window dropped; Pinned keeps pin order. Empty queues drop out.
export function groupSwitcherRows(
  rows: readonly SwitcherRow[],
  grouping: SessionGrouping = 'none',
): GroupedSwitcherRows[] {
  if (grouping !== 'none') {
    return groupSessionRows(rows, grouping).map((group) => ({
      section: group.id,
      title: group.title,
      rows: group.rows,
    }))
  }
  return sectionOrder.flatMap((section): GroupedSwitcherRows[] => {
    const matched = rows.filter((r) => r.section === section)
    // the render path enforces the ended window even when a producer skips it
    const sectionRows =
      section === 'ended'
        ? capEnded(matched)
        : section === 'working'
          ? anchorChained(matched)
          : matched
    const ordered = section === 'pinned' ? sectionRows : clusterGrouped(sectionRows)
    if (ordered.length === 0) return []
    // only the ended tail is switcher-specific, alive headings read the
    // shared queue titles plus Pinned so the launcher cannot drift from the
    // desktop rail
    const title =
      section === 'ended'
        ? 'Recent'
        : section === 'pinned'
          ? 'Pinned'
          : attentionSectionTitles[section]
    return [{ section, title, rows: ordered }]
  })
}

// AliveRow pairs a row with the sort facts the shared attention order reads:
// rows without a digest carry only their session id, so they rank with
// working yet stay name-stable.
interface AliveRow extends AttentionSort {
  row: SwitcherRow
}
