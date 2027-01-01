package migrate

import (
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var revisionedPlanningTables = []string{
	"prds",
	"epics",
	"features",
	"work_items",
	"test_cases",
	"test_runs",
	"sprints",
	"releases",
}

func migrationNames(t *testing.T) []string {
	t.Helper()
	entries, err := fs.ReadDir(migrationFS, "sql")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	body, err := migrationFS.ReadFile("sql/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(body)
}

func TestEmbeddedMigrationsAreUniqueAndOrdered(t *testing.T) {
	names := migrationNames(t)
	if len(names) == 0 {
		t.Fatal("no embedded migrations found")
	}
	if names[len(names)-1] != "035_test_automation_ingest.sql" {
		t.Fatalf("latest migration = %q, want 035_test_automation_ingest.sql", names[len(names)-1])
	}

	seenVersions := map[string]string{}
	for _, name := range names {
		version := strings.SplitN(name, "_", 2)[0]
		if len(version) != 3 {
			t.Errorf("migration %q does not start with a three digit version", name)
			continue
		}
		if previous, ok := seenVersions[version]; ok {
			t.Errorf("migrations %q and %q share version %s", previous, name, version)
		}
		seenVersions[version] = name
	}
}

func TestArgoReconciliationMigrationAddsEvidence(t *testing.T) {
	body := readMigration(t, "027_argo_reconciliation.sql")
	for _, fragment := range []string{
		"sync_status VARCHAR(20) NOT NULL DEFAULT 'unknown'",
		"target_revision VARCHAR(255) NOT NULL DEFAULT ''",
		"source_repo_url VARCHAR(2048) NOT NULL DEFAULT ''",
		"source_path VARCHAR(1024) NOT NULL DEFAULT ''",
		"images JSONB NOT NULL DEFAULT '[]'::jsonb",
		"last_observed_at TIMESTAMPTZ",
		"observed_via VARCHAR(32) NOT NULL DEFAULT ''",
		"CREATE TABLE IF NOT EXISTS deployment_syncs",
		"observed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()",
		"CREATE INDEX IF NOT EXISTS deployment_syncs_deployment_idx",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("027 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/027_argo_reconciliation.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	for _, fragment := range []string{
		"DROP TABLE IF EXISTS deployment_syncs",
		"DROP COLUMN IF EXISTS sync_status",
		"DROP COLUMN IF EXISTS observed_via",
	} {
		if !strings.Contains(string(rollback), fragment) {
			t.Errorf("027 rollback is missing %q", fragment)
		}
	}
}

func TestRepositorySyncMigrationAddsInventoryState(t *testing.T) {
	body := readMigration(t, "028_repository_sync.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS provider_repo_id BIGINT",
		"ADD COLUMN IF NOT EXISTS default_branch_protected BOOLEAN NOT NULL DEFAULT FALSE",
		"sync_status VARCHAR(20) NOT NULL DEFAULT 'never'",
		"CHECK (sync_status IN ('never', 'ok', 'missing', 'renamed', 'error'))",
		"ADD COLUMN IF NOT EXISTS last_synced_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS last_sync_error TEXT NOT NULL DEFAULT ''",
		"CREATE TABLE IF NOT EXISTS git_tags",
		"CREATE INDEX IF NOT EXISTS git_tags_repository_idx",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("028 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/028_repository_sync.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	for _, fragment := range []string{
		"DROP TABLE IF EXISTS git_tags",
		"DROP COLUMN IF EXISTS sync_status",
		"DROP COLUMN IF EXISTS protected",
	} {
		if !strings.Contains(string(rollback), fragment) {
			t.Errorf("028 rollback is missing %q", fragment)
		}
	}
}

func TestPullRequestProjectionMigrationAddsProviderColumns(t *testing.T) {
	body := readMigration(t, "029_pull_request_projection.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS labels JSONB NOT NULL DEFAULT '[]'::jsonb",
		"ADD COLUMN IF NOT EXISTS requested_reviewers JSONB NOT NULL DEFAULT '[]'::jsonb",
		"ADD COLUMN IF NOT EXISTS head_sha VARCHAR(64) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS base_sha VARCHAR(64) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS source_branch VARCHAR(255) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS html_url VARCHAR(2048) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS additions INTEGER NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS deletions INTEGER NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS changed_files INTEGER NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS comments_count INTEGER NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS draft BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS mergeable BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS closed_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS merged_by VARCHAR(255) NOT NULL DEFAULT ''",
		"CREATE INDEX IF NOT EXISTS pull_requests_repository_state_idx",
		"CREATE INDEX IF NOT EXISTS pull_requests_repository_author_idx",
		"CREATE INDEX IF NOT EXISTS pull_requests_repository_head_sha_idx",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("029 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/029_pull_request_projection.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	for _, fragment := range []string{
		"DROP INDEX IF EXISTS pull_requests_repository_state_idx",
		"DROP COLUMN IF EXISTS labels",
		"DROP COLUMN IF EXISTS requested_reviewers",
		"DROP COLUMN IF EXISTS head_sha",
		"DROP COLUMN IF EXISTS closed_at",
	} {
		if !strings.Contains(string(rollback), fragment) {
			t.Errorf("029 rollback is missing %q", fragment)
		}
	}
}

func TestPullRequestReviewsMigrationAddsIdentityAndThreadTables(t *testing.T) {
	body := readMigration(t, "030_pr_reviews.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS author_id UUID REFERENCES users(id) ON DELETE SET NULL",
		"CREATE INDEX IF NOT EXISTS pull_requests_author_id_idx",
		"CREATE TABLE IF NOT EXISTS pr_reviews",
		"reviewer_id      UUID REFERENCES users(id) ON DELETE SET NULL",
		"commit_sha       VARCHAR(64) NOT NULL DEFAULT ''",
		"dismissed_by     UUID REFERENCES users(id) ON DELETE SET NULL",
		"CREATE INDEX IF NOT EXISTS pr_reviews_pull_request_idx",
		"CREATE INDEX IF NOT EXISTS pr_reviews_reviewer_idx",
		"CREATE INDEX IF NOT EXISTS pr_reviews_dismissed_by_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS pr_reviews_provider_unique",
		"CREATE TABLE IF NOT EXISTS pr_review_threads",
		"CREATE INDEX IF NOT EXISTS pr_review_threads_pull_request_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_threads_resolved_by_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_threads_created_by_idx",
		"CREATE TABLE IF NOT EXISTS pr_review_comments",
		"CREATE INDEX IF NOT EXISTS pr_review_comments_thread_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_comments_pull_request_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_comments_review_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_comments_author_idx",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("030 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/030_pr_reviews.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	for _, fragment := range []string{
		"DROP TABLE IF EXISTS pr_review_comments",
		"DROP TABLE IF EXISTS pr_review_threads",
		"DROP TABLE IF EXISTS pr_reviews",
		"DROP INDEX IF EXISTS pull_requests_author_id_idx",
		"DROP COLUMN IF EXISTS author_id",
	} {
		if !strings.Contains(string(rollback), fragment) {
			t.Errorf("030 rollback is missing %q", fragment)
		}
	}
}

func TestCodeSearchMigrationAddsBoundedIndexTables(t *testing.T) {
	body := readMigration(t, "031_code_search.sql")
	for _, fragment := range []string{
		"CREATE EXTENSION IF NOT EXISTS pg_trgm",
		"CREATE TABLE IF NOT EXISTS code_search_indexes",
		"repository_id    UUID NOT NULL REFERENCES git_repositories(id) ON DELETE CASCADE",
		"CHECK (status IN ('ready', 'empty', 'error'))",
		"commit_sha       VARCHAR(64) NOT NULL DEFAULT ''",
		"indexed_at       TIMESTAMPTZ",
		"last_error       TEXT NOT NULL DEFAULT ''",
		"CREATE INDEX IF NOT EXISTS code_search_indexes_project_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS code_search_indexes_repository_branch_idx",
		"CREATE TABLE IF NOT EXISTS code_search_documents",
		"index_id    UUID NOT NULL REFERENCES code_search_indexes(id) ON DELETE CASCADE",
		"CREATE INDEX IF NOT EXISTS code_search_documents_index_idx",
		"CREATE INDEX IF NOT EXISTS code_search_documents_path_trgm_idx",
		"ON code_search_documents USING GIN (path gin_trgm_ops)",
		"CREATE INDEX IF NOT EXISTS code_search_documents_content_trgm_idx",
		"ON code_search_documents USING GIN (content gin_trgm_ops)",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("031 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/031_code_search.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	for _, fragment := range []string{
		"DROP INDEX IF EXISTS code_search_documents_content_trgm_idx",
		"DROP INDEX IF EXISTS code_search_documents_path_trgm_idx",
		"DROP INDEX IF EXISTS code_search_documents_index_idx",
		"DROP TABLE IF EXISTS code_search_documents",
		"DROP INDEX IF EXISTS code_search_indexes_repository_branch_idx",
		"DROP INDEX IF EXISTS code_search_indexes_project_idx",
		"DROP TABLE IF EXISTS code_search_indexes",
	} {
		if !strings.Contains(string(rollback), fragment) {
			t.Errorf("031 rollback is missing %q", fragment)
		}
	}
}

func TestReviewWorkflowMigrationAddsTeamsAssignmentsAndSuggestions(t *testing.T) {
	body := readMigration(t, "032_review_workflow.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS requested_reviewer_teams JSONB NOT NULL DEFAULT '[]'::jsonb",
		"ADD COLUMN IF NOT EXISTS suggestion TEXT NOT NULL DEFAULT ''",
		"CREATE TABLE IF NOT EXISTS review_teams",
		"project_id  UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE",
		"UNIQUE (project_id, slug)",
		"CREATE INDEX IF NOT EXISTS review_teams_project_idx",
		"CREATE INDEX IF NOT EXISTS review_teams_created_by_idx",
		"CREATE TABLE IF NOT EXISTS review_team_members",
		"team_id    UUID NOT NULL REFERENCES review_teams(id) ON DELETE CASCADE",
		"user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE",
		"added_by   UUID REFERENCES users(id) ON DELETE SET NULL",
		"PRIMARY KEY (team_id, user_id)",
		"CREATE INDEX IF NOT EXISTS review_team_members_user_idx",
		"CREATE INDEX IF NOT EXISTS review_team_members_added_by_idx",
		"CREATE TABLE IF NOT EXISTS pr_review_assignments",
		"pull_request_id UUID NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE",
		"reviewer_id     UUID REFERENCES users(id) ON DELETE SET NULL",
		"team_id         UUID REFERENCES review_teams(id) ON DELETE SET NULL",
		"assigned_by     UUID REFERENCES users(id) ON DELETE SET NULL",
		"CREATE INDEX IF NOT EXISTS pr_review_assignments_pull_request_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_assignments_reviewer_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_assignments_team_idx",
		"CREATE INDEX IF NOT EXISTS pr_review_assignments_assigned_by_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS pr_review_assignments_user_unique",
		"WHERE team_name = ''",
		"CREATE UNIQUE INDEX IF NOT EXISTS pr_review_assignments_team_unique",
		"WHERE team_name <> ''",
		"jsonb_array_elements_text",
		"ON CONFLICT DO NOTHING",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("032 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/032_review_workflow.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	rb := string(rollback)
	for _, table := range []string{"pr_review_assignments", "review_team_members", "review_teams"} {
		if !strings.Contains(rb, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("032 rollback does not drop %s", table)
		}
	}
	for _, column := range []struct{ table, name string }{
		{"pr_review_comments", "suggestion"},
		{"pull_requests", "requested_reviewer_teams"},
	} {
		if !strings.Contains(rb, "ALTER TABLE "+column.table) || !strings.Contains(rb, "DROP COLUMN IF EXISTS "+column.name+";") {
			t.Errorf("032 rollback does not drop %s.%s", column.table, column.name)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(body, -1)
	if len(names) == 0 {
		t.Fatal("032 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(rb, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("032 rollback does not drop index %s", match[1])
		}
	}
}

func TestDeliveryPromotionRollbackMigrationIsComplete(t *testing.T) {
	body := readMigration(t, "033_delivery_promotion_rollback.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS required_approvals INTEGER NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS approver_roles JSONB NOT NULL DEFAULT '[\"owner\",\"maintainer\"]'::jsonb",
		"ADD COLUMN IF NOT EXISTS allow_self_approval BOOLEAN NOT NULL DEFAULT FALSE",
		"SET required_approvals = 1",
		"CREATE TABLE IF NOT EXISTS deployment_freeze_windows",
		"CREATE TABLE IF NOT EXISTS delivery_promotions",
		"CREATE TABLE IF NOT EXISTS delivery_promotion_approvals",
		"CREATE TABLE IF NOT EXISTS delivery_promotion_freeze_exceptions",
		"CREATE TABLE IF NOT EXISTS deployment_rollbacks",
		"CHECK (ends_at > starts_at)",
		"CHECK (status IN ('blocked', 'pending_approval', 'approved',",
		"CHECK (decision IN ('approved', 'rejected'))",
		"CHECK (status IN ('executing', 'completed', 'failed'))",
		"CREATE UNIQUE INDEX IF NOT EXISTS delivery_promotion_approvals_unique_idx",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("033 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/033_delivery_promotion_rollback.sql")
	if err != nil {
		t.Fatalf("read delivery promotion rollback companion: %v", err)
	}
	rb := string(rollback)
	for _, table := range []string{
		"deployment_rollbacks",
		"delivery_promotion_freeze_exceptions",
		"delivery_promotion_approvals",
		"delivery_promotions",
		"deployment_freeze_windows",
	} {
		if !strings.Contains(rb, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("033 rollback does not drop %s", table)
		}
	}
	for _, column := range []string{"allow_self_approval", "approver_roles", "required_approvals"} {
		if !strings.Contains(rb, "DROP COLUMN IF EXISTS "+column+";") {
			t.Errorf("033 rollback does not drop environments.%s", column)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(body, -1)
	if len(names) == 0 {
		t.Fatal("033 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(rb, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("033 rollback does not drop index %s", match[1])
		}
	}
}

func TestDeliveryDoraOutboxMigrationIsComplete(t *testing.T) {
	body := readMigration(t, "034_delivery_dora_outbox.sql")
	for _, fragment := range []string{
		"CREATE TABLE IF NOT EXISTS event_outbox",
		"CHECK (kind IN ('event', 'sse_update'))",
		"CHECK (status IN ('pending', 'published', 'dead'))",
		"max_attempts  INTEGER NOT NULL DEFAULT 10 CHECK (max_attempts BETWEEN 1 AND 100)",
		"CREATE INDEX IF NOT EXISTS event_outbox_pending_idx",
		"CREATE INDEX IF NOT EXISTS event_outbox_project_idx",
		"CREATE UNIQUE INDEX IF NOT EXISTS event_outbox_dedupe_idx",
		"WHERE dedupe_key IS NOT NULL",
		"CREATE TABLE IF NOT EXISTS sse_updates",
		"project_id   UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE",
		"PRIMARY KEY (project_id, sequence_id)",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("034 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/034_delivery_dora_outbox.sql")
	if err != nil {
		t.Fatalf("read delivery dora outbox rollback companion: %v", err)
	}
	rb := string(rollback)
	for _, table := range []string{"sse_updates", "event_outbox"} {
		if !strings.Contains(rb, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("034 rollback does not drop %s", table)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(body, -1)
	if len(names) == 0 {
		t.Fatal("034 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(rb, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("034 rollback does not drop index %s", match[1])
		}
	}
}

func TestTestAutomationIngestMigrationIsComplete(t *testing.T) {
	body := readMigration(t, "035_test_automation_ingest.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS import_run_id VARCHAR(255) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS import_commit VARCHAR(64) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS import_key VARCHAR(300) NOT NULL DEFAULT ''",
		"CREATE UNIQUE INDEX IF NOT EXISTS test_runs_import_key_unique_idx",
		"WHERE import_key <> ''",
		"CREATE INDEX IF NOT EXISTS test_runs_import_commit_idx",
		"ADD COLUMN IF NOT EXISTS evidence_url VARCHAR(2048) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS import_metadata JSONB NOT NULL DEFAULT '{}'::jsonb",
		"CREATE TABLE IF NOT EXISTS test_import_unmatched",
		"test_run_id     UUID NOT NULL REFERENCES test_runs(id) ON DELETE CASCADE",
		"CREATE TABLE IF NOT EXISTS test_coverage_exceptions",
		"feature_id  UUID NOT NULL REFERENCES features(id) ON DELETE CASCADE",
		"CHECK (char_length(btrim(reason)) >= 3)",
		"UNIQUE (feature_id)",
		"CREATE INDEX IF NOT EXISTS test_import_unmatched_project_idx",
		"CREATE INDEX IF NOT EXISTS test_import_unmatched_run_idx",
		"CREATE INDEX IF NOT EXISTS test_coverage_exceptions_project_idx",
		"CREATE INDEX IF NOT EXISTS test_coverage_exceptions_created_by_idx",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("035 is missing %q", fragment)
		}
	}
	rollback, err := os.ReadFile("rollback/035_test_automation_ingest.sql")
	if err != nil {
		t.Fatalf("read test automation ingest rollback companion: %v", err)
	}
	rb := string(rollback)
	for _, table := range []string{"test_coverage_exceptions", "test_import_unmatched"} {
		if !strings.Contains(rb, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("035 rollback does not drop %s", table)
		}
	}
	for _, column := range []string{"import_run_id", "import_commit", "import_key", "evidence_url", "import_metadata"} {
		if !strings.Contains(rb, "DROP COLUMN IF EXISTS "+column+";") {
			t.Errorf("035 rollback does not drop %s", column)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(body, -1)
	if len(names) == 0 {
		t.Fatal("035 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(rb, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("035 rollback does not drop index %s", match[1])
		}
	}
}

func TestPlanningRevisionMigrationCoversEveryPlanningTable(t *testing.T) {
	body := readMigration(t, "016_planning_revisions.sql")

	column := regexp.MustCompile(`(?is)ALTER\s+TABLE\s+(\w+)\s+ADD\s+COLUMN\s+IF\s+NOT\s+EXISTS\s+revision\s+BIGINT\s+NOT\s+NULL\s+DEFAULT\s+1\s+CHECK\s*\(\s*revision\s*>\s*0\s*\)`)
	columnTables := map[string]bool{}
	for _, match := range column.FindAllStringSubmatch(body, -1) {
		columnTables[match[1]] = true
	}

	trigger := regexp.MustCompile(`(?is)CREATE\s+TRIGGER\s+planning_revision\s+BEFORE\s+UPDATE\s+ON\s+(\w+)\s+FOR\s+EACH\s+ROW\s+EXECUTE\s+FUNCTION\s+planning_bump_revision\s*\(\s*\)`)
	triggerTables := map[string]bool{}
	for _, match := range trigger.FindAllStringSubmatch(body, -1) {
		triggerTables[match[1]] = true
	}

	for _, table := range revisionedPlanningTables {
		if !columnTables[table] {
			t.Errorf("016 does not add a guarded revision column to %s", table)
		}
		if !triggerTables[table] {
			t.Errorf("016 does not install the revision trigger on %s", table)
		}
	}
	if len(columnTables) != len(revisionedPlanningTables) {
		t.Errorf("016 touches %d revision columns, want %d", len(columnTables), len(revisionedPlanningTables))
	}
	if len(triggerTables) != len(revisionedPlanningTables) {
		t.Errorf("016 installs %d revision triggers, want %d", len(triggerTables), len(revisionedPlanningTables))
	}

	for _, fragment := range []string{
		"NEW.revision := OLD.revision + 1;",
		"REVOKE ALL ON FUNCTION planning_bump_revision() FROM PUBLIC;",
		"work_items_no_self_parent",
		"parent_id IS NULL OR parent_id <> id",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("016 is missing %q", fragment)
		}
	}
}

func TestPlanningRevisionRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "016_planning_revisions.sql")
	rollback, err := os.ReadFile("rollback/016_planning_revisions.sql")
	if err != nil {
		t.Fatalf("read rollback companion: %v", err)
	}
	body := string(rollback)

	for _, table := range revisionedPlanningTables {
		if !strings.Contains(body, "DROP TRIGGER IF EXISTS planning_revision ON "+table+";") {
			t.Errorf("rollback does not drop the trigger on %s", table)
		}
		if !strings.Contains(body, "ALTER TABLE "+table+" DROP COLUMN IF EXISTS revision;") {
			t.Errorf("rollback does not drop the revision column on %s", table)
		}
	}
	if !strings.Contains(body, "DROP FUNCTION IF EXISTS planning_bump_revision();") {
		t.Error("rollback does not drop the revision function")
	}
	if !strings.Contains(body, "work_items_no_self_parent") {
		t.Error("rollback does not drop the self-parent constraint")
	}

	index := regexp.MustCompile(`(?i)CREATE\s+INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(forward, -1)
	if len(names) == 0 {
		t.Fatal("016 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(body, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("rollback does not drop index %s", match[1])
		}
	}

	embedded, err := fs.Glob(migrationFS, "rollback/*")
	if err != nil {
		t.Fatalf("glob embedded rollback: %v", err)
	}
	if len(embedded) != 0 {
		t.Errorf("rollback scripts must not be embedded: %v", embedded)
	}
}

func TestWorkItemCollaborationRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "017_work_item_collaboration.sql")
	rollback, err := os.ReadFile("rollback/017_work_item_collaboration.sql")
	if err != nil {
		t.Fatalf("read collaboration rollback companion: %v", err)
	}
	body := string(rollback)

	for _, table := range []string{"work_item_watchers", "comment_mentions"} {
		if !strings.Contains(forward, "CREATE TABLE IF NOT EXISTS "+table) {
			t.Errorf("017 does not create %s", table)
		}
		if !strings.Contains(body, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("rollback does not drop %s", table)
		}
	}
	for _, column := range []struct{ table, name string }{
		{"work_items", "labels"},
		{"comments", "edited_at"},
		{"attachments", "checksum_sha256"},
		{"attachments", "scan_status"},
		{"attachments", "scan_engine"},
		{"attachments", "scan_detail"},
		{"attachments", "deleted_at"},
	} {
		if !strings.Contains(forward, "ALTER TABLE "+column.table+" ADD COLUMN IF NOT EXISTS "+column.name) {
			t.Errorf("017 does not add %s.%s", column.table, column.name)
		}
		if !strings.Contains(body, "ALTER TABLE "+column.table+" DROP COLUMN IF EXISTS "+column.name+";") {
			t.Errorf("rollback does not drop %s.%s", column.table, column.name)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(forward, -1)
	if len(names) == 0 {
		t.Fatal("017 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(body, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("rollback does not drop index %s", match[1])
		}
	}
	if !strings.Contains(forward, "scan_status IN ('pending', 'clean', 'rejected')") {
		t.Error("017 does not constrain attachment scan status")
	}
}

func TestSprintReleaseLifecycleRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "018_sprint_release_lifecycle.sql")
	rollback, err := os.ReadFile("rollback/018_sprint_release_lifecycle.sql")
	if err != nil {
		t.Fatalf("read lifecycle rollback companion: %v", err)
	}
	body := string(rollback)

	if !strings.Contains(forward, "CREATE TABLE IF NOT EXISTS release_scope_exceptions") {
		t.Error("018 does not create release_scope_exceptions")
	}
	if !strings.Contains(body, "DROP TABLE IF EXISTS release_scope_exceptions;") {
		t.Error("rollback does not drop release_scope_exceptions")
	}
	for _, column := range []struct{ table, name string }{
		{"sprints", "activated_at"},
		{"sprints", "completed_at"},
		{"sprints", "completed_by"},
		{"sprints", "close_policy"},
		{"sprints", "carry_over_count"},
		{"releases", "milestone_at"},
		{"releases", "frozen_at"},
		{"releases", "frozen_by"},
		{"releases", "freeze_reason"},
		{"releases", "sign_off_evidence"},
		{"releases", "signed_off_at"},
		{"releases", "signed_off_by"},
	} {
		if !strings.Contains(forward, "ADD COLUMN IF NOT EXISTS "+column.name) {
			t.Errorf("018 does not add %s.%s", column.table, column.name)
		}
		if !strings.Contains(body, "DROP COLUMN IF EXISTS "+column.name) {
			t.Errorf("rollback does not drop %s.%s", column.table, column.name)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(forward, -1)
	if len(names) == 0 {
		t.Fatal("018 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(body, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("rollback does not drop index %s", match[1])
		}
	}
	if !strings.Contains(forward, "entity_type IN ('work_item', 'feature', 'epic')") {
		t.Error("018 does not constrain exception entity types")
	}
}

func TestTestPlansSuitesRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "019_test_plans_suites.sql")
	rollback, err := os.ReadFile("rollback/019_test_plans_suites.sql")
	if err != nil {
		t.Fatalf("read test plans rollback companion: %v", err)
	}
	body := string(rollback)

	for _, table := range []string{"test_plans", "test_suites", "test_suite_cases"} {
		if !strings.Contains(forward, "CREATE TABLE IF NOT EXISTS "+table) {
			t.Errorf("019 does not create %s", table)
		}
		if !strings.Contains(body, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("rollback does not drop %s", table)
		}
	}
	for _, table := range []string{"test_plans", "test_suites"} {
		if !strings.Contains(forward, "CREATE TRIGGER planning_revision BEFORE UPDATE ON "+table) {
			t.Errorf("019 does not install the planning revision trigger on %s", table)
		}
		if !strings.Contains(body, "DROP TRIGGER IF EXISTS planning_revision ON "+table+";") {
			t.Errorf("rollback does not drop the planning revision trigger on %s", table)
		}
	}
	for _, column := range []struct{ table, name string }{
		{"test_runs", "plan_id"},
		{"test_runs", "suite_id"},
		{"test_runs", "plan_name"},
		{"test_runs", "suite_name"},
		{"test_results", "case_revision"},
	} {
		if !strings.Contains(forward, "ADD COLUMN IF NOT EXISTS "+column.name) {
			t.Errorf("019 does not add %s.%s", column.table, column.name)
		}
		if !strings.Contains(body, "DROP COLUMN IF EXISTS "+column.name) {
			t.Errorf("rollback does not drop %s.%s", column.table, column.name)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(forward, -1)
	if len(names) == 0 {
		t.Fatal("019 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(body, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("rollback does not drop index %s", match[1])
		}
	}
	for _, fragment := range []string{
		"status IN ('draft', 'active', 'archived')",
		"PRIMARY KEY (suite_id, test_case_id)",
		"CHECK (end_date IS NULL OR start_date IS NULL OR end_date >= start_date)",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("019 is missing %q", fragment)
		}
	}
}

func TestTestCaseVersionsRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "020_test_case_versions.sql")
	rollback, err := os.ReadFile("rollback/020_test_case_versions.sql")
	if err != nil {
		t.Fatalf("read test case versions rollback companion: %v", err)
	}
	body := string(rollback)

	for _, table := range []string{"test_case_versions", "test_case_version_steps", "test_shared_steps"} {
		if !strings.Contains(forward, "CREATE TABLE IF NOT EXISTS "+table) {
			t.Errorf("020 does not create %s", table)
		}
		if !strings.Contains(body, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("rollback does not drop %s", table)
		}
	}
	if !strings.Contains(forward, "CREATE TRIGGER planning_revision BEFORE UPDATE ON test_shared_steps") {
		t.Error("020 does not install the planning revision trigger on test_shared_steps")
	}
	if !strings.Contains(body, "DROP TRIGGER IF EXISTS planning_revision ON test_shared_steps;") {
		t.Error("rollback does not drop the test_shared_steps revision trigger")
	}
	for _, column := range []struct{ table, name string }{
		{"test_steps", "shared_step_id"},
		{"test_step_results", "case_revision"},
		{"test_step_results", "position"},
		{"test_step_results", "action"},
		{"test_step_results", "expected_result"},
		{"test_step_results", "test_data"},
	} {
		if !strings.Contains(forward, "ADD COLUMN IF NOT EXISTS "+column.name) {
			t.Errorf("020 does not add %s.%s", column.table, column.name)
		}
		if !strings.Contains(body, "DROP COLUMN IF EXISTS "+column.name) {
			t.Errorf("rollback does not drop %s.%s", column.table, column.name)
		}
	}
	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(forward, -1)
	if len(names) == 0 {
		t.Fatal("020 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(body, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("rollback does not drop index %s", match[1])
		}
	}
	for _, fragment := range []string{
		"UNIQUE (test_case_id, revision)",
		"PRIMARY KEY (version_id, position)",
		"FOREIGN KEY (test_step_id) REFERENCES test_steps(id) ON DELETE SET NULL",
		"ON CONFLICT (test_case_id, revision) DO NOTHING",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("020 is missing %q", fragment)
		}
	}
}

func TestLabelsCustomFieldsSavedFiltersRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "021_labels_custom_fields_saved_filters.sql")
	rollback, err := os.ReadFile("rollback/021_labels_custom_fields_saved_filters.sql")
	if err != nil {
		t.Fatalf("read labels/custom fields rollback companion: %v", err)
	}
	body := string(rollback)

	for _, table := range []string{"project_labels", "custom_fields", "custom_field_values", "saved_filters"} {
		if !strings.Contains(forward, "CREATE TABLE IF NOT EXISTS "+table) {
			t.Errorf("021 does not create %s", table)
		}
		if !strings.Contains(body, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("rollback does not drop %s", table)
		}
	}
	if !strings.Contains(forward, "CREATE TRIGGER planning_revision BEFORE UPDATE ON saved_filters") {
		t.Error("021 does not install the planning revision trigger on saved_filters")
	}
	if !strings.Contains(body, "DROP TRIGGER IF EXISTS planning_revision ON saved_filters;") {
		t.Error("rollback does not drop the saved_filters revision trigger")
	}

	index := regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+(\w+)`)
	names := index.FindAllStringSubmatch(forward, -1)
	if len(names) == 0 {
		t.Fatal("021 creates no indexes")
	}
	for _, match := range names {
		if !strings.Contains(body, "DROP INDEX IF EXISTS "+match[1]+";") {
			t.Errorf("rollback does not drop index %s", match[1])
		}
	}

	for _, fragment := range []string{
		"UNIQUE (project_id, name)",
		"WHERE is_default",
		"UNIQUE (field_id, entity_type, entity_id)",
		"type IN ('text', 'number', 'select', 'date', 'user')",
		"scope IN ('planning', 'board', 'test')",
		"ON CONFLICT (project_id, name) DO NOTHING",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("021 is missing %q", fragment)
		}
	}
}

func TestBoardViewSwimlaneRollbackIsComplete(t *testing.T) {
	forward := readMigration(t, "022_board_view_swimlanes.sql")
	rollback, err := os.ReadFile("rollback/022_board_view_swimlanes.sql")
	if err != nil {
		t.Fatalf("read board view rollback companion: %v", err)
	}
	body := string(rollback)

	if !strings.Contains(forward, "ADD COLUMN IF NOT EXISTS swimlane VARCHAR(16) NOT NULL DEFAULT 'none'") {
		t.Error("022 does not add saved_filters.swimlane with a safe default")
	}
	if !strings.Contains(forward, "swimlane IN ('none', 'assignee', 'priority', 'type')") {
		t.Error("022 does not constrain swimlane values")
	}
	if !strings.Contains(body, "DROP COLUMN IF EXISTS swimlane;") {
		t.Error("rollback does not drop saved_filters.swimlane")
	}
}

// TestEveryForeignKeyHasALeadingIndex enforces the database invariant that
// deleting a referenced row never scans a dependent table. PostgreSQL creates
// an index for primary keys and unique constraints, but never for the
// referencing side of a foreign key.
func TestEveryForeignKeyHasALeadingIndex(t *testing.T) {
	type foreignKey struct {
		table  string
		column string
		target string
	}

	var (
		createTable = regexp.MustCompile(`(?i)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z_][a-z0-9_]*)\s*\(`)
		closeTable  = regexp.MustCompile(`^\s*\)\s*(?:PARTITION\s+BY.*)?;`)
		inlineRef   = regexp.MustCompile(`(?i)^\s*([a-z_][a-z0-9_]*)\s+[^,]*?\bREFERENCES\s+([a-z_][a-z0-9_]*)\s*\(\s*([a-z_][a-z0-9_]*)\s*\)`)
		inlinePK    = regexp.MustCompile(`(?i)^\s*([a-z_][a-z0-9_]*)\s+[^,]*\bPRIMARY\s+KEY\b`)
		tableKey    = regexp.MustCompile(`(?i)^\s*(?:CONSTRAINT\s+[a-z_][a-z0-9_]*\s+)?(?:PRIMARY\s+KEY|UNIQUE)\s*\(([^)]*)\)`)
		index       = regexp.MustCompile(`(?is)CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([a-z_][a-z0-9_]*)\s+ON\s+(?:ONLY\s+)?([a-z_][a-z0-9_]*)\s*(?:USING\s+[a-z_][a-z0-9_]*\s*)?\(([^)]*)\)`)
	)

	covered := map[string]map[string]bool{}
	cover := func(table, column string) {
		if table == "" || column == "" {
			return
		}
		if covered[table] == nil {
			covered[table] = map[string]bool{}
		}
		covered[table][column] = true
	}

	var foreignKeys []foreignKey
	for _, name := range migrationNames(t) {
		body := readMigration(t, name)
		currentTable := ""
		for _, rawLine := range strings.Split(body, "\n") {
			line := rawLine
			if comment := strings.Index(line, "--"); comment >= 0 {
				line = line[:comment]
			}
			if match := createTable.FindStringSubmatch(line); match != nil {
				currentTable = strings.ToLower(match[1])
			}
			if currentTable != "" {
				if match := inlineRef.FindStringSubmatch(line); match != nil {
					foreignKeys = append(foreignKeys, foreignKey{
						table:  currentTable,
						column: strings.ToLower(match[1]),
						target: strings.ToLower(match[3]),
					})
				}
				if match := inlinePK.FindStringSubmatch(line); match != nil {
					cover(currentTable, strings.ToLower(match[1]))
				}
				if match := tableKey.FindStringSubmatch(line); match != nil {
					cover(currentTable, leadingColumn(match[1]))
				}
				if closeTable.MatchString(line) {
					currentTable = ""
				}
			}
		}

		for _, match := range index.FindAllStringSubmatch(body, -1) {
			cover(strings.ToLower(match[2]), leadingColumn(match[3]))
		}
	}

	if len(foreignKeys) == 0 {
		t.Fatal("schema parser found no foreign keys")
	}
	t.Logf("checked %d foreign keys", len(foreignKeys))
	for _, fk := range foreignKeys {
		if !covered[fk.table][fk.column] {
			t.Errorf("foreign key %s.%s -> %s has no index with %s as its leading column",
				fk.table, fk.column, fk.target, fk.column)
		}
	}
}

func TestAuthSessionMigrationIsComplete(t *testing.T) {
	forward := readMigration(t, "023_auth_sessions.sql")
	for _, fragment := range []string{
		"CREATE TABLE IF NOT EXISTS auth_sessions",
		"current_jti          UUID NOT NULL",
		"current_refresh_hash VARCHAR(64) NOT NULL",
		"ip                   INET",
		"user_agent           VARCHAR(1024) NOT NULL DEFAULT ''",
		"last_seen_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()",
		"idle_expires_at      TIMESTAMPTZ NOT NULL",
		"expires_at           TIMESTAMPTZ NOT NULL",
		"revoked_at           TIMESTAMPTZ",
		"revoke_reason        VARCHAR(100) NOT NULL DEFAULT ''",
		"auth_sessions_idle_within_absolute",
		"auth_sessions_expiry_after_creation",
		"auth_sessions_refresh_hash_sha256",
		"CREATE TABLE IF NOT EXISTS auth_session_rotations",
		"session_id   UUID NOT NULL REFERENCES auth_sessions(id) ON DELETE CASCADE",
		"refresh_hash VARCHAR(64) NOT NULL",
		"reused_at    TIMESTAMPTZ",
		"auth_session_rotations_hash_idx",
		"auth_session_rotations_session_idx",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("023 is missing %q", fragment)
		}
	}

	rollback, err := os.ReadFile("rollback/023_auth_sessions.sql")
	if err != nil {
		t.Fatalf("read session rollback companion: %v", err)
	}
	body := string(rollback)
	for _, table := range []string{"auth_session_rotations", "auth_sessions"} {
		if !strings.Contains(body, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("rollback does not drop %s", table)
		}
	}
}

func TestOwnershipTransferMigrationIsComplete(t *testing.T) {
	forward := readMigration(t, "024_ownership_transfers.sql")
	for _, fragment := range []string{
		"CREATE TABLE IF NOT EXISTS ownership_transfers",
		"project_id   UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE",
		"from_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE",
		"to_user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE",
		"requested_by UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE",
		"status       VARCHAR(20) NOT NULL DEFAULT 'pending'",
		"CHECK (status IN ('pending', 'accepted', 'declined', 'confirmed', 'cancelled'))",
		"reason       VARCHAR(500) NOT NULL DEFAULT ''",
		"resolved_at  TIMESTAMPTZ",
		"resolved_by  UUID REFERENCES users(id) ON DELETE SET NULL",
		"ownership_transfers_distinct_users",
		"ownership_transfers_resolution_consistent",
		"ownership_transfers_one_pending_idx",
		"WHERE status = 'pending'",
		"ownership_transfers_target_idx",
		"ownership_transfers_project_idx",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("024 is missing %q", fragment)
		}
	}

	rollback, err := os.ReadFile("rollback/024_ownership_transfers.sql")
	if err != nil {
		t.Fatalf("read ownership transfer rollback companion: %v", err)
	}
	if !strings.Contains(string(rollback), "DROP TABLE IF EXISTS ownership_transfers;") {
		t.Error("rollback does not drop ownership_transfers")
	}
}

func TestWebhookHardeningMigrationIsComplete(t *testing.T) {
	forward := readMigration(t, "025_webhook_hardening.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS webhook_token_previous VARCHAR(255)",
		"ADD COLUMN IF NOT EXISTS webhook_token_previous_expires_at TIMESTAMPTZ",
		"git_repositories_webhook_token_previous_idx",
		"WHERE webhook_token_previous IS NOT NULL",
		"DROP CONSTRAINT IF EXISTS webhook_deliveries_status_check",
		"CHECK (status IN ('processing', 'completed', 'failed', 'dead'))",
		"ADD COLUMN IF NOT EXISTS attempts INTEGER NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS event_id VARCHAR(255)",
		"webhook_deliveries_status_idx",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("025 is missing %q", fragment)
		}
	}

	rollback, err := os.ReadFile("rollback/025_webhook_hardening.sql")
	if err != nil {
		t.Fatalf("read webhook hardening rollback companion: %v", err)
	}
	body := string(rollback)
	for _, fragment := range []string{
		"UPDATE webhook_deliveries SET status = 'failed' WHERE status = 'dead';",
		"DROP INDEX IF EXISTS webhook_deliveries_status_idx;",
		"DROP COLUMN IF EXISTS event_id;",
		"DROP COLUMN IF EXISTS last_attempt_at;",
		"DROP COLUMN IF EXISTS attempts;",
		"DROP INDEX IF EXISTS git_repositories_webhook_token_previous_idx;",
		"DROP COLUMN IF EXISTS webhook_token_previous_expires_at;",
		"DROP COLUMN IF EXISTS webhook_token_previous;",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("025 rollback is missing %q", fragment)
		}
	}
}

func TestBuildEvidenceMigrationIsComplete(t *testing.T) {
	forward := readMigration(t, "026_build_evidence.sql")
	for _, fragment := range []string{
		"ADD COLUMN IF NOT EXISTS pull_request_id UUID REFERENCES pull_requests(id) ON DELETE SET NULL",
		"ADD COLUMN IF NOT EXISTS work_item_id UUID REFERENCES work_items(id) ON DELETE SET NULL",
		"ADD COLUMN IF NOT EXISTS attempt INTEGER NOT NULL DEFAULT 1 CHECK (attempt > 0)",
		"ADD COLUMN IF NOT EXISTS trigger_event VARCHAR(64) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS trigger_actor VARCHAR(255) NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS duration_ms BIGINT",
		"ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS evidence_synced_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS evidence_status VARCHAR(20) NOT NULL DEFAULT ''",
		"builds_pull_request_idx",
		"builds_work_item_idx",
		"builds_repository_external_idx",
		"builds_last_seen_idx",
		"CREATE TABLE IF NOT EXISTS build_jobs",
		"UNIQUE (build_id, external_id)",
		"CHECK (status IN ('queued', 'running', 'success', 'failure', 'cancelled', 'timed_out'))",
		"CREATE TABLE IF NOT EXISTS build_steps",
		"UNIQUE (job_id, number)",
		"CREATE TABLE IF NOT EXISTS build_artifacts",
		"expired     BOOLEAN NOT NULL DEFAULT FALSE",
		"build_artifacts_job_idx",
	} {
		if !strings.Contains(forward, fragment) {
			t.Errorf("026 is missing %q", fragment)
		}
	}

	rollback, err := os.ReadFile("rollback/026_build_evidence.sql")
	if err != nil {
		t.Fatalf("read build evidence rollback companion: %v", err)
	}
	body := string(rollback)
	for _, table := range []string{"build_artifacts", "build_steps", "build_jobs"} {
		if !strings.Contains(body, "DROP TABLE IF EXISTS "+table+";") {
			t.Errorf("rollback does not drop %s", table)
		}
	}
	for _, fragment := range []string{
		"DROP INDEX IF EXISTS builds_last_seen_idx;",
		"DROP INDEX IF EXISTS builds_repository_external_idx;",
		"DROP INDEX IF EXISTS builds_work_item_idx;",
		"DROP INDEX IF EXISTS builds_pull_request_idx;",
		"DROP COLUMN IF EXISTS evidence_status",
		"DROP COLUMN IF EXISTS evidence_synced_at",
		"DROP COLUMN IF EXISTS last_seen_at",
		"DROP COLUMN IF EXISTS duration_ms",
		"DROP COLUMN IF EXISTS trigger_actor",
		"DROP COLUMN IF EXISTS trigger_event",
		"DROP COLUMN IF EXISTS attempt",
		"DROP COLUMN IF EXISTS work_item_id",
		"DROP COLUMN IF EXISTS pull_request_id",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("026 rollback is missing %q", fragment)
		}
	}
}

func leadingColumn(columns string) string {
	first := strings.TrimSpace(strings.Split(columns, ",")[0])
	if strings.Contains(first, "(") {
		// Expression indexes cannot satisfy a foreign-key lookup.
		return ""
	}
	match := regexp.MustCompile(`(?i)^([a-z_][a-z0-9_]*)`).FindStringSubmatch(first)
	if match == nil {
		return ""
	}
	return strings.ToLower(match[1])
}
