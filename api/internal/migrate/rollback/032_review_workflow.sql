-- Rollback: 032_review_workflow
DROP INDEX IF EXISTS pr_review_assignments_team_unique;
DROP INDEX IF EXISTS pr_review_assignments_user_unique;
DROP INDEX IF EXISTS pr_review_assignments_assigned_by_idx;
DROP INDEX IF EXISTS pr_review_assignments_team_idx;
DROP INDEX IF EXISTS pr_review_assignments_reviewer_idx;
DROP INDEX IF EXISTS pr_review_assignments_pull_request_idx;
DROP TABLE IF EXISTS pr_review_assignments;
DROP INDEX IF EXISTS review_team_members_added_by_idx;
DROP INDEX IF EXISTS review_team_members_user_idx;
DROP TABLE IF EXISTS review_team_members;
DROP INDEX IF EXISTS review_teams_created_by_idx;
DROP INDEX IF EXISTS review_teams_project_idx;
DROP TABLE IF EXISTS review_teams;
ALTER TABLE pr_review_comments
    DROP COLUMN IF EXISTS suggestion;
ALTER TABLE pull_requests
    DROP COLUMN IF EXISTS requested_reviewer_teams;
