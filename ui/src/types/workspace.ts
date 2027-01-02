export type WorkItemType = 'story' | 'task' | 'subtask' | 'bug' | 'spike' | 'chore'
export type WorkItemStatus =
  | 'backlog'
  | 'ready'
  | 'in_progress'
  | 'in_review'
  | 'in_qa'
  | 'done'
  | 'blocked'
  | 'cancelled'
  | 'new'
  | 'triaged'
  | 'fixed'
  | 'verified'
  | 'closed'
  | 'reopened'

export type Priority = 'low' | 'medium' | 'high' | 'critical'
export type TestStatus = 'not_run' | 'passed' | 'failed' | 'blocked' | 'skipped'
export type MergeStrategy = 'merge' | 'squash' | 'rebase'

export interface MergePolicy {
  require_linked_work_item: boolean
  require_approved_review: boolean
  require_passing_checks: boolean
  required_approvals: number
  allow_self_approval: boolean
  require_codeowners: boolean
  allowed_merge_methods?: MergeStrategy[]
  default_merge_method?: MergeStrategy
  require_branch_up_to_date?: boolean
  delete_branch_on_merge?: boolean
}

// WIP limits are keyed by board column: backlog, ready, in_progress, review,
// qa, done and blocked. A missing or zero entry means no limit. The hard block
// is explicit: when false the board warns but the API accepts the move.
export interface BoardSettings {
  wip_limits: Record<string, number>
  wip_hard_block: boolean
}

export interface ProjectSettings {
  merge_policy: MergePolicy
  board: BoardSettings
  auto_rollback: boolean
  auto_deploy_on_build: boolean
  auto_deploy_environment: string
  require_health_check: boolean
  flaky_window_runs: number
}

export interface WorkspaceProject {
  id: string
  name: string
  description: string
  key_prefix: string
  status: string
  owner_id: string
  repo_name: string
  default_branch: string
  app_name: string
  settings: ProjectSettings
  created_at: string
  updated_at: string
}

export interface Member {
  user_id: string
  username: string
  email: string
  role: string
}

export interface PRD {
  id: string
  project_id: string
  title: string
  version: string
  status: string
  summary: string
  content: string
  owner_id: string | null
  approved_by: string | null
  approved_at: string | null
  created_at: string
  updated_at: string
  revision: number
}

export interface Epic {
  id: string
  project_id: string
  prd_id: string | null
  title: string
  description: string
  status: string
  priority: Priority | string
  owner_id: string | null
  target_release_id: string | null
  start_date: string | null
  due_date: string | null
  created_at: string
  updated_at: string
  revision: number
}

export interface Feature {
  id: string
  project_id: string
  epic_id: string
  title: string
  description: string
  acceptance_criteria: string
  status: string
  priority: Priority | string
  owner_id: string | null
  estimate_points: number | null
  target_release_id: string | null
  created_at: string
  updated_at: string
  revision: number
}

export interface WorkItem {
  id: string
  project_id: string
  item_number: number
  key: string
  feature_id: string | null
  parent_id: string | null
  type: WorkItemType | string
  title: string
  description: string
  acceptance_criteria: string
  status: WorkItemStatus | string
  priority: Priority | string
  severity: string | null
  assignee_id: string | null
  reporter_id: string | null
  estimate_points: number | null
  sprint_id: string | null
  release_id: string | null
  environment_id: string | null
  due_date: string | null
  reproduction_steps: string
  expected_result: string
  actual_result: string
  labels: string[]
  created_at: string
  updated_at: string
  closed_at: string | null
  revision: number
}

export interface Mention {
  user_id: string
  username: string
  display_name: string
}

export interface Comment {
  id: string
  project_id: string
  entity_type: string
  entity_id: string
  author_id: string | null
  author_name: string
  body: string
  mentions: Mention[]
  created_at: string
  updated_at: string
  edited_at: string | null
}

export interface Attachment {
  id: string
  project_id: string
  entity_type: string
  entity_id: string
  filename: string
  mime_type: string
  size_bytes: number
  checksum_sha256: string
  scan_status: 'pending' | 'clean' | 'rejected' | string
  scan_engine: string
  scan_detail?: string
  uploaded_by: string | null
  uploader_name: string
  created_at: string
  download_url: string
}

export interface Watcher {
  user_id: string
  username: string
  display_name: string
  created_at: string
}

export interface LinkedArtifact {
  link_id: string
  link_type: string
  direction: 'inbound' | 'outbound' | string
  artifact_type: string
  artifact_id: string
  artifact_key?: string
  title?: string
  status?: string
}

export interface WorkItemDetail extends WorkItem {
  children: WorkItem[]
  comments: Comment[]
  attachments: Attachment[]
  watchers: Watcher[]
  watching: boolean
  links: LinkedArtifact[]
  activity: ActivityEvent[]
  branches: GitBranch[]
  pull_requests: PullRequest[]
  child_count: number
  comment_count: number
  attachment_count: number
  watcher_count: number
}

export interface Sprint {
  id: string
  project_id: string
  name: string
  goal: string
  status: string
  start_date: string | null
  end_date: string | null
  capacity: number | null
  activated_at: string | null
  completed_at: string | null
  completed_by: string | null
  close_policy: string
  carry_over_count: number
  created_at: string
  updated_at: string
  revision: number
}

export interface SprintCarryItem {
  id: string
  key: string
  title: string
  status: string
  estimate_points: number | null
}

export interface SprintMetrics {
  sprint_id: string
  name: string
  status: string
  time_zone: string
  start_date: string | null
  end_date: string | null
  capacity: number | null
  committed_points: number
  completed_points: number
  remaining_points: number
  completed_items: number
  total_items: number
  remaining_items: number
  velocity_points: number | null
  velocity_sample_size: number
  capacity_used_percent: number | null
  days_total: number
  days_elapsed: number
  days_remaining: number
}

export interface SprintClosePreview {
  sprint_id: string
  sprint_name: string
  status: string
  policy: string
  next_sprint_id: string | null
  next_sprint_name: string
  incomplete_items: SprintCarryItem[]
  incomplete_count: number
  incomplete_points: number
  completed_count: number
  completed_points: number
}

export interface Release {
  id: string
  project_id: string
  name: string
  version: string
  status: string
  planned_at: string | null
  released_at: string | null
  milestone_at: string | null
  frozen_at: string | null
  frozen_by: string | null
  freeze_reason: string
  sign_off_evidence: string
  signed_off_at: string | null
  signed_off_by: string | null
  notes: string
  created_at: string
  updated_at: string
  revision: number
}

export interface ReleaseScopeException {
  id: string
  release_id: string
  entity_type: string
  entity_id: string | null
  reason: string
  created_by: string | null
  created_at: string
}

export interface Environment {
  id: string
  project_id: string
  name: string
  type: string
  url: string
  health_check_url: string
  deploy_strategy: string
  requires_approval: boolean
  required_approvals: number
  approver_roles: string[]
  allow_self_approval: boolean
  position: number
  created_at: string
  updated_at: string
}

export interface FreezeWindow {
  id: string
  project_id: string
  environment_id: string | null
  name: string
  reason: string
  starts_at: string
  ends_at: string
  created_by: string | null
  created_at: string
  updated_at: string
}

export interface PromotionPolicyCheck {
  key: string
  label: string
  passed: boolean
  blocking: boolean
  detail: string
}

export interface PromotionVersionDiff {
  from_version: string
  to_version: string
  from_revision: string
  to_revision: string
  changed: boolean
  release_changed: boolean
  images_added: string[]
  images_removed: string[]
  summary: string
}

export interface PromotionApproval {
  id: string
  project_id: string
  promotion_id: string
  approver_id: string | null
  approver_name: string
  approver_role: string
  decision: string
  comment: string
  created_at: string
}

export interface PromotionFreezeException {
  id: string
  project_id: string
  promotion_id: string
  window_ids: string[]
  reason: string
  granted_by: string | null
  granted_by_name: string
  created_at: string
}

export interface Promotion {
  id: string
  project_id: string
  target_environment_id: string
  source_environment_id: string | null
  source_deployment_id: string | null
  current_deployment_id: string | null
  release_id: string | null
  build_id: string | null
  requested_by: string | null
  requested_by_name: string
  requested_by_role: string
  reason: string
  candidate_version: string
  candidate_revision: string
  current_version: string
  current_revision: string
  version_diff: PromotionVersionDiff
  policy_checks: PromotionPolicyCheck[]
  status: string
  required_approvals: number
  approver_roles: string[]
  allow_self_approval: boolean
  freeze_blocked: boolean
  freeze_window_ids: string[]
  outcome: string
  observed_deployment_id: string | null
  executed_by: string | null
  executed_at: string | null
  completed_at: string | null
  created_at: string
  updated_at: string
  approvals: PromotionApproval[]
  freeze_exception: PromotionFreezeException | null
}

export interface RollbackImpact {
  environment_id: string
  environment_name: string
  environment_type: string
  current_deployment_id: string
  current_version: string
  current_revision: string
  current_status: string
  current_health: string
  target_deployment_id: string
  target_version: string
  target_revision: string
  version_change: string
  release_changed: boolean
  current_release_id: string | null
  target_release_id: string | null
  images_added: string[]
  images_removed: string[]
  summary: string
}

export interface DeploymentRollback {
  id: string
  project_id: string
  environment_id: string
  deployment_id: string
  target_deployment_id: string
  requested_by: string | null
  requested_by_name: string
  reason: string
  impact: RollbackImpact
  status: string
  outcome: string
  observed_deployment_id: string | null
  executed_by: string | null
  executed_at: string
  completed_at: string | null
  created_at: string
  updated_at: string
}

export interface TestStep {
  id: string
  test_case_id: string
  shared_step_id: string | null
  position: number
  action: string
  expected_result: string
  test_data: string
  created_at: string
  updated_at: string
}

export interface TestSharedStep {
  id: string
  project_id: string
  name: string
  action: string
  expected_result: string
  test_data: string
  created_by: string | null
  created_at: string
  updated_at: string
  revision: number
}

export interface TestCaseVersionStep {
  position: number
  action: string
  expected_result: string
  test_data: string
}

export interface TestCaseVersion {
  id: string
  test_case_id: string
  revision: number
  feature_id: string | null
  feature_title: string
  title: string
  description: string
  preconditions: string
  type: string
  priority: Priority | string
  status: string
  automation_ref: string
  owner_id: string | null
  tags: string[]
  changed_by: string | null
  changed_by_name: string
  created_at: string
  steps: TestCaseVersionStep[]
}

export interface TestCaseVersionList {
  test_case_id: string
  total: number
  versions: TestCaseVersion[]
}

export interface TestCase {
  id: string
  project_id: string
  feature_id: string | null
  title: string
  description: string
  preconditions: string
  type: string
  priority: Priority | string
  status: string
  automation_ref: string
  owner_id: string | null
  tags: string[]
  created_at: string
  updated_at: string
  steps: TestStep[]
  revision: number
}

export type TestPlanStatus = 'draft' | 'active' | 'archived'

export interface TestPlan {
  id: string
  project_id: string
  name: string
  description: string
  status: TestPlanStatus | string
  owner_id: string | null
  start_date: string | null
  end_date: string | null
  created_by: string | null
  created_at: string
  updated_at: string
  revision: number
}

export interface TestSuite {
  id: string
  plan_id: string
  name: string
  description: string
  assignee_id: string | null
  position: number
  archived_at: string | null
  created_at: string
  updated_at: string
  revision: number
}

export interface TestSuiteCase {
  suite_id: string
  test_case_id: string
  position: number
  added_by: string | null
  created_at: string
}

export interface TestStepResult {
  id: string
  test_result_id: string
  test_step_id: string | null
  case_revision: number
  position: number
  action: string
  expected_result: string
  test_data: string
  status: TestStatus | string
  actual_result: string
  evidence_url: string
  bug_work_item_id: string | null
  created_at: string
  updated_at: string
}

export interface TestResult {
  id: string
  test_run_id: string
  test_case_id: string
  case_revision: number
  status: TestStatus | string
  executed_by: string | null
  duration_ms: number | null
  actual_result: string
  evidence_url: string
  import_metadata: Record<string, unknown>
  bug_work_item_id: string | null
  started_at: string | null
  completed_at: string | null
  created_at: string
  updated_at: string
  step_results: TestStepResult[]
}

export interface TestRun {
  id: string
  project_id: string
  release_id: string | null
  sprint_id: string | null
  environment_id: string | null
  build_id: string | null
  plan_id: string | null
  suite_id: string | null
  plan_name: string
  suite_name: string
  name: string
  status: string
  executed_by: string | null
  started_at: string | null
  completed_at: string | null
  import_source: string
  import_ref: string
  import_run_id: string
  import_commit: string
  metadata: Record<string, unknown>
  created_at: string
  updated_at: string
  results: TestResult[]
  revision: number
}

export type TestRunOutcome = 'passed' | 'failed' | 'incomplete'

export interface BugDuplicate {
  id: string
  key: string
  title: string
  status: string
  match_on: 'title' | 'test_result' | string
}

export interface BugCreateInput {
  title?: string
  description?: string
  severity?: string | null
  priority?: string
  assignee_id?: string | null
  reproduction_steps?: string
  expected_result?: string
  actual_result?: string
  step_result_id?: string | null
  force?: boolean
}

export interface BugArtifactLink {
  source_type: string
  source_id: string
  target_type: string
  target_id: string
  link_type: string
}

export interface BugCreateResult {
  id: string
  key: string
  revision: number
  step_result_id?: string | null
  links: BugArtifactLink[]
}

export type BulkBugItemStatus = 'created' | 'duplicate' | 'skipped' | 'failed'

export interface BulkBugItem {
  result_id: string
  status: BulkBugItemStatus | string
  reason?: string
  bug_id?: string
  key?: string
  step_result_id?: string
  duplicates?: BugDuplicate[]
}

export interface BulkBugResult {
  run_id: string
  requested: number
  created: number
  duplicates: number
  skipped: number
  failed: number
  items: BulkBugItem[]
}

export interface TestRunFinishResult {
  id: string
  status: string
  outcome: TestRunOutcome | string
  total: number
  passed: number
  failed: number
  blocked: number
  skipped: number
  not_run: number
  completed_at: string | null
  already_completed: boolean
}

export interface TestStepEvidence {
  id: string
  test_step_result_id: string
  filename: string
  mime_type: string
  size_bytes: number
  checksum_sha256: string
  scan_status: string
  scan_engine: string
  scan_detail?: string
  uploaded_by: string | null
  evidence_url: string
  created_at: string
}

export interface GitRepository {
  id: string
  project_id: string
  provider: string
  name: string
  url: string
  default_branch: string
  default_branch_sha: string
  default_branch_protected: boolean
  external_id: string
  provider_repo_id: number | null
  provider_full_name: string
  sync_status: 'never' | 'ok' | 'missing' | 'renamed' | 'error' | string
  last_sync_attempt_at: string | null
  last_synced_at: string | null
  last_sync_error: string
  provider_updated_at: string | null
  webhook_token: string
  webhook_url: string
  created_at: string
  updated_at: string
}

export interface GitBranch {
  id: string
  repository_id: string
  work_item_id: string | null
  name: string
  head_commit_sha: string
  commit_message: string
  protected: boolean
  status: string
  created_by: string | null
  created_at: string
  updated_at: string
  merged_at: string | null
}

export interface GitCommit {
  id: string
  repository_id: string
  sha: string
  branch_name: string
  message: string
  author_name: string
  author_email: string
  committed_at: string
  created_at: string
}

export interface GitTag {
  id: string
  repository_id: string
  name: string
  commit_sha: string
  message: string
  tagger_name: string
  tagger_email: string
  tagged_at: string | null
  created_at: string
  updated_at: string
}

export interface RepositoryTreeEntry {
  type: 'file' | 'dir' | 'symlink' | 'submodule' | string
  name: string
  path: string
  sha: string
  size: number
}

export interface RepositoryTreeResponse {
  ref: string
  path: string
  entries: RepositoryTreeEntry[]
  total: number
  offset: number
  limit: number
  has_more: boolean
}

export interface RepositoryFile {
  type: string
  name: string
  path: string
  sha: string
  size: number
  content: string
  encoding: string
  binary: boolean
  truncated: boolean
  too_large: boolean
  last_commit_sha?: string
  last_commit_message?: string
  last_author_date?: string | null
}

export interface RepositoryBlameLine {
  line: number
  sha: string
  message: string
  author_name: string
  author_email: string
  committed_at: string
}

export interface RepositoryBlameResponse {
  ref: string
  path: string
  sha: string
  lines: RepositoryBlameLine[]
  partial: boolean
}

export interface RepositoryCommit {
  sha: string
  message: string
  author_name: string
  author_email: string
  committed_at: string
}

export interface RepositoryBranch {
  name: string
  commit_sha: string
  commit_message: string
  protected: boolean
  updated_at: string
}

export interface RepositoryListResponse {
  repositories: GitRepository[]
  page: number
  limit: number
  has_more: boolean
}

export interface RepositoryCommitPage {
  ref: string
  path?: string
  commits: RepositoryCommit[]
  page: number
  limit: number
  has_more: boolean
  source: 'provider' | 'cache' | string
}

export interface RepositoryBranchPage {
  branches: RepositoryBranch[]
  page: number
  limit: number
  has_more: boolean
  source: 'provider' | 'cache' | string
}

export interface RepositoryTagPage {
  tags: GitTag[]
  page: number
  limit: number
  has_more: boolean
  source: 'cache' | string
}

export interface CodeSearchIndexStatus {
  repository_id: string
  branch: string
  commit_sha: string
  status: 'ready' | 'empty' | 'error' | 'not_indexed' | string
  file_count: number
  line_count: number
  byte_count: number
  skipped_count: number
  truncated: boolean
  stale: boolean
  indexed_at?: string | null
  last_attempt_at?: string | null
  last_error: string
}

export interface CodeSearchResult {
  repository_id: string
  repository_name: string
  branch: string
  path: string
  line: number
  language: string
  snippet: string
  commit_sha: string
  match_kind: 'path' | 'content' | 'both' | string
}

export interface CodeSearchResponse {
  query: string
  results: CodeSearchResult[]
  page: number
  limit: number
  has_more: boolean
  repository_id?: string
  status?: CodeSearchIndexStatus
}

export interface CodeSearchQuery {
  q?: string
  repository_id?: string
  branch?: string
  path?: string
  language?: string
  page?: number
  limit?: number
}

export interface RepositorySyncResult {
  repository_id: string
  project_id: string
  name: string
  provider: string
  provider_repo_id: number | null
  provider_full_name: string
  default_branch: string
  default_branch_sha: string
  default_branch_protected: boolean
  sync_status: 'never' | 'ok' | 'missing' | 'renamed' | 'error' | string
  last_sync_attempt_at: string | null
  last_synced_at: string | null
  last_sync_error: string
  branch_count: number
  tag_count: number
  commit_count: number
}

export interface PullRequestLabel {
  id: number
  name: string
  color: string
  description: string
}

export interface PullRequestFile {
  filename: string
  previous_filename?: string
  status: string
  additions: number
  deletions: number
  changes: number
  patch: string
  binary?: boolean
}

export interface PullRequest {
  id: string
  repository_id: string
  work_item_id: string | null
  number: number
  title: string
  description: string
  source_branch_id: string | null
  target_branch: string
  author: string
  author_id?: string | null
  status: string
  review_status: string
  merge_commit_sha: string
  labels?: PullRequestLabel[]
  requested_reviewers?: string[]
  requested_reviewer_teams?: string[]
  head_sha?: string
  base_sha?: string
  source_branch?: string
  html_url?: string
  additions?: number
  deletions?: number
  changed_files?: number
  comments_count?: number
  draft?: boolean
  mergeable?: boolean
  closed_at?: string | null
  merged_by?: string
  created_at: string
  updated_at: string
  merged_at: string | null
}

export interface PullRequestFilters {
  state: string
  author: string
  reviewer: string
  label: string
}

export interface PullRequestListResponse {
  pull_requests: PullRequest[]
  page: number
  limit: number
  has_more: boolean
  source: 'provider' | 'cache' | string
  warnings: string[]
  available_labels: PullRequestLabel[]
  filters: PullRequestFilters
}

export interface PullRequestTimelineEvent {
  id: string
  type: string
  actor: string
  actor_name: string
  body: string
  created_at: string
  updated_at?: string
  commit_sha?: string
  path?: string
  line?: number
  diff_hunk?: string
  review_id?: number
  review_state?: string
  review_comment_count?: number
  label?: string
  label_color?: string
  old_title?: string
  new_title?: string
  old_ref?: string
  new_ref?: string
  assignee?: string
  assignee_team?: string
  removed_assignee?: boolean
  ref_issue_number?: number
  ref_issue_title?: string
  ref_action?: string
  html_url?: string
}

export interface PullRequestReview {
  id: string
  pull_request_id: string
  reviewer_id?: string | null
  reviewer: string
  reviewer_name: string
  provider: 'spm' | 'gitea' | string
  provider_id?: number | null
  state: 'approved' | 'changes_requested' | 'commented' | 'dismissed' | string
  body: string
  commit_sha: string
  stale: boolean
  dismissed_by?: string | null
  dismissed_at?: string | null
  dismissal_reason: string
  submitted_at: string
  created_at: string
  updated_at: string
}

export interface PullRequestReviewComment {
  id: string
  thread_id: string
  pull_request_id: string
  review_id?: string | null
  author_id?: string | null
  author: string
  author_name: string
  body: string
  suggestion?: string
  created_at: string
  updated_at: string
}

export interface PullRequestReviewThread {
  id: string
  pull_request_id: string
  path: string
  line: number
  commit_sha: string
  resolved: boolean
  stale?: boolean
  resolved_by?: string | null
  resolved_at?: string | null
  created_by?: string | null
  created_at: string
  updated_at: string
  comments: PullRequestReviewComment[]
}

export interface ReviewTeam {
  id: string
  project_id: string
  name: string
  slug: string
  description: string
  members: string[]
  created_by?: string | null
  created_at: string
  updated_at: string
}

export interface ReviewTeamInput {
  name: string
  slug?: string
  description?: string
  members?: string[]
}

export interface ReviewTeamListResponse {
  teams: ReviewTeam[]
  count: number
}

export interface PullRequestReviewAssignment {
  id: string
  pull_request_id: string
  reviewer_id?: string | null
  reviewer: string
  reviewer_name: string
  team_id?: string | null
  team_name: string
  assigned_by?: string | null
  created_at: string
}

export interface ReviewQueueItem extends PullRequest {
  my_review_state: string
  my_review_stale: boolean
}

export interface ReviewQueueResponse {
  items: ReviewQueueItem[]
  count: number
}

export interface ReviewerAssignmentInput {
  reviewers?: string[]
  teams?: string[]
}

export interface ReviewerAssignmentResponse {
  pull_request: PullRequest
  assignments: PullRequestReviewAssignment[]
}

export interface CodeOwnerRequirement {
  pattern: string
  paths: string[]
  owners: string[]
  approved_by: string[]
  satisfied: boolean
}

export interface PullRequestMergeBox {
  blocked: boolean
  reasons: string[]
  required_approvals: number
  allow_self_approval: boolean
  approval_count: number
  approvals: string[]
  stale_approvals: string[]
  changes_requested_by: string[]
  linked_work_item: boolean
  required_checks_known: boolean
  required_checks: string[]
  failing_checks: string[]
  pending_checks: string[]
  require_codeowners?: boolean
  codeowners_loaded?: boolean
  codeowners_source?: string
  codeowners_requirements?: CodeOwnerRequirement[]
  allowed_merge_methods?: MergeStrategy[]
  default_merge_method?: MergeStrategy
  require_branch_up_to_date?: boolean
  delete_branch_on_merge?: boolean
  target_branch?: string
  mergeable_known?: boolean
  mergeable?: boolean
  has_conflicts?: boolean
  branch_up_to_date_known?: boolean
  branch_up_to_date?: boolean
  branch_behind_by?: number
}

export interface PullRequestDetailResponse {
  pull_request: PullRequest
  timeline: PullRequestTimelineEvent[]
  available_labels: PullRequestLabel[]
  warnings: string[]
  source: 'provider' | 'cache' | string
  reviews?: PullRequestReview[]
  review_threads?: PullRequestReviewThread[]
  merge_box?: PullRequestMergeBox
}

export interface PullRequestCommit {
  sha: string
  message: string
  author_name: string
  author_email: string
  author_login: string
  committed_at: string
  html_url: string
  files_count: number
  additions: number
  deletions: number
}

export interface PullRequestCommitsResponse {
  number: number
  commits: PullRequestCommit[]
  page: number
  limit: number
  has_more: boolean
}

export interface PullRequestCheckStep {
  number: number
  name: string
  status: string
  conclusion: string
  duration_ms: number
}

export interface PullRequestCheck {
  id: string
  kind: 'job' | 'run' | 'status' | 'required' | string
  name: string
  context: string
  workflow: string
  job_name: string
  event: string
  status: string
  conclusion: string
  required: boolean
  required_known: boolean
  duration_ms: number
  failure_reason: string
  description: string
  logs_url: string
  provider_url: string
  commit_sha: string
  build_id?: string
  job_id?: string
  external_id?: string
  attempt?: number
  started_at: string | null
  completed_at: string | null
  steps: PullRequestCheckStep[]
}

export interface PullRequestChecksResponse {
  pull_request_id: string
  number: number
  head_sha: string
  base_branch: string
  checks: PullRequestCheck[]
  required_contexts: string[]
  required_known: boolean
  warnings: string[]
  source: 'provider' | 'local' | string
}

export interface PullRequestFileListResponse {
  number: number
  files: PullRequestFile[]
  page: number
  limit: number
  has_more: boolean
  patch_limited: boolean
  warnings: string[]
}

export interface Build {
  id: string
  project_id: string
  repository_id: string | null
  commit_sha: string
  branch: string
  provider: string
  external_id: string
  number: string
  status: string
  logs_url: string
  metadata: Record<string, unknown>
  triggered_by: string | null
  started_at: string | null
  completed_at: string | null
  created_at: string
  updated_at: string
  pull_request_id: string | null
  work_item_id: string | null
  attempt: number
  trigger_event: string
  trigger_actor: string
  duration_ms: number
  last_seen_at: string | null
  evidence_synced_at: string | null
  jobs: BuildJob[]
  artifacts: BuildArtifact[]
}

export interface BuildJob {
  id: string
  build_id: string
  external_id: string
  name: string
  status: string
  conclusion: string
  runner_name: string
  head_sha: string
  logs_url: string
  started_at: string | null
  completed_at: string | null
  duration_ms: number
  steps: BuildStep[]
}

export interface BuildStep {
  id: string
  job_id: string
  number: number
  name: string
  status: string
  conclusion: string
  started_at: string | null
  completed_at: string | null
  duration_ms: number
}

export interface BuildArtifact {
  id: string
  build_id: string
  external_id: string
  name: string
  size_bytes: number
  download_url: string
  expired: boolean
  expires_at: string | null
  created_at: string
  updated_at: string
}

export interface DeploymentSync {
  id: string
  deployment_id: string
  app_name: string
  sync_status: string
  health_status: string
  revision: string
  target_revision: string
  source_repo_url: string
  source_path: string
  images: string[]
  details: Record<string, unknown>
  observed_via: string
  observed_at: string
  created_at: string
}

export interface Deployment {
  id: string
  project_id: string
  environment_id: string
  build_id: string | null
  release_id: string | null
  status: string
  health_status: string
  sync_status: string
  version: string
  argo_app: string
  argo_revision: string
  target_revision: string
  source_repo_url: string
  source_path: string
  images: string[]
  metadata: Record<string, unknown>
  deployed_by: string | null
  previous_deployment_id: string | null
  rollback_of_id: string | null
  last_observed_at: string | null
  observed_via: string
  started_at: string | null
  completed_at: string | null
  created_at: string
  updated_at: string
  syncs: DeploymentSync[]
}

export interface HealthCheck {
  id: string
  deployment_id: string
  url: string
  status: string
  http_status: number | null
  latency_ms: number | null
  details: Record<string, unknown>
  checked_at: string
  created_at: string
}

export interface ArtifactLink {
  id: string
  project_id: string
  source_type: string
  source_id: string
  target_type: string
  target_id: string
  link_type: string
  created_by: string | null
  created_at: string
}

export interface ActivityEvent {
  id: string
  project_id: string
  actor_id: string | null
  entity_type: string
  entity_id: string | null
  action: string
  summary: string
  metadata: Record<string, unknown>
  created_at: string
}

export interface TestTrendPoint {
  run_id: string
  name: string
  date: string
  total: number
  passed: number
  failed: number
  pass_rate: number
}

export interface WorkspaceMetrics {
  prd_count: number
  epic_count: number
  feature_count: number
  work_item_count: number
  open_bug_count: number
  test_case_count: number
  test_run_count: number
  pass_rate: number
  coverage_percent: number
  deployment_count: number
  healthy_deployments: number
  degraded_deployments: number
  drifted_deployments: number
  unlinked_features: number
  untested_features: number
  flaky_test_count: number
  cycle_time_hours: number
  delivery_confidence: number
  test_trend: TestTrendPoint[]
}

export interface ReportGate {
  key: string
  label: string
  status: 'pass' | 'warn' | 'fail'
  detail: string
}

export interface ReleaseReadiness {
  release_id: string
  name: string
  version: string
  status: string
  ready: boolean
  score: number
  gates: ReportGate[]
}

export interface DoraWindow {
  from: string
  to: string
  days: number
  timezone: string
}

export interface DoraDeploymentEvidence {
  id: string
  environment_id: string
  environment_name: string
  build_id: string | null
  commit_sha: string
  status: string
  completed_at: string
  failed: boolean
  rollback: boolean
  change_start: string | null
  lead_time_seconds: number | null
}

export interface DoraMetrics {
  generated_at: string
  window: DoraWindow
  deployment_frequency: {
    successful_deployments: number
    per_day: number
    per_week: number
  }
  lead_time: {
    samples: number
    excluded: number
    median_seconds: number | null
    median_hours: number | null
  }
  change_failure_rate: {
    total_deployments: number
    failed_deployments: number
    rate: number | null
    unresolved_failures: number
  }
  mttr: {
    incidents: number
    resolved_incidents: number
    unresolved_incidents: number
    median_seconds: number | null
    median_hours: number | null
  }
  deployments: DoraDeploymentEvidence[]
}

export interface CoverageRow {
  feature_id: string
  feature: string
  epic: string
  prd: string
  test_cases: number
  passed: number
  failed: number
  pass_rate: number
  open_bugs: number
  delivery_gaps: number
}

export interface ProjectReport {
  generated_at: string
  metrics: WorkspaceMetrics
  coverage: CoverageRow[]
  releases: ReleaseReadiness[]
}

export type LabelColor = 'slate' | 'blue' | 'green' | 'amber' | 'red' | 'purple' | 'pink' | 'teal'

export interface ProjectLabel {
  id: string
  project_id: string
  name: string
  color: LabelColor | string
  created_by: string | null
  created_at: string
  updated_at: string
}

export type CustomFieldType = 'text' | 'number' | 'select' | 'date' | 'user'

export interface CustomFieldOption {
  value: string
  label: string
  color?: string
}

export interface CustomField {
  id: string
  project_id: string
  key: string
  name: string
  type: CustomFieldType | string
  description: string
  options: CustomFieldOption[]
  config: Record<string, unknown>
  required: boolean
  position: number
  archived_at: string | null
  created_by: string | null
  created_at: string
  updated_at: string
}

export interface CustomFieldValue {
  id: string
  project_id: string
  field_id: string
  entity_type: string
  entity_id: string
  value: string | number | null
  updated_at: string
}

export type SavedFilterScope = 'planning' | 'board' | 'test'
export type SavedFilterVisibility = 'private' | 'shared'
export type Swimlane = 'none' | 'assignee' | 'priority' | 'type'

export interface SavedFilter {
  id: string
  project_id: string
  name: string
  scope: SavedFilterScope | string
  visibility: SavedFilterVisibility | string
  owner_id: string
  filters: Record<string, unknown>
  sort: Record<string, unknown>
  columns: string[]
  swimlane: Swimlane | string
  pinned: boolean
  is_default: boolean
  created_at: string
  updated_at: string
  revision: number
}

export interface Workspace {
  project: WorkspaceProject
  members: Member[]
  prds: PRD[]
  epics: Epic[]
  features: Feature[]
  work_items: WorkItem[]
  labels: ProjectLabel[]
  custom_fields: CustomField[]
  custom_field_values: CustomFieldValue[]
  saved_filters: SavedFilter[]
  sprints: Sprint[]
  releases: Release[]
  environments: Environment[]
  freeze_windows: FreezeWindow[]
  promotions: Promotion[]
  deployment_rollbacks: DeploymentRollback[]
  test_cases: TestCase[]
  test_plans: TestPlan[]
  test_suites: TestSuite[]
  test_suite_cases: TestSuiteCase[]
  test_shared_steps: TestSharedStep[]
  test_runs: TestRun[]
  test_results: TestResult[]
  test_step_results: TestStepResult[]
  repositories: GitRepository[]
  branches: GitBranch[]
  commits: GitCommit[]
  tags: GitTag[]
  pull_requests: PullRequest[]
  builds: Build[]
  deployments: Deployment[]
  health_checks: HealthCheck[]
  links: ArtifactLink[]
  activity: ActivityEvent[]
  metrics: WorkspaceMetrics
  revision: number
}

export interface TraceabilityFeature {
  feature_id: string
  feature_title: string
  epic_id: string
  prd_id: string | null
  stories: number
  tasks: number
  test_case_ids: string[]
  latest_test_run_id: string | null
  test_cases: number
  last_run_status: string
  open_bugs: number
  branch_ids: string[]
  branch_count: number
  pull_request_ids: string[]
  pr_count: number
  build_ids: string[]
  build_count: number
  deployment_ids: string[]
  deployments: number
  health_status: string
  gaps: string[]
}

export interface TraceabilityResponse {
  features: TraceabilityFeature[]
  gaps: string[]
}

export interface TestImportUnmatched {
  suite: string
  classname: string
  name: string
  automation_ref: string
  identity: string
  status: string
  reason: string
}

export interface TestImportResult {
  id: string
  duplicate: boolean
  total: number
  matched: number
  created: number
  unmatched: number
  run_status: string
  unmatched_tests: TestImportUnmatched[]
}

export interface TestCoverageException {
  id: string
  project_id: string
  feature_id: string
  reason: string
  created_by: string | null
  created_at: string
  updated_at: string
}

export interface TestCoverageEvidence {
  test_case_id: string
  test_case_title: string
  automation_ref: string
  test_run_id: string | null
  test_run_name: string
  test_result_id: string | null
  status: string
  completed_at: string | null
  evidence_url: string
  internal_url: string
}

export interface TestCoverageFeature {
  feature_id: string
  feature_title: string
  epic_id: string
  prd_id: string | null
  status: 'covered' | 'partial' | 'gap' | 'not_applicable' | string
  reason: string
  total_cases: number
  passed_cases: number
  failed_cases: number
  not_run_cases: number
  evidence: TestCoverageEvidence[]
  exception: TestCoverageException | null
}

export interface TestCoverageGap {
  feature_id: string
  feature_title: string
  test_case_id: string | null
  test_case_title: string
  status: string
  reason: string
  test_run_id: string | null
  test_result_id: string | null
  evidence_url: string
  internal_url: string
}

export interface FlakyHistoryEntry {
  test_run_id: string
  test_result_id: string
  test_run_name: string
  status: string
  completed_at: string | null
  evidence_url: string
  internal_url: string
}

export interface FlakyTestDetail {
  test_case_id: string
  test_case_title: string
  feature_id: string | null
  window_runs: number
  sample_size: number
  passed: number
  failed: number
  history: FlakyHistoryEntry[]
}

export interface TestCoverageSummary {
  total: number
  covered: number
  partial: number
  gap: number
  not_applicable: number
}

export interface TestCoverageResponse {
  generated_at: string
  flaky_window_runs: number
  summary: TestCoverageSummary
  features: TestCoverageFeature[]
  gaps: TestCoverageGap[]
  flaky_tests: FlakyTestDetail[]
}
