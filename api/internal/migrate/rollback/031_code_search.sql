-- Rollback: 031_code_search
DROP INDEX IF EXISTS code_search_documents_content_trgm_idx;
DROP INDEX IF EXISTS code_search_documents_path_trgm_idx;
DROP INDEX IF EXISTS code_search_documents_index_idx;
DROP TABLE IF EXISTS code_search_documents;
DROP INDEX IF EXISTS code_search_indexes_repository_branch_idx;
DROP INDEX IF EXISTS code_search_indexes_project_idx;
DROP TABLE IF EXISTS code_search_indexes;
DROP EXTENSION IF EXISTS pg_trgm;
