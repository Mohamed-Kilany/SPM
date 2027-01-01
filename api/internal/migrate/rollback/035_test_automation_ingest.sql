-- Rollback companion for 035_test_automation_ingest (never embedded).
DROP INDEX IF EXISTS test_coverage_exceptions_created_by_idx;
DROP INDEX IF EXISTS test_coverage_exceptions_project_idx;
DROP TABLE IF EXISTS test_coverage_exceptions;
DROP INDEX IF EXISTS test_import_unmatched_run_idx;
DROP INDEX IF EXISTS test_import_unmatched_project_idx;
DROP TABLE IF EXISTS test_import_unmatched;
ALTER TABLE test_results DROP COLUMN IF EXISTS import_metadata;
ALTER TABLE test_results DROP COLUMN IF EXISTS evidence_url;
DROP INDEX IF EXISTS test_runs_import_commit_idx;
DROP INDEX IF EXISTS test_runs_import_key_unique_idx;
ALTER TABLE test_runs DROP COLUMN IF EXISTS import_key;
ALTER TABLE test_runs DROP COLUMN IF EXISTS import_commit;
ALTER TABLE test_runs DROP COLUMN IF EXISTS import_run_id;
