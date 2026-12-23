import { del, get, patch, post, postForm, put } from './client'
import type {
  AgentsListResult,
  AgentsStopResult,
  AttachmentReply,
  AttentionAck,
  AttentionRow,
  AutoGroupResumeReply,
  Chain,
  ChainRequest,
  CtlState,
  EntriesPage,
  FilesReply,
  GlobalSettings,
  Group,
  GroupPauseReply,
  GroupPatch,
  Job,
  LaunchRequest,
  LaunchResult,
  MeReply,
  ModelListing,
  ModeReply,
  ModelState,
  QueueRequest,
  QueueRecallRow,
  RecallLinesReply,
  RecallRow,
  ResolveAnswer,
  ResolveReply,
  RecoveryReply,
  RemoteHost,
  RemoteHostCreated,
  RewindCandidates,
  RewindReply,
  Run,
  SavedEntriesPage,
  SavedSession,
  SchedulePreview,
  SessionStatus,
  SettingSetReply,
  SettingsRowsReply,
  SubmitReply,
  ToolSetReply,
  ToolState,
} from './types'

// Auth endpoints. Bootstrap answers 409 once a password already exists.
export const auth = {
  me: () => get<MeReply>('/api/me'),
  login: (username: string, password: string) =>
    post<void>('/api/auth/login', { username, password }),
  logout: () => post<void>('/api/auth/logout'),
  bootstrap: (password: string) => post<void>('/api/auth/bootstrap', { password }),
}

// Enrolled outbound connectors. Creation returns the host token only once.
export const hosts = {
  list: () => get<RemoteHost[]>('/api/hosts'),
  create: (name: string) =>
    post<RemoteHostCreated>('/api/hosts', {
      name,
      server: `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/agent`,
    }),
  revoke: (id: string) => del<void>(`/api/hosts/${encodeURIComponent(id)}`),
}

// Session listing and lifecycle.
export const fleet = {
  sessions: () => get<SessionStatus[]>('/api/sessions'),
  attention: () => get<AttentionRow[]>('/api/attention'),
  // Server-side attention acknowledgments: one check-off settles every device.
  ackAttention: (req: AttentionAck) => post<void>('/api/attention/ack', req),
  launch: (req: LaunchRequest) => post<LaunchResult>('/api/sessions', req),
  saved: () => get<SavedSession[]>('/api/saved-sessions'),
  // Offline transcript read for a recorded session, before continues the walk
  // back in time from a previous page's cursor.
  savedEntries: (id: string, before = '', limit = 200) => {
    const params = new URLSearchParams({ limit: String(limit) })
    if (before !== '') params.set('before', before)
    return get<SavedEntriesPage>(`/api/saved-sessions/${encodeURIComponent(id)}/entries?${params}`)
  },
  // Startup recovery: the record behind the rebuild prompt, a resume of the
  // selected lost sessions (every lost one when omitted), and a skip that
  // leaves them ended for a manual resume.
  recovery: () => get<RecoveryReply>('/api/recovery'),
  recoveryResume: (sessionIds?: string[]) =>
    post<RecoveryReply>('/api/recovery/resume', sessionIds === undefined ? {} : { sessionIds }),
  recoverySkip: () => post<RecoveryReply>('/api/recovery/skip'),
}

// Model options for swarm-level pickers: every live session's registry
// unioned into one sorted list.
export const models = {
  options: (signal?: AbortSignal) => get<ModelState[]>('/api/models/options', { signal }),
}

// Tool options for swarm-level pickers: every live session's /tools rows
// unioned by name, best-effort since availability differs per workspace.
export const tools = {
  options: (signal?: AbortSignal) => get<ToolState[]>('/api/tools/options', { signal }),
}

// Swarm-level settings, persisted in swarm's database across restarts.
export const settings = {
  get: (signal?: AbortSignal) => get<GlobalSettings>('/api/settings', { signal }),
  set: (next: Partial<GlobalSettings>) => put<GlobalSettings>('/api/settings', next),
  // resumeAutoGroup clears one directory's auto-group pause, grouping the
  // named session now when it still runs.
  resumeAutoGroup: (workspace: string, sessionId?: string) =>
    post<AutoGroupResumeReply>('/api/settings/auto-group/resume', { workspace, sessionId }),
}

// Prompt lookups against a workspace directory rather than a live session, for
// prompts that have not launched yet (chain follow-ups and jobs): the same
// reply shapes as the session-scoped files and recall-lines routes.
export const completions = {
  files: (workspace: string, query: string, signal?: AbortSignal) => {
    const params = new URLSearchParams({ workspace, query })
    return get<FilesReply>(`/api/files?${params}`, { signal })
  },
  recallLines: (workspace: string, query = '', limit = 500, signal?: AbortSignal) => {
    const params = new URLSearchParams({ workspace, limit: String(limit) })
    if (query !== '') params.set('query', query)
    return get<RecallLinesReply>(`/api/recall-lines?${params}`, { signal })
  },
}

// Session reads and commands against one live instance.
const withID = (id: string, suffix: string) => `/api/sessions/${encodeURIComponent(id)}${suffix}`

export const sessions = {
  snapshot: (id: string, signal?: AbortSignal) =>
    get<CtlState>(withID(id, '/snapshot'), { signal }),
  entries: (id: string, before: string, limit: number, signal?: AbortSignal) => {
    const params = new URLSearchParams()
    if (before !== '') params.set('before', before)
    params.set('limit', String(limit))
    return get<EntriesPage>(`${withID(id, '/entries')}?${params}`, { signal })
  },
  stop: (id: string) => post<void>(withID(id, '/stop')),
  takeControl: (id: string) => post<void>(withID(id, '/take-control')),
  submit: (id: string, line: string, pendingId?: string) =>
    post<SubmitReply>(withID(id, '/submit'), { line, pendingId }),
  // queue parks the line until the session has been idle for the park window
  queue: (id: string, line: string, pendingId?: string) =>
    post<SubmitReply>(withID(id, '/queue'), { line, pendingId }),
  queueRecall: (id: string) => post<QueueRecallRow>(withID(id, '/queue/recall')),
  // chain queues another session behind this one; only a final prompt's
  // answer rides the child's line, the child itself starts once the parent is
  // free of running turns and open dialogs
  chain: (id: string, req: ChainRequest) => post<Chain>(withID(id, '/chain'), req),
  // group joins or merges this session with another one; the path session is
  // the anchor, so its name and color win a merge unless it is unnamed.
  // groupMany moves every named session into the anchor's group in one write,
  // each leaving its former group behind while members left behind keep theirs
  group: (id: string, otherId: string) => post<Group>(withID(id, '/group'), { otherId }),
  groupMany: (id: string, others: readonly string[]) =>
    post<Group>(withID(id, '/group'), { others }),
  interrupt: (id: string) => post<{ stopped?: string }>(withID(id, '/interrupt')),
  // mode jumps straight to a named level, upstream's cycle stays server-side
  setMode: (id: string, mode: string) => post<ModeReply>(withID(id, '/mode'), { mode }),
  rewind: (id: string, head: string) => post<RewindReply>(withID(id, '/rewind'), { head }),
  resolve: (id: string, answer: ResolveAnswer) =>
    post<ResolveReply>(withID(id, '/resolve'), answer),
  recall: (id: string) => post<RecallRow>(withID(id, '/recall')),
  // agents.list is the structured sub-agent read, stop takes one job id or
  // {all:true}, with exactly-one validated upstream.
  agents: (id: string, signal?: AbortSignal) =>
    get<AgentsListResult>(withID(id, '/agents'), { signal }),
  stopAgents: (id: string, target: { id?: string; all?: boolean }) =>
    post<AgentsStopResult>(withID(id, '/agents/stop'), target),
  // The workspace recall listing behind Ctrl+R: what ajent recalls for this
  // session's workspace merged with swarm's typed submits, ?query narrows
  // server-side.
  recallLines: (id: string, query = '', limit = 500, signal?: AbortSignal) => {
    const params = new URLSearchParams({ limit: String(limit) })
    if (query !== '') params.set('query', query)
    return get<RecallLinesReply>(`${withID(id, '/recall-lines')}?${params}`, { signal })
  },
  candidates: (id: string, signal?: AbortSignal) =>
    get<RewindCandidates>(withID(id, '/candidates'), { signal }),
  files: (id: string, query: string, signal?: AbortSignal) => {
    const params = new URLSearchParams({ query })
    return get<FilesReply>(`${withID(id, '/files')}?${params}`, { signal })
  },
  attach: (id: string, file: File) => {
    const form = new FormData()
    form.append('file', file)
    return postForm<AttachmentReply>(withID(id, '/attachments'), form)
  },

  // models.get and model.set without riding a picker dialog.
  models: (id: string, signal?: AbortSignal) =>
    get<ModelListing>(withID(id, '/models'), { signal }),
  setModel: (id: string, model: string) => post<{ model: string }>(withID(id, '/model'), { model }),

  // tools.set reshapes the enabled set, settings.get/set read and write rows.
  setTools: (id: string, names: string[]) => post<ToolSetReply>(withID(id, '/tools'), { names }),
  settings: (id: string, signal?: AbortSignal) =>
    get<SettingsRowsReply>(withID(id, '/settings'), { signal }),
  setSetting: (id: string, key: string, value: unknown, persist?: 'user' | 'project') =>
    post<SettingSetReply>(withID(id, '/setting'), { key, value, persist }),

  // swarm-side display titles, empty clears, ajent's own names stay untouched.
  setTitle: (id: string, title: string) => post<void>(withID(id, '/title'), { title }),
}

// Scheduled jobs and their run history. preview evaluates one draft schedule
// server-side through the trigger loop's own arithmetic, queue parks one
// prompt on a one-shot row that waits for an idle fleet.
export const jobsApi = {
  list: (signal?: AbortSignal) => get<Job[]>('/api/jobs', { signal }),
  create: (job: Partial<Job>) => post<Job>('/api/jobs', job),
  queue: (req: QueueRequest) => post<Job>('/api/jobs/queue', req),
  update: (id: number, job: Partial<Job>) => put<Job>(`/api/jobs/${id}`, job),
  remove: (id: number) => del<void>(`/api/jobs/${id}`),
  fire: (id: number) => post<Run>(`/api/jobs/${id}/run`),
  preview: (job: Partial<Job>, count = 3, signal?: AbortSignal) =>
    post<SchedulePreview>('/api/jobs/preview', { ...job, count }, { signal }),
}

// Run history across every job, ?job= narrows to one.
export const runsApi = {
  list: (jobId?: number, limit = 200, signal?: AbortSignal) => {
    const params = new URLSearchParams({ limit: String(limit) })
    if (jobId !== undefined) params.set('job', String(jobId))
    return get<Run[]>(`/api/runs?${params}`, { signal })
  },
}

// Session chains: the listing backs edit affordances on any device, edit
// rewrites the prompts and command while the chain still waits, cancel stops
// it before delivery.
export const chainsApi = {
  list: (signal?: AbortSignal) => get<Chain[]>('/api/chains', { signal }),
  get: (id: string) => get<Chain>(`/api/chains/${encodeURIComponent(id)}`),
  update: (
    id: string,
    req: Pick<ChainRequest, 'finalPrompt' | 'childPrompt' | 'command' | 'stopParent'>,
  ) => patch<Chain>(`/api/chains/${encodeURIComponent(id)}`, req),
  cancel: (id: string) => del<void>(`/api/chains/${encodeURIComponent(id)}`),
}

// Session groups: the patch renames or recolors (an empty name clears), one
// session's membership delete is idempotent, dissolve removes every row.
export const groupsApi = {
  // create moves every listed session into one new group, each leaving its
  // former group behind while the members left behind keep theirs
  create: (members: string[]) => post<Group>('/api/groups', { members }),
  update: (id: string, req: GroupPatch) =>
    patch<Group>(`/api/groups/${encodeURIComponent(id)}`, req),
  // pause false opts the undo out of the directory pause a dissolve or a
  // last-member removal records by default
  removeMember: (sessionId: string, opts?: { pause?: boolean }) =>
    del<GroupPauseReply>(withID(sessionId, '/group') + pauseQuery(opts)),
  dissolve: (id: string, opts?: { pause?: boolean }) =>
    del<GroupPauseReply>(`/api/groups/${encodeURIComponent(id)}` + pauseQuery(opts)),
}

function pauseQuery(opts?: { pause?: boolean }): string {
  return opts?.pause === false ? '?pause=0' : ''
}
