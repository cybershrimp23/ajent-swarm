// Wire shapes the swarm REST surface serves, mirroring ajent's pkg/ctl
// structs and the fleet listing rows field for field.

export interface SessionInfo {
  id: string
  name?: string
}

export interface Caps {
  reasoning: boolean
  images: boolean
  parallelToolCalls: boolean
}

export interface ModelState {
  key: string
  short: string
  window: number
  caps: Caps
}

export interface ToolState {
  name: string
  source: string
  enabled: boolean
  readOnly: boolean
}

export interface UsageData {
  input: number
  output: number
  cacheRead: number
  cacheWrite: number
  reasoning: number
}

export interface UsageState {
  turns: number
  total: UsageData
  child: UsageData
  byModel?: Record<string, UsageData>
  estimatedTurns: number
}

export interface ContextData {
  used: number
  window: number
  reserve: number
  compact: number
  estimated: boolean
}

export interface QueueRow {
  id: string
  text: string // empty for secret rows; the id always travels
}

export interface ActivityRow {
  key: string
  text: string
  rank: number
}

export interface Segment {
  key: string
  text: string
  short?: string
  order: number
  counts?: Record<string, number> // machine-readable tallies beside the prose
}

export interface SeatState {
  held: boolean
  holder?: string
  yours: boolean
}

export interface InteractionPending {
  id: number
  kind: string // display hint only; answer shapes come from the flags
  prompt: string
  subject?: string
  options?: string[]
  multi?: boolean
  text?: boolean
  secret?: boolean
  chat?: boolean
}

// CtlState is one state.get snapshot, the same shape a stream init carries.
export interface CtlState {
  session: SessionInfo
  workspace: string
  cwd: string
  head: string
  model: ModelState
  permission: string // mode name, '' when no gate exists
  tools?: ToolState[]
  usage: UsageState
  context: ContextData
  running: boolean
  idle: boolean
  spinning: boolean
  queued: number
  queuedRows?: QueueRow[]
  // prompts parked in swarm for the next idle point, oldest first; secrets
  // redact to empty text
  parkedRows?: QueueRow[]
  activity?: ActivityRow[]
  status?: { segments?: Segment[] }
  seat: SeatState
  interactions?: InteractionPending[]
  oneshot?: boolean // a one-shot (cli prompted) run, absent on every other shape
  // Snapshot stamp, present on GET /snapshot replies only (init frames omit
  // it): the actor watermark this state was read under, so events at or below
  // it are already covered by these fields.
  seq?: number
}

// Entry is one transcript line. Data stays opaque here, renderers decode the
// per-type payloads they know and ignore the rest.
export interface Entry {
  id: string
  parentId?: string
  type: string
  ts: number // unix milliseconds
  data?: unknown
}

// --- stream frames, mirroring pkg/fleet/wire.go ---

export interface InitFrame {
  type: 'init'
  sessionId: string
  state: CtlState
  entries: Entry[]
  cursor?: string // id of the oldest entry included, empty when history starts there
}

export interface WireEvent {
  event: string
  seq: number
  data?: unknown
}

export interface EventFrame {
  type: 'event'
  sessionId: string
  event: WireEvent
}

// Child states ride child frames and the listing: lifecycle facts only swarm
// knows, never announced by ajent itself.
export const ChildState = {
  Online: 'online',
  Reconnecting: 'reconnecting',
  Exited: 'exited',
  Gone: 'gone',
} as const

// childEnded reports whether a child state means the session no longer
// serves. Gone covers a run the service itself no longer sees at all.
export function childEnded(state: string): boolean {
  return state === ChildState.Exited || state === ChildState.Gone
}

export interface ChildFrame {
  type: 'child'
  sessionId: string
  state: (typeof ChildState)[keyof typeof ChildState]
  detail?: string
}

export interface ErrorFrame {
  type: 'error'
  sessionId?: string // absent for frame-level refusals that name no session
  code: string
  message?: string
}

export interface HeartbeatFrame {
  type: 'heartbeat'
}

// NoticeFrame broadcasts a swarm-side change no single session's stream
// carries, so every open browser hears it without subscribing: today the
// automatic directory group an adopted external opened or joined, which has
// no launch response to report through.
export interface NoticeFrame {
  type: 'notice'
  kind: string // "group"
  sessionId?: string
  workspace?: string
  group?: LaunchGroup
}

export type ServerFrame =
  InitFrame | EventFrame | ChildFrame | NoticeFrame | ErrorFrame | HeartbeatFrame

// --- REST payload shapes ---

// SessionStatus is one row of GET /api/sessions.
export interface SessionStatus {
  sessionId: string
  name?: string
  title?: string // stored swarm display title, preferred for labels
  workspace?: string
  model?: string
  pid?: number
  state: (typeof ChildState)[keyof typeof ChildState]
  detail?: string
  oneshot?: boolean // a one-shot (cli prompted) run
  seatHeld: boolean
  seatHolder?: string
  seatOurs: boolean
  running: boolean
  spinning?: boolean // busy at a spinner, absent when false
  idle: boolean
  openToolCalls?: number // tool calls awaiting their result, absent when none
  queued: number // prompts waiting in the session's queue
  parked?: number // prompts parked in swarm for the session's next idle point
  parkedPrompt?: string // oldest parked prompt, one line
  parkedAt?: number // unix ms the oldest parked
  // chain facts folded in at read time, present while a chain links sessions
  chainedOn?: string // a live chain delivers into this session: the parent id
  chainedOnId?: string // that link's chain id
  deliveringTo?: string // a live chain this session feeds: the child id
  deliveringId?: string // that link's chain id
  chainFailure?: string // fresh failure cause, both endpoints carry it
  chainHold?: boolean // the outbound chain waits out this session's failed turn
  // group facts folded in at read time; a row without a group omits all three
  groupId?: string
  groupName?: string
  groupColor?: number // palette index 1..8
  openInteractions: number
  lastTurnEnd?: number // unix milliseconds
  lastStop?: string // stop reason of the last finished turn
  lastStopErr?: string // transport or context failure that ended it
  exitedAt?: number // unix milliseconds, ended sessions
  spawnedBy: 'swarm' | 'external' | 'remote'
  hostId?: string
  hostName?: string
  argv?: string
  logPath?: string
  exitCode?: number | null
  logTail?: string
  // launch options as spawned, so a resume relaunches the same way. Absent
  // for externals and rows written before the columns existed.
  launchMode?: LaunchMode
  launchTarget?: string
  commandPrefix?: string
}

// AttentionKind is the server-derived attention class of one digest row:
// what holds input, what awaits review, and how busy the session is.
export type AttentionKind = 'needs-input' | 'needs-review' | 'awaiting' | 'working'

// AttentionRow is one live session's row of GET /api/attention. The digest
// facts (dialog, last stop, activity) carry the focus rail's one-line reasons,
// the ack facts settle rows server-side, and the kind, reason and wait arrive
// derived: clients render them verbatim.
export interface AttentionRow {
  sessionId: string
  pid?: number
  openInteractions: number
  running: boolean
  spinning?: boolean
  idle: boolean
  openToolCalls?: number // tool calls awaiting their result, absent when none
  lastTurnEnd?: number // unix milliseconds
  dialogId?: number // oldest open dialog
  dialogPrompt?: string // its prompt, one line
  dialogAt?: number // when swarm first saw it, unix milliseconds
  lastStop?: string // stop reason of the last turn
  lastStopErr?: string
  activity?: string // top activity row, one line
  parked?: number // prompts parked in swarm for the session's next idle point
  parkedPrompt?: string // oldest parked prompt, one line
  parkedAt?: number // unix ms the oldest parked
  oneshot?: boolean // a one-shot (cli prompted) run
  ackedDialog?: boolean // the oldest open dialog is settled already
  ackedTurn?: number // the session's acknowledged turn end, unix milliseconds
  // chain facts folded in beside the derivation, ids only: clients name the
  // peer session locally and cancel through the per-role chain ids
  chainedOn?: string // a live chain delivers into this session: the parent id
  chainedOnId?: string // that link's chain id
  deliveringTo?: string // a live chain this session feeds: the child id
  deliveringId?: string // that link's chain id
  chainFailure?: string // fresh failure cause, both endpoints carry it
  chainHold?: boolean // the outbound chain waits out this session's failed turn
  // group facts folded in beside the derivation; a row without a group omits
  // all three
  groupId?: string
  groupName?: string
  groupColor?: number // palette index 1..8
  kind: AttentionKind
  reason?: string // one line: the dialog prompt or the turn's stop summary
  since?: number // unix ms the state started; drives waits and ranking
}

// AttentionAck is the POST /api/attention/ack body: exactly one target shape,
// either one dialog (pid tells twin instances apart) or the session's
// turn-end watermark. Any device's check-off settles the row everywhere.
export interface AttentionAck {
  sessionId: string
  pid?: number
  dialogId?: number
  turnEnd?: number // unix milliseconds
}

// EntriesPage is one page of committed history plus the cursor to continue.
export interface EntriesPage {
  entries: Entry[]
  cursor?: string
}

export interface RemoteHost {
  id: string
  name: string
  createdAt: string
  lastUsed?: string
  connected: boolean
}

export interface RemoteHostCreated {
  name: string
  token: string
  command: string
  expiresAt: string
}

// MeReply is GET /api/me for an authenticated principal.
export interface MeReply {
  username: string
  via: string
  home?: string // service host's home dir, for ~-relative workspace labels
  recovery?: RecoveryState // set while a startup recovery blocks the shell
}

// --- session command payloads, mirroring pkg/api/handlers_sessions.go ---

export interface SubmitReply {
  pendingId: string // the echoed correlation optimistic rows resolve by
}

export interface ModeReply {
  mode?: string // empty when no gate exists
}

export interface RewindReply {
  head: string
}

// ResolveAnswer carries exactly one answer shape, validated upstream.
export interface ResolveAnswer {
  dialogId: number
  index?: number
  indexes?: number[]
  text?: string
  chat?: boolean
  cancel?: boolean
}

export interface ResolveReply {
  settled: boolean // a first answer had already won; benign everywhere
}

// RecallRow names the queued prompt that left for edit-and-resubmit.
export interface RecallRow {
  id?: string
  text?: string
}

// QueueRecallRow names the parked prompt that left for edit-and-resubmit,
// queued is false when nothing was parked.
export interface QueueRecallRow {
  queued?: boolean
  line?: string
  pendingId?: string
}

// ChainState mirrors pkg/fleet/chain.go's states: waiting through delivering
// are live and carry a pump, the rest terminal.
export type ChainState =
  'waiting' | 'final' | 'handoff' | 'delivering' | 'done' | 'failed' | 'canceled'

// liveChainStates is the shared editability gate: only waiting and final
// chains accept prompt edits, every live state accepts cancel.
export const liveChainStates: ReadonlySet<ChainState> = new Set([
  'waiting',
  'final',
  'handoff',
  'delivering',
])

// chainEditable reports whether a chain state still accepts prompt edits.
export function chainEditable(state: ChainState): boolean {
  return state === 'waiting' || state === 'final'
}

// Chain is one queued parent-to-child handoff: an optional final prompt runs
// on the parent, its response rides the child's prompt once both sides are
// quiet. Records persist server-side and re-arm after a service restart.
export interface Chain {
  id: string
  parentId: string
  childId: string
  finalPrompt?: string // empty skips the parent turn
  childPrompt: string
  command?: string // pre-delivery command, its output rides ahead of the child prompt
  stopParent?: boolean // stop the parent once the child line lands
  pendingId?: string // rides the child submit, optimistic rows resolve by it
  state: ChainState
  reason?: string // failure cause
  mark?: string // the final prompt's committed entry id, collection bound
  createdAt: number // unix milliseconds
  updatedAt: number // unix milliseconds
}

// ChainRequest is the POST /api/sessions/{id}/chain body: the path names the
// parent, pendingId is optional and minted server-side when omitted.
export interface ChainRequest {
  childId: string
  finalPrompt?: string
  childPrompt: string
  command?: string
  stopParent?: boolean
  pendingId?: string
}

// Group is one colored, optionally named bundle of sessions, at most one per
// session. Chains inherit their parent's group server-side.
export interface Group {
  id: string
  name?: string // absent for auto-created groups
  color: number // palette index 1..8
  members: string[] // session ids
  createdAt: number // unix milliseconds
  updatedAt: number // unix milliseconds
}

// GroupPatch renames or recolors one group, at least one field; an empty
// name clears it.
export interface GroupPatch {
  name?: string
  color?: number
}

export type RewindKind = 'user' | 'assistant' | 'compaction'

// RewindCandidate is one rewirable entry of the transcript tree, every fork
// included, anything upstream refuses never lists here. Depth and Guide draw
// the context tree, Active marks the current head's path, Text carries a user
// prompt in full for rewind-and-edit prefill.
export interface RewindCandidate {
  id: string
  parentId?: string
  kind: RewindKind
  ts: number // unix milliseconds
  label?: string
  isHead: boolean
  depth?: number
  guide?: string
  active?: boolean
  text?: string
  truncated?: boolean
}

export interface RewindCandidates {
  head: string
  candidates: RewindCandidate[]
}

// AttachmentReply names where an upload landed for @-reference submits.
export interface AttachmentReply {
  path: string
}

// FileSuggestion is one @-completion candidate from GET /files: the replacement
// fragment for the composer token, directories carrying their trailing slash.
export interface FileSuggestion {
  path: string
  dir?: boolean
}

export interface FilesReply {
  items: FileSuggestion[]
}

// RecallLineRow is one row of the workspace recall mirror from GET
// /recall-lines: a typed prompt submitted through swarm in that workspace,
// newest first. Text is never empty, withheld rows stay server-side.
export interface RecallLineRow {
  id: number
  text: string
  createdAt: string
}

export interface RecallLinesReply {
  items: RecallLineRow[]
}

// SavedSession is one row of the resume picker listing, most recently used
// first, target is what a launch passes back for the row.
export interface SavedSession {
  id: string
  name?: string
  target: string
  workspace?: string
  model?: string
  commandPrefix?: string // the prefix its newest swarm launch used, absent for externals
  startedMs?: number
  updatedMs: number
  messages: number
  first?: string
  blocked: boolean // recorded in a newer format; resume would refuse it
  live: boolean // tracked by the fleet right now
}

export type LaunchMode = 'new' | 'resume' | 'continue' | 'session'

// --- scheduler shapes, mirroring pkg/store/jobs.go ---

export type ScheduleKind = 'once' | 'interval' | 'daily'
export type MissPolicy = 'skip' | 'fire_late'
export type OverlapPolicy = 'run' | 'skip_if_running'
export type TriggerOn = 'success' | 'error'
// runStatuses is the one list of run statuses, mirrors pkg/store/jobs.go.
export const runStatuses = [
  'running',
  'awaiting_input',
  'ok',
  'failed',
  'timeout',
  'skipped',
] as const
export type RunStatus = (typeof runStatuses)[number]

// Job is one scheduled job row from /api/jobs. nextRunAt stays null while the
// job is disabled or has nothing left to fire.
export interface Job {
  id: number
  name: string
  workspace: string
  commandPrefix?: string
  prompt?: string
  spawnMode: LaunchMode
  sessionTarget?: string
  model?: string
  permission?: string
  tools?: string // comma list of enabled tool names; custom sets only
  toolsCustom?: boolean // off keeps the launched session's default set
  enabled: boolean
  queued?: boolean // one-shot parked by the queue endpoint; server-owned
  scheduleKind: ScheduleKind
  intervalSeconds?: number
  dailyTime?: string // HH:MM wall clock in tz
  tz?: string // IANA name; absent means server local
  weekdays?: string // comma list of sun..sat; absent means every day
  nextRunAt?: string | null
  onMissed: MissPolicy
  overlap: OverlapPolicy
  timeoutMinutes?: number // zero watches unbounded
  keepAlive: boolean
  runWhenIdle?: boolean // hold fires until the fleet has been quiet
  idleMaxDelaySeconds?: number // past this wait a held fire skips; zero waits forever
  triggerCommand?: string // shell gate evaluated before each launch
  triggerOn?: TriggerOn // which exit outcome lets the job run
  createdAt: string
}

// QueueRequest is the POST /api/jobs/queue body: one prompt parked until the
// fleet is idle. Name, workspace and prompt are required, the optional fields
// shape the launch. The fixed job shape around them is server-owned.
export interface QueueRequest {
  name: string
  workspace: string
  prompt: string
  model?: string
  permission?: string
  toolsCustom?: boolean
  tools?: string
  triggerCommand?: string
  triggerOn?: TriggerOn
}

// Run is one row of run history from /api/runs. sessionId stays absent until
// the launch path returned one, a skipped run never launched anything.
export interface Run {
  id: number
  jobId?: number // unlinked when its job was deleted
  sessionId?: string // the session the run executed on
  successorId?: string // the session a recovery recreated it as, links follow it
  prompt?: string
  trigger: 'schedule' | 'manual'
  status: RunStatus
  startedAt: string
  finishedAt?: string
  error?: string
}

// SchedulePreview is POST /api/jobs/preview's reply: the next fires of one
// draft schedule plus what its workspace path check made of the filesystem.
export interface SchedulePreview {
  times: string[]
  workspaceError?: string
}

// SavedEntriesPage is one page of an offline transcript read, oldest first,
// with the cursor to continue back in time.
export interface SavedEntriesPage {
  sessionId: string
  head: string // the derived branch tip
  path?: string
  entries: Entry[]
  cursor?: string
}

export interface LaunchRequest {
  workspace: string
  mode?: LaunchMode
  target?: string
  model?: string
  permission?: string
  commandPrefix?: string
  // autoGroup overrides the swarm-level launch grouping switch for one
  // launch. Omit it to follow the setting.
  autoGroup?: boolean
}

// ModelListing is GET /api/sessions/{id}/models, the models.get registry with
// its active key, a controller picks without riding a picker.
export interface ModelListing {
  active: string
  models: ModelState[]
}

// GlobalSettings is GET /api/settings, swarm's own persisted settings: the
// model the one-shot session titler runs with, empty for the default, and
// whether launches group by workspace. An absent field reads as on, the
// server default.
export interface GlobalSettings {
  titleModel: string
  autoGroup?: boolean
}

export interface ToolSetReply {
  rows: ToolState[] // full replacement after the reshape
}

// SettingRow is one /settings row: label, dotted key, resolved value with its
// source layer, and whether it can change right now.
export interface SettingRow {
  label: string
  key?: string
  value?: unknown
  source?: string // default | user | project | local | session | active
  editable: boolean
  reason?: string
}

export interface SettingsRowsReply {
  rows: SettingRow[]
}

// AgentJob is one sub-agent job as agents.list carries it: the id, its task
// label, lifecycle status and elapsed time. The id doubles as the activity
// row key (sub-N), so records join rows without a second mapping.
export type AgentJobStatus = 'queued' | 'running' | 'done' | 'error' | 'aborted'

export interface AgentJob {
  id: string
  task?: string
  status: AgentJobStatus
  elapsedMs?: number // queue wait when the job never ran, else frozen at finish
}

export interface AgentsListResult {
  jobs: AgentJob[] // job-number order, finished ones included
}

export interface AgentsStopResult {
  stopped: number // jobs actually cancelled
}

export interface SettingSetReply {
  row: SettingRow // the row after the change, menus re-render from it
}

// LaunchGroup reports the directory group a launch opened or joined, or the
// rule that left it ungrouped, so the client can announce it and offer an
// undo or an explanation.
export type LaunchGroupReason = 'paused' | 'multiple_groups' | 'cross_directory' | 'too_many_groups'

export interface LaunchGroup {
  id: string
  name?: string // absent for auto-created groups
  action: 'created' | 'joined' | 'skipped'
  reason?: LaunchGroupReason
  members: number
}

export interface LaunchResult {
  sessionId: string
  pid: number
  workspace: string
  logPath: string
  group?: LaunchGroup
}

// --- recovery shapes, mirroring pkg/fleet/recovery.go ---

// RecoveryState is the startup recovery's lifecycle: pending waits for the
// operator, resuming runs the launches, and resumed or skipped let the shell
// open.
export type RecoveryState = 'pending' | 'resuming' | 'resumed' | 'skipped'

// RecoveryEntryStatus is one lost session's progress through a recovery.
export type RecoveryEntryStatus =
  'lost' | 'starting' | 'resumed' | 'recreated' | 'failed' | 'skipped'

// RecoveryEntry is one session a restart lost: the facts a relaunch needs,
// its status, and the chain, group and park facts derived at read time.
export interface RecoveryEntry {
  sessionId: string
  childId: number
  newSessionId?: string // set once a missing transcript forced a recreate
  workspace: string
  launchMode?: LaunchMode
  launchTarget?: string
  model?: string
  commandPrefix?: string
  title?: string
  origin?: 'swarm' | 'external'
  resumable: boolean // a transcript ajent can resume, false recreates instead
  blocked?: boolean // recorded in a newer format, never resumed
  status: RecoveryEntryStatus
  detail?: string
  chainedOn?: string // a live chain delivers into this session: the parent id
  chainedOnId?: string
  deliveringTo?: string // a live chain this session feeds: the child id
  deliveringId?: string
  groupId?: string
  groupName?: string
  groupColor?: number
  parked?: number
  parkedPrompt?: string
}

// RecoveryChain is one live chain touching a lost session, prompts clipped
// to previews so polls stay small.
export interface RecoveryChain {
  id: string
  parentId: string
  childId: string
  finalPrompt?: string
  childPrompt: string
  state: ChainState
  reason?: string
  stopParent?: boolean
}

// RecoveryPeer is a chain endpoint that is not lost, context for the tree.
export interface RecoveryPeer {
  sessionId: string
  title?: string
  workspace?: string
  state: 'live' | 'ended'
}

// RecoveryReply is GET /api/recovery and the resume/skip replies.
export interface RecoveryReply {
  state: RecoveryState | ''
  createdAt?: number // unix ms the loss was detected
  resolvedAt?: number
  entries: RecoveryEntry[]
  chains: RecoveryChain[]
  peers: RecoveryPeer[]
}

// GroupPauseReply is DELETE /api/groups/{id} and DELETE
// /api/sessions/{id}/group: the workspace whose auto-grouping the mutation
// paused, absent when the group spanned several or no member was live. The
// grouping toast's undo sends pause=0, so its reply never carries one.
export interface GroupPauseReply {
  pausedWorkspace?: string
}

// AutoGroupResumeReply is POST /api/settings/auto-group/resume: the grouping
// resuming performed for the named session, absent when it already ended or
// the directory still cannot group.
export interface AutoGroupResumeReply {
  group?: LaunchGroup
}
