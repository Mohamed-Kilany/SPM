-- Rollback: 030_pr_reviews
DROP INDEX IF EXISTS pr_review_comments_author_idx;
DROP INDEX IF EXISTS pr_review_comments_review_idx;
DROP INDEX IF EXISTS pr_review_comments_pull_request_idx;
DROP INDEX IF EXISTS pr_review_comments_thread_idx;
DROP TABLE IF EXISTS pr_review_comments;
DROP INDEX IF EXISTS pr_review_threads_created_by_idx;
DROP INDEX IF EXISTS pr_review_threads_resolved_by_idx;
DROP INDEX IF EXISTS pr_review_threads_pull_request_idx;
DROP TABLE IF EXISTS pr_review_threads;
DROP INDEX IF EXISTS pr_reviews_provider_unique;
DROP INDEX IF EXISTS pr_reviews_dismissed_by_idx;
DROP INDEX IF EXISTS pr_reviews_reviewer_idx;
DROP INDEX IF EXISTS pr_reviews_pull_request_idx;
DROP TABLE IF EXISTS pr_reviews;
DROP INDEX IF EXISTS pull_requests_author_id_idx;
ALTER TABLE pull_requests
    DROP COLUMN IF EXISTS author_id;
