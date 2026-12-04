-- ACD V2 schema, version 1. Everything lives in a private schema so the older
-- drive and the prototype's acd_library schema are untouched.
CREATE SCHEMA IF NOT EXISTS acd;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE acd.spaces (
    id text PRIMARY KEY,
    name text NOT NULL,
    mode text NOT NULL CHECK (mode IN ('free', 'fixed')),
    explicit_folders text[] NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK (length(id) BETWEEN 1 AND 128),
    CHECK (length(name) BETWEEN 1 AND 256)
);

CREATE TABLE acd.entries (
    id text PRIMARY KEY,
    space_id text NOT NULL,
    parent_id text,
    kind text NOT NULL CHECK (kind IN ('folder', 'file')),
    name text NOT NULL,
    path text NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT entries_space_fk FOREIGN KEY (space_id)
        REFERENCES acd.spaces(id) ON DELETE RESTRICT,
    CONSTRAINT entries_parent_fk FOREIGN KEY (space_id, parent_id)
        REFERENCES acd.entries(space_id, id) ON DELETE RESTRICT,
    CONSTRAINT entries_space_id_uq UNIQUE (space_id, id),
    CONSTRAINT entries_path_uq UNIQUE (space_id, path) DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT entries_name_uq UNIQUE (space_id, parent_id, name) DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT entries_root_shape CHECK (
        (parent_id IS NULL AND kind = 'folder' AND name = '' AND path = '/') OR
        (parent_id IS NOT NULL AND name <> '' AND path <> '/')
    )
);
CREATE UNIQUE INDEX entries_one_root ON acd.entries(space_id) WHERE parent_id IS NULL;
CREATE INDEX entries_parent_list ON acd.entries(space_id, parent_id, kind, name, id);
CREATE INDEX entries_path_prefix ON acd.entries(space_id, path text_pattern_ops);

CREATE TABLE acd.files (
    entry_id text PRIMARY KEY,
    space_id text NOT NULL,
    expires_at timestamptz,
    deleted_at timestamptz,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    head_version_id text,
    content_type text NOT NULL DEFAULT 'application/octet-stream',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT files_space_fk FOREIGN KEY (space_id)
        REFERENCES acd.spaces(id) ON DELETE RESTRICT,
    CONSTRAINT files_entry_fk FOREIGN KEY (space_id, entry_id)
        REFERENCES acd.entries(space_id, id) ON DELETE RESTRICT,
    CONSTRAINT files_entry_space_uq UNIQUE (space_id, entry_id)
);
CREATE INDEX files_live ON acd.files(space_id) WHERE deleted_at IS NULL;
CREATE INDEX files_expiry ON acd.files(expires_at) WHERE deleted_at IS NULL AND expires_at IS NOT NULL;
CREATE INDEX files_metadata ON acd.files USING gin (metadata jsonb_path_ops);

CREATE TABLE acd.versions (
    id text PRIMARY KEY,
    space_id text NOT NULL,
    file_id text NOT NULL,
    seq bigint NOT NULL CHECK (seq > 0),
    blob_hash text NOT NULL CHECK (blob_hash ~ '^[0-9a-f]{64}$'),
    size bigint NOT NULL CHECK (size >= 0),
    media_type text NOT NULL DEFAULT 'application/octet-stream',
    author text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    source_space_id text,
    source_version_id text,
    CONSTRAINT versions_file_fk FOREIGN KEY (space_id, file_id)
        REFERENCES acd.files(space_id, entry_id) ON DELETE RESTRICT,
    CONSTRAINT versions_file_seq_uq UNIQUE (file_id, seq),
    CONSTRAINT versions_space_id_uq UNIQUE (space_id, id),
    CONSTRAINT versions_space_file_id_uq UNIQUE (space_id, file_id, id)
);
CREATE INDEX versions_history ON acd.versions(space_id, file_id, seq DESC);
CREATE INDEX versions_blob ON acd.versions(blob_hash);

ALTER TABLE acd.files ADD CONSTRAINT files_head_fk
    FOREIGN KEY (space_id, entry_id, head_version_id)
    REFERENCES acd.versions(space_id, file_id, id) ON DELETE RESTRICT
    DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE acd.space_folders (
    space_id text NOT NULL REFERENCES acd.spaces(id) ON DELETE CASCADE,
    path text NOT NULL,
    explicit boolean NOT NULL DEFAULT false,
    PRIMARY KEY (space_id, path)
);

CREATE TABLE acd.blobs (
    hash text PRIMARY KEY CHECK (hash ~ '^[0-9a-f]{64}$'),
    size bigint NOT NULL CHECK (size >= 0),
    reclaim_state text NOT NULL DEFAULT 'live' CHECK (reclaim_state IN ('live', 'claimed')),
    reclaim_lease_until timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX blobs_gc_candidates ON acd.blobs(created_at) WHERE reclaim_state = 'live';

CREATE TABLE acd.search_docs (
    space_id text NOT NULL,
    file_id text NOT NULL,
    version_id text NOT NULL,
    name text NOT NULL,
    path text NOT NULL,
    body text NOT NULL DEFAULT '',
    indexed boolean NOT NULL,
    media_type text NOT NULL,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (space_id, file_id),
    CONSTRAINT search_docs_file_fk FOREIGN KEY (space_id, file_id)
        REFERENCES acd.files(space_id, entry_id) ON DELETE CASCADE
);
CREATE INDEX search_docs_path ON acd.search_docs(space_id, path, file_id);
CREATE INDEX search_docs_name_trgm ON acd.search_docs USING gin (lower(name) gin_trgm_ops);
CREATE INDEX search_docs_path_trgm ON acd.search_docs USING gin (lower(path) gin_trgm_ops);
CREATE INDEX search_docs_body_trgm ON acd.search_docs USING gin (lower(body) gin_trgm_ops);
CREATE INDEX search_docs_metadata ON acd.search_docs USING gin (metadata jsonb_path_ops);

CREATE TABLE acd.shares (
    id text PRIMARY KEY,
    space_id text NOT NULL,
    file_id text NOT NULL,
    version_id text NOT NULL,
    token_hash text NOT NULL UNIQUE CHECK (length(token_hash) = 64),
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT shares_file_fk FOREIGN KEY (space_id, file_id)
        REFERENCES acd.files(space_id, entry_id) ON DELETE RESTRICT,
    CONSTRAINT shares_version_fk FOREIGN KEY (space_id, version_id)
        REFERENCES acd.versions(space_id, id) ON DELETE RESTRICT
);
CREATE INDEX shares_file ON acd.shares(space_id, file_id);
CREATE INDEX shares_token_live ON acd.shares(token_hash) WHERE revoked_at IS NULL;

CREATE TABLE acd.grants (
    actor_id text NOT NULL,
    space_id text NOT NULL REFERENCES acd.spaces(id) ON DELETE CASCADE,
    role text NOT NULL CHECK (role IN ('reader', 'writer', 'owner')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (actor_id, space_id),
    CHECK (length(actor_id) BETWEEN 1 AND 128)
);
CREATE INDEX grants_space ON acd.grants(space_id, role);

CREATE TABLE acd.requests (
    actor_id text NOT NULL,
    request_id text NOT NULL,
    operation text NOT NULL,
    space_id text NOT NULL DEFAULT '',
    fingerprint text NOT NULL,
    result jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (actor_id, request_id)
);

CREATE TABLE acd.migration_state (
    source_key text PRIMARY KEY,
    kind text NOT NULL,
    source_space text NOT NULL,
    target_space text NOT NULL,
    target_id text NOT NULL,
    detail jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE acd.legacy_requests (
    source_space text NOT NULL,
    author text NOT NULL,
    request_id text NOT NULL,
    fingerprint text NOT NULL,
    target_space text NOT NULL,
    target_file text NOT NULL,
    target_version text NOT NULL,
    PRIMARY KEY (source_space, author, request_id)
);
