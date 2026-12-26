-- Migration: 031_code_search
-- COD-07: provider-local, project-scoped code search. An index row stores the
-- last successful commit and bounded crawl metadata for one repository branch;
-- documents hold plain-text file content plus path/language metadata for
-- filename, content and filter queries. Trigram GIN indexes keep substring
-- search fast without an external search service. Expand-only: no existing
-- table is modified.

CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE IF NOT EXISTS code_search_indexes (
    id               UUID PRIMARY KEY DEFAULT uuidv7(),
    project_id       UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repository_id    UUID NOT NULL REFERENCES git_repositories(id) ON DELETE CASCADE,
    branch           VARCHAR(255) NOT NULL,
    commit_sha       VARCHAR(64) NOT NULL DEFAULT '',
    status           VARCHAR(16) NOT NULL DEFAULT 'error'
                     CHECK (status IN ('ready', 'empty', 'error')),
    file_count       INTEGER NOT NULL DEFAULT 0 CHECK (file_count >= 0),
    line_count       INTEGER NOT NULL DEFAULT 0 CHECK (line_count >= 0),
    byte_count       BIGINT NOT NULL DEFAULT 0 CHECK (byte_count >= 0),
    skipped_count    INTEGER NOT NULL DEFAULT 0 CHECK (skipped_count >= 0),
    truncated        BOOLEAN NOT NULL DEFAULT FALSE,
    indexed_at       TIMESTAMPTZ,
    last_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error       TEXT NOT NULL DEFAULT '',
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS code_search_indexes_project_idx
    ON code_search_indexes (project_id);

CREATE UNIQUE INDEX IF NOT EXISTS code_search_indexes_repository_branch_idx
    ON code_search_indexes (repository_id, branch);

CREATE TABLE IF NOT EXISTS code_search_documents (
    id          UUID PRIMARY KEY DEFAULT uuidv7(),
    index_id    UUID NOT NULL REFERENCES code_search_indexes(id) ON DELETE CASCADE,
    path        VARCHAR(1024) NOT NULL,
    language    VARCHAR(64) NOT NULL DEFAULT '',
    size_bytes  INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    line_count  INTEGER NOT NULL DEFAULT 0 CHECK (line_count >= 0),
    content     TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS code_search_documents_index_idx
    ON code_search_documents (index_id);

CREATE INDEX IF NOT EXISTS code_search_documents_path_trgm_idx
    ON code_search_documents USING GIN (path gin_trgm_ops);

CREATE INDEX IF NOT EXISTS code_search_documents_content_trgm_idx
    ON code_search_documents USING GIN (content gin_trgm_ops);
