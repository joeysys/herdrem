// Protocol message types — aligned with Go internal/protocol/messages.go

export interface Pane {
  pane_id: string
  agent?: string
  display_agent?: string // after kind_override
  project?: string
  cwd?: string
  host?: string
  status?: string
  agent_status?: string // herdr 0.7+ raw field
  workspace_id?: string
  workspace_label?: string
  kind?: string // "agent" | "shell"
  terminal_title?: string
  terminal_title_stripped?: string
  branch?: string
  prompt?: string
  options?: string[] // approval payloads
  option_labels?: string[] // approval display labels
  prompt_id?: string // prompt-guard: sha256 of the visible screen when the menu was parsed
  tab_id?: string
  name?: string
  label?: string
  tab_label?: string
  /** herdr workspace number. Absent when this relay did not report an order. */
  workspace_order?: number
  /** true when the workspace is a linked worktree. Absent on a primary checkout. */
  workspace_linked?: boolean
  last_active?: number // epoch seconds of last content change
  stale?: boolean // retained from last successful snapshot of a currently unreachable host
  valid_paths?: string[] // file paths in last content that exist on disk
}

export type WorkspaceGitState = 'dirty' | 'clean' | 'non_git' | 'unknown'

export interface WorkspaceGitHostCoverage {
  host: string
  coverage: 'ready' | 'unknown'
}

export interface WorkspaceGitEntry {
  host: string
  workspace_id: string
  state: WorkspaceGitState
}

export interface WorkspaceGitSummary {
  rev: number
  hosts: WorkspaceGitHostCoverage[]
  workspaces: WorkspaceGitEntry[]
}

export interface SpaceRef {
  host: string
  workspace_id: string
}

export interface Hello {
  type: 'hello'
  v: number
  server_version: string
  features: string[]
  /** process start id. Present when the relay can dedupe operation_id. */
  boot_id?: string
}

export interface AgentsSnapshot {
  type: 'agents'
  agents: Pane[]
  workspace_git?: WorkspaceGitSummary
}

export interface BlockedNotify {
  type: 'blocked'
  pane_id: string
  agent?: string
  project?: string
  options: string[]
}

export interface PaneContent {
  type: 'pane_content'
  pane_id: string
  content: string
  lines?: number
  purpose?: 'term' | 'preview' | string
  /** true = content is an incremental delta to append to existing content */
  append?: boolean
  /** revision this content represents (full snapshot) */
  rev?: number
  /** for append: revision of the snapshot the delta extends */
  base_rev?: number
  /** monotonic generation of these bytes; orders a snapshot against a delta while rev stays put */
  gen?: number
  /** for append: generation of the snapshot the delta extends */
  base_gen?: number
  /** relay process that issued gen; a new value starts the sequence over */
  epoch?: number
  /** echoed: subscription refresh — the client must not replace its content with this */
  poll?: boolean
  /** snapshot was cut at the relay baseline cap while the client asked for more */
  truncated?: boolean
}

export interface TodoBinding {
  host: string
  workspace_id: string
  workspace_label?: string
}

export interface Todo {
  id: string
  body: string
  binding?: TodoBinding
  created_at: string
  updated_at: string
}

export interface TodoUpdated {
  type: 'todo_updated'
  todo: Todo
  deleted?: boolean
  req_id?: string // echoed on the initiator's copy only (req-echo)
}

export interface TodosSnapshot {
  type: 'todos'
  todos: Todo[]
}

export interface ErrorMsg {
  type: 'error'
  op: string
  message: string
  key?: string
  req_id?: string
  request_id?: string // echoed for send-ack
}

export interface Sent {
  type: 'sent'
  op: string
  pane_id?: string
  request_id: string
}

export interface FileContent {
  type: 'file_content'
  path: string
  content: string
  encoding?: 'utf-8' | 'base64'
  mime_type?: string
  is_text?: boolean
  is_image?: boolean
  truncated?: boolean
  size?: number
  req_id?: string
}

export interface FileEntry {
  name: string
  type: 'file' | 'dir' | 'link'
  size: number
  mtime?: number
}

export interface FileListing {
  type: 'file_listing'
  path: string
  entries: FileEntry[]
  req_id?: string
}

export interface CommitEntry {
  hash: string
  author: string
  date: string
  subject: string
}

export interface GitDiffContent {
  type: 'git_diff_content'
  cwd: string
  mode: 'unstaged' | 'cached' | 'commit' | 'range'
  commit?: string
  /** second hash, echoed when mode is range */
  commit2?: string
  /** echoed from the request; absent for a patch */
  format?: GitDiffFormat
  content: string
  req_id?: string
}

export interface GitLogViewResult {
  type: 'git_log_view_result'
  cwd: string
  /** git log text; hashes are always full */
  content: string
  /** most commits the relay lists */
  limit: number
  /** output hit the relay's byte cap */
  truncated?: boolean
  req_id?: string
}

export interface GitLogResult {
  type: 'git_log_result'
  cwd: string
  commits: CommitEntry[]
  req_id?: string
}

export interface GitBlameResult {
  type: 'git_blame_result'
  path: string
  /** git blame text for the committed HEAD version */
  content: string
  /** output hit the relay's byte cap */
  truncated?: boolean
  req_id: string
}

export interface Skill {
  label: string
  template: string
}

export interface KindOverride {
  kind: string
  display_agent: string
  updated_at: string
}

export interface TerminalPrefs {
  /** term view subscription-refresh interval in ms (0/absent = client default 6000) */
  poll_ms?: number
}

export interface TimingPrefs {
  /** base agents-snapshot poll tick in ms (0/absent = 3000) */
  snapshot_poll_ms?: number
  /** ms after last client disconnect before enrichment pauses (0/absent = 30000) */
  enrich_grace_ms?: number
  /** host snapshot failure retry backoff in ms (0/absent = 30000) */
  host_retry_ms?: number
  /** browser WS reconnect delay in ms (0/absent = 2000) */
  reconnect_delay_ms?: number
  /** grid card preview refresh in ms (0/absent = 8000); reserved — grid preview is disabled */
  grid_preview_ms?: number
  /** viewing a done pane this many ms auto-marks it read → idle (0/absent = 10000) */
  auto_mark_read_ms?: number
}

export interface Prefs {
  skills?: Skill[]
  agent_cmds?: string[]
  shell_cmds?: string[]
  kind_overrides?: Record<string, KindOverride>
  prefix_by_agent?: Record<string, string>
  terminal?: TerminalPrefs
  timing?: TimingPrefs
  git?: GitPrefs
}

export interface GitPrefs {
  /** run by the relay (sh, in the repo dir) when committing, instead of asking for a message */
  commit_cmd?: string
}

export interface PrefsSnapshot {
  type: 'prefs' | 'prefs_updated'
  prefs: Prefs
  req_id?: string // echoed from the triggering prefs_set
}

// C→S
export interface Respond {
  type: 'respond'
  text: string
  pane_id: string
  opt_index?: number
  submit?: boolean
  request_id?: string
  prompt_id?: string
  operation_id?: string
  boot_id?: string
}

export interface SendText {
  type: 'send_text'
  text: string
  pane_id: string
  submit?: boolean
  /** multi-line text goes as a bracketed paste (feature "send-text-paste") */
  paste?: boolean
  request_id?: string
  /** secret-input: normalized last line the password field was shown for */
  expect_tail?: string
}

export interface SendKeys {
  type: 'send_keys'
  keys: string
  pane_id: string
  request_id?: string
  /** prompt-guard: checked once before sequence is sent */
  prompt_id?: string
  /** one approval; the relay sends these in order and stops on the first error */
  sequence?: string[]
}

export interface ReadPane {
  type: 'read_pane'
  pane_id: string
  lines?: number
  purpose?: 'term' | 'preview' | string
  /** force a direct herdr read, bypassing the poller cache (Refresh button) */
  refresh?: boolean
  /** client declares it understands append deltas (incremental-terminal) */
  incremental?: boolean
  /** subscription-baseline refresh; response is not used to replace content */
  poll?: boolean
}

export interface TodoGet {
  type: 'todo_get'
}

export interface TodoSet {
  type: 'todo_set'
  id?: string
  body: string
  binding?: TodoBinding
  req_id?: string // echoed in the initiator's todo_updated / error (req-echo)
}

export interface MarkPaneRead {
  type: 'mark_pane_read'
  pane_id: string
}

export interface KindOverrideSet {
  type: 'kind_override_set'
  pane_id: string
  host?: string
  display_agent?: string
}

export interface FileRead {
  type: 'file_read'
  path: string
  host?: string
  req_id?: string
}

export interface FileList {
  type: 'file_list'
  path: string
  host?: string
  req_id?: string
}

export type GitDiffMode = 'unstaged' | 'cached' | 'commit' | 'range'
/** `git diff --name-status` instead of the patch */
export type GitDiffFormat = 'name-status'

// --- git status / stage / commit (feature "git-commit") ---
export interface GitStatusEntry {
  /** relative to the requested cwd */
  path: string
  /** M A D R C T U ? (two letters for conflicts, e.g. UU) */
  status: string
  /** rename / copy source */
  orig?: string
}
export interface GitStatusData {
  branch: string
  detached?: boolean
  /** no commit yet */
  initial?: boolean
  upstream?: string
  ahead: number
  behind: number
  staged: GitStatusEntry[]
  unstaged: GitStatusEntry[]
  untracked: GitStatusEntry[]
  conflicted: GitStatusEntry[]
  /** staged files outside cwd that a commit would also record */
  staged_outside: number
  truncated?: boolean
}
export interface GitStatusResultMsg extends GitStatusData {
  type: 'git_status_result'
  cwd: string
  req_id?: string
  /** a commit is running in this repo (possibly started from another page) */
  commit_running?: boolean
  /** the last finished commit's reply, kept by the relay for a few minutes */
  last_commit?: GitCommitResultMsg
  /** a sync operation is running in this repo */
  sync_running?: GitSyncAction
  /** the last finished sync's reply, kept by the relay for a few minutes */
  last_sync?: GitSyncResultMsg
}
export interface GitCommitResultMsg {
  type: 'git_commit_result'
  cwd: string
  req_id?: string
  ok: boolean
  hash?: string
  subject?: string
  output?: string
  error?: string
  command?: string
}
export interface GitStatusReq { type: 'git_status'; cwd: string; host?: string; req_id?: string }
export interface GitStageReq {
  type: 'git_stage'
  cwd: string
  host?: string
  paths?: string[]
  all?: boolean
  unstage?: boolean
  req_id?: string
}
export interface GitCommitReq {
  type: 'git_commit'
  cwd: string
  host?: string
  message?: string
  use_command?: boolean
  req_id?: string
}
export type GitSyncAction = 'fetch' | 'pull' | 'push'
export interface GitSyncReq {
  type: 'git_sync'
  cwd: string
  host?: string
  action: GitSyncAction
  req_id?: string
}
export interface GitSyncResultMsg {
  type: 'git_sync_result'
  cwd: string
  req_id?: string
  action: GitSyncAction
  ok: boolean
  output?: string
  error?: string
}
export interface GitDiscardReq {
  type: 'git_discard'
  cwd: string
  host?: string
  path: string
  req_id?: string
}

export interface GitDiff {
  type: 'git_diff'
  cwd: string
  host?: string
  mode: GitDiffMode
  /** one hash for commit mode; the "from" hash for range mode */
  commit?: string
  /** the "to" hash for range mode (feature "git-range") */
  commit2?: string
  /** feature "git-name-status"; omitted for a patch */
  format?: GitDiffFormat
  req_id?: string
}

export interface GitLog {
  type: 'git_log'
  cwd: string
  host?: string
  req_id?: string
}

/** The log view's switches (feature "git-log-view"), one git flag each. */
export interface GitLogOptions {
  oneline: boolean
  graph: boolean
  all: boolean
}

export interface GitLogViewReq extends Partial<GitLogOptions> {
  type: 'git_log_view'
  cwd: string
  host?: string
  req_id?: string
}

/** Requests `git blame` for a file path (feature "git-blame"). */
export interface GitBlame {
  type: 'git_blame'
  path: string
  host?: string
  req_id: string
}

export interface PrefsGet {
  type: 'prefs_get'
}

export interface PrefsSet {
  type: 'prefs_set'
  section: 'skills' | 'agent_cmds' | 'shell_cmds' | 'kind_overrides' | 'prefix_by_agent' | 'terminal' | 'timing' | 'git'
  data: unknown
  req_id?: string // client-generated; echoed in prefs_updated / error
}

export interface KindOverrideClear {
  type: 'kind_override_clear'
  pane_id: string
  host?: string
}

export interface TunnelInfo {
  id: string
  port?: number
  file_path?: string
  host?: string
  target_host?: string
  public_url: string
  status: 'starting' | 'active' | 'error' | 'closed'
  auth_mode: 'token_gate' | 'basic_auth' | 'direct'
  token?: string
  error?: string
  created_at: number
}

export interface TunnelsSnapshot {
  type: 'tunnels'
  tunnels: TunnelInfo[]
}

export interface TunnelUpdated {
  type: 'tunnel_updated'
  tunnel: TunnelInfo
  req_id?: string // echoed on the initiator's copy (req-echo)
}

export interface TunnelCreate {
  type: 'tunnel_create'
  port?: number
  file_path?: string
  host?: string
  auth_mode?: 'token_gate' | 'basic_auth' | 'direct'
  pin?: string
  req_id?: string // echoed in the initiator's tunnel_updated / error (req-echo)
}

export interface TunnelClose {
  type: 'tunnel_close'
  id: string
}

export interface TunnelsList {
  type: 'tunnels_list'
}

export interface PaneCreate {
  type: 'pane_create'
  mode: 'shell' | 'workspace' | 'tab'
  pane_id?: string
  workspace_id?: string
  host?: string
  direction?: 'right' | 'down'
  cwd?: string
  label?: string
  operation_id?: string
  boot_id?: string
}

export interface PaneCreated {
  type: 'pane_created'
  pane_id: string
  mode: 'shell' | 'workspace' | 'tab'
  host?: string
}

export interface SessionRename {
  type: 'session_rename'
  target: 'workspace' | 'tab' | 'pane'
  id: string
  label?: string
  host?: string
  clear?: boolean
}

export interface WorkspaceMove {
  type: 'workspace_move'
  workspace_id: string
  insert_index: number
  host?: string
}

export interface SessionClose {
  type: 'session_close'
  target: 'workspace' | 'tab' | 'pane'
  id: string
  host?: string
  group?: boolean
  operation_id?: string
  boot_id?: string
}

export interface SessionOK {
  type: 'session_ok'
  op: string
  id?: string
}

export interface WorktreeListReq {
  type: 'worktree_list'
  workspace_id: string
  host?: string
}

export interface WorktreeEntry {
  path: string
  branch?: string
  label?: string
  open_workspace_id?: string
  linked?: boolean
}

export interface WorktreesMsg {
  type: 'worktrees'
  workspace_id: string
  host?: string
  entries: WorktreeEntry[]
}

export interface WorktreeCreateReq {
  type: 'worktree_create'
  workspace_id: string
  host?: string
  branch?: string
  base?: string
  label?: string
  agent?: string
  operation_id?: string
  boot_id?: string
}

export interface WorktreeOpenReq {
  type: 'worktree_open'
  workspace_id?: string
  host?: string
  path: string
  branch?: string
  label?: string
}

export interface WorktreeRemoveReq {
  type: 'worktree_remove'
  workspace_id: string
  host?: string
  force?: boolean
  operation_id?: string
  boot_id?: string
}

export interface WorktreeReady {
  type: 'worktree_ready'
  op: 'worktree_create' | 'worktree_open'
  workspace_id: string
  pane_id?: string
  branch?: string
  path?: string
  already_open?: boolean
  host?: string
}

// --- shared input history (feature "input-history") ---
// Entry shape is the wire/disk format of internal/store/history.go.
export interface HistoryWireEntry {
  c: string
  t: number
  n: number
  p?: string
  k?: 'sh' | 'ag'
  a?: string
  w?: string
  h?: string
  s?: string
  l?: string
  f?: boolean
}
export interface HistorySnapshotMsg { type: 'history'; entries: HistoryWireEntry[] }
export interface HistoryAddedMsg { type: 'history_added'; entry: HistoryWireEntry }
export interface HistoryRemovedMsg { type: 'history_removed'; kind: 'sh' | 'ag'; text: string }
export interface HistoryClearedMsg { type: 'history_cleared'; kind: 'all' | 'sh' | 'ag'; host?: string; workspace_id?: string }
export interface HistoryFavoritedMsg {
  type: 'history_favorited'
  kind: 'sh' | 'ag'
  text: string
  favorite: boolean
  everywhere?: boolean
  host?: string
  workspace_id?: string
}
export interface HistoryRecord {
  type: 'history_record'
  text: string
  kind: 'sh' | 'ag'
  pane_id?: string
  host?: string
  workspace_id?: string
  workspace_label?: string
  agent?: string
  title?: string
}
export interface HistoryRemove { type: 'history_remove'; kind: 'sh' | 'ag'; text: string }
export interface HistoryClear { type: 'history_clear'; kind: 'all' | 'sh' | 'ag'; host?: string; workspace_id?: string }
export interface HistoryFavorite {
  type: 'history_favorite'
  kind: 'sh' | 'ag'
  text: string
  favorite: boolean
  everywhere?: boolean
  host?: string
  workspace_id?: string
}
export interface HistoryImport { type: 'history_import'; entries: HistoryWireEntry[] }

export type ServerMessage =
  | GitStatusResultMsg
  | GitCommitResultMsg
  | GitSyncResultMsg
  | HistorySnapshotMsg
  | HistoryAddedMsg
  | HistoryRemovedMsg
  | HistoryClearedMsg
  | HistoryFavoritedMsg
  | Hello
  | AgentsSnapshot
  | BlockedNotify
  | PaneContent
  | TodoUpdated
  | TodosSnapshot
  | FileContent
  | FileListing
  | GitDiffContent
  | GitLogResult
  | GitLogViewResult
  | GitBlameResult
  | PrefsSnapshot
  | ErrorMsg
  | Sent
  | TunnelsSnapshot
  | TunnelUpdated
  | PaneCreated
  | SessionOK
  | WorktreesMsg
  | WorktreeReady
  | CoreSessionsSnapshot
  | CoreSessionDetail
  | CoreSessionStarted
  | CoreSessionContent
  | CoreSessionAck
  | CoreAttachOpened
  | CoreAttachData
  | CoreAttachResize
  | CoreAttachClosed

// --- herdr-core sessions (feature "core-sessions") ---
// Strictly isolated from legacy TUI Pane / agents types.
export interface CoreRawStatus {
  state: string
  kind?: string
  msg?: string
  app?: string
  title?: string
  progress?: number
}

export interface CoreSessionCapabilities {
  read: boolean
  send: boolean
  keys: boolean
  attach?: boolean
  approve?: boolean
  files: boolean
  git: boolean
  remove?: boolean
}

export interface CoreMachineView {
  name: string
  target?: string
  id?: string
  host?: string
  version?: string
  state: string
  why?: string
}

export interface CoreSession {
  session_id: string
  source: 'core'
  instance_id: string
  core_id?: string
  core_name?: string
  machine_id: string
  native_address: string
  name?: string
  title?: string
  cwd?: string
  branch?: string
  git_state?: 'dirty' | 'clean' | 'non_git' | 'unknown'
  argv?: string[]
  template?: string
  labels?: Record<string, string>
  terminal_state: 'live' | 'finished' | string
  agent_state: 'working' | 'blocked' | 'done' | 'idle' | 'error' | 'no_agent' | 'recovered_shell' | 'finished' | string
  raw_status?: CoreRawStatus
  reported?: boolean
  keep?: boolean
  turn: number
  cols?: number
  rows?: number
  exit_code?: number | null
  signal?: number | null
  reason?: string
  foreground_name?: string
  space_id?: string
  space_label?: string
  space_source?: 'app' | 'herdrem' | string
  tab_id?: string
  tab_label?: string
  created_ms: number
  status_ms?: number | null
  finished_ms?: number | null
  file_host?: string
  capabilities: CoreSessionCapabilities
}

export interface CoreSourceStatus {
  instance_id: string
  core_id?: string
  core_name?: string
  version?: string
  generation?: number
  health: 'ready' | 'connecting' | 'offline' | 'incompatible'
  detail?: string
  machines?: CoreMachineView[]
  can_manage_spaces?: boolean
  can_label?: boolean
}

export interface CoreSpaceTabInfo {
  id: string
  label?: string
}

export interface CoreSpaceInfo {
  instance_id: string
  machine_id: string
  id: string
  label: string
  source?: 'app' | 'herdrem' | string
  cwd?: string
  order?: number
  tabs?: CoreSpaceTabInfo[]
}

export interface CoreSessionsSnapshot {
  type: 'core_sessions'
  sessions: CoreSession[]
  sources: CoreSourceStatus[]
  spaces?: CoreSpaceInfo[]
  rev?: number
  req_id?: string
  created_space_id?: string
}

export interface CoreSessionDetail {
  type: 'core_session_detail'
  session: CoreSession
  rev?: number
  req_id?: string
}

export interface CoreSessionStarted {
  type: 'core_session_started'
  session: CoreSession
  note?: string
  rev?: number
  req_id?: string
}

export interface CoreApprovalOption {
  index: number
  label: string
  full: string
  tone: 'yes' | 'no' | 'neutral' | string
  sticky?: boolean
  action: 'keys' | 'send' | string
}

export interface CoreApprovalPrompt {
  prompt_id: string
  turn: number
  kind: 'numbered' | 'cursor' | 'shortcuts' | 'yn' | string
  options: CoreApprovalOption[]
}

export interface CoreSessionContent {
  type: 'core_session_content'
  session_id: string
  text: string
  how: 'screen' | 'history' | 'stitched' | string
  complete: boolean
  why?: string
  approval?: CoreApprovalPrompt
  req_id?: string
}

export interface CoreSessionAck {
  type: 'core_session_ack'
  op: 'core_session_send' | 'core_session_keys' | 'core_session_approve' | 'core_attach_input' | string
  session_id: string
  started?: boolean | null
  status?: string
  turn: number
  request_id?: string
  req_id?: string
}

export type CoreAttachMode = 'observe' | 'interactive'

export interface CoreAttachOpened {
  type: 'core_attach_opened'
  attach_id: string
  session_id: string
  mode: CoreAttachMode
  cols: number
  rows: number
  resize_notifications: boolean
  automatic_input: boolean
  req_id?: string
}

export interface CoreAttachData {
  type: 'core_attach_data'
  attach_id: string
  session_id: string
  data_b64: string
}

export interface CoreAttachResize {
  type: 'core_attach_resize'
  attach_id: string
  session_id: string
  cols: number
  rows: number
}

export interface CoreAttachClosed {
  type: 'core_attach_closed'
  attach_id: string
  session_id: string
  reason: string
  exit_code?: number | null
  signal?: number | null
  detail?: string
  req_id?: string
}

export interface CoreSessionsListReq {
  type: 'core_sessions_list'
  req_id?: string
}

export interface CoreSessionGetReq {
  type: 'core_session_get'
  session_id: string
  req_id?: string
}

export interface CoreSessionRunReq {
  type: 'core_session_run'
  instance_id?: string
  cwd?: string
  argv?: string[]
  line?: string
  agent?: string
  name?: string
  space_id?: string
  tab_id?: string
  keep?: boolean
  on?: string
  req_id?: string
}

export interface CoreSessionReadReq {
  type: 'core_session_read'
  session_id: string
  lines?: number
  req_id?: string
}

export interface CoreSessionSendReq {
  type: 'core_session_send'
  session_id: string
  text: string
  submit?: boolean
  force?: boolean
  request_id?: string
  req_id?: string
}

export interface CoreSessionKeysReq {
  type: 'core_session_keys'
  session_id: string
  keys: string[]
  request_id?: string
  req_id?: string
}

export interface CoreSessionApproveReq {
  type: 'core_session_approve'
  session_id: string
  prompt_id: string
  option_index: number
  operation_id?: string
  boot_id?: string
  request_id?: string
  req_id?: string
}

export interface CoreSessionMarkReadReq {
  type: 'core_session_mark_read'
  session_id: string
  req_id?: string
}

export interface CoreSessionRemoveReq {
  type: 'core_session_remove'
  session_id: string
  req_id?: string
}

export interface CoreAttachOpenReq {
  type: 'core_attach_open'
  session_id: string
  mode: CoreAttachMode
  cols?: number
  rows?: number
  history?: number
  resumed?: boolean
  req_id?: string
}

export interface CoreAttachCloseReq {
  type: 'core_attach_close'
  attach_id: string
  req_id?: string
}

export interface CoreAttachInputReq {
  type: 'core_attach_input'
  attach_id: string
  data_b64?: string
  text?: string
  paste?: boolean
  submit?: boolean
  automatic?: boolean
  expect_tail?: string
  secret?: boolean
  request_id?: string
  req_id?: string
}

export interface CoreAttachResizeReq {
  type: 'core_attach_resize'
  attach_id: string
  cols: number
  rows: number
}

export interface CoreAttachFocusReq {
  type: 'core_attach_focus'
  attach_id: string
  focused: boolean
}

export interface CoreSpaceCreateReq {
  type: 'core_space_create'
  instance_id?: string
  machine_id?: string
  label: string
  cwd?: string
  req_id?: string
}

export interface CoreSpaceRenameReq {
  type: 'core_space_rename'
  instance_id?: string
  machine_id?: string
  space_id: string
  label: string
  req_id?: string
}

export interface CoreSpaceReorderReq {
  type: 'core_space_reorder'
  instance_id?: string
  machine_id?: string
  space_id: string
  insert_index: number
  req_id?: string
}

export interface CoreSpaceDeleteReq {
  type: 'core_space_delete'
  instance_id?: string
  machine_id?: string
  space_id: string
  req_id?: string
}

export interface CoreSessionMoveSpaceReq {
  type: 'core_session_move_space'
  session_id: string
  space_id: string
  req_id?: string
}

export type ClientMessage =
  | GitStatusReq
  | GitStageReq
  | GitCommitReq
  | GitSyncReq
  | GitDiscardReq
  | HistoryRecord
  | HistoryRemove
  | HistoryClear
  | HistoryFavorite
  | HistoryImport
  | Respond
  | SendText
  | SendKeys
  | ReadPane
  | TodoGet
  | TodoSet
  | MarkPaneRead
  | KindOverrideSet
  | KindOverrideClear
  | FileRead
  | FileList
  | GitDiff
  | GitLog
  | GitLogViewReq
  | GitBlame
  | PrefsGet
  | PrefsSet
  | TunnelCreate
  | TunnelClose
  | TunnelsList
  | PaneCreate
  | SessionRename
  | WorkspaceMove
  | SessionClose
  | WorktreeListReq
  | WorktreeCreateReq
  | WorktreeOpenReq
  | WorktreeRemoveReq
  | CoreSessionsListReq
  | CoreSessionGetReq
  | CoreSessionRunReq
  | CoreSessionReadReq
  | CoreSessionSendReq
  | CoreSessionKeysReq
  | CoreSessionApproveReq
  | CoreSessionMarkReadReq
  | CoreSessionRemoveReq
  | CoreAttachOpenReq
  | CoreAttachCloseReq
  | CoreAttachInputReq
  | CoreAttachResizeReq
  | CoreAttachFocusReq
  | CoreSpaceCreateReq
  | CoreSpaceRenameReq
  | CoreSpaceReorderReq
  | CoreSpaceDeleteReq
  | CoreSessionMoveSpaceReq
