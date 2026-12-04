CREATE SCHEMA IF NOT EXISTS acd_library;
CREATE TABLE IF NOT EXISTS acd_library.artifacts (
 space text NOT NULL, id text NOT NULL, name text NOT NULL, hash text NOT NULL, author text NOT NULL,
 session_id text NOT NULL, task_id text NOT NULL, created timestamptz NOT NULL DEFAULT now(), expires timestamptz, PRIMARY KEY(space,id)
);
CREATE TABLE IF NOT EXISTS acd_library.shares (
 token_hash text PRIMARY KEY,space text NOT NULL,artifact_id text NOT NULL,expires timestamptz NOT NULL,
 FOREIGN KEY(space,artifact_id) REFERENCES acd_library.artifacts(space,id)
);
CREATE TABLE IF NOT EXISTS acd_library.libraries (space text PRIMARY KEY,folders text[] NOT NULL);
CREATE TABLE IF NOT EXISTS acd_library.files (
 space text NOT NULL REFERENCES acd_library.libraries(space),id text NOT NULL,path text NOT NULL,head text NOT NULL,
 PRIMARY KEY(space,id),UNIQUE(space,path)
);
CREATE TABLE IF NOT EXISTS acd_library.versions (
 space text NOT NULL,id text NOT NULL,file_id text NOT NULL,hash text NOT NULL,author text NOT NULL,
 artifact_id text NOT NULL DEFAULT '',created timestamptz NOT NULL DEFAULT clock_timestamp(),body text NOT NULL DEFAULT '',
 request_id text NOT NULL,fingerprint text NOT NULL,PRIMARY KEY(space,id),UNIQUE(space,author,request_id),
 FOREIGN KEY(space,file_id) REFERENCES acd_library.files(space,id)
);
CREATE INDEX IF NOT EXISTS versions_history ON acd_library.versions(space,file_id,created DESC);
CREATE INDEX IF NOT EXISTS artifacts_recent ON acd_library.artifacts(space,created DESC);
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX IF NOT EXISTS files_path_search ON acd_library.files USING gin (lower(path) gin_trgm_ops);
CREATE INDEX IF NOT EXISTS versions_text_search ON acd_library.versions USING gin (lower(body) gin_trgm_ops);
CREATE UNIQUE INDEX IF NOT EXISTS versions_owner ON acd_library.versions(space,file_id,id);
DO $$ BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='acd_library.files'::regclass AND conname='valid_head') THEN
  ALTER TABLE acd_library.files ADD CONSTRAINT valid_head FOREIGN KEY(space,id,head)
    REFERENCES acd_library.versions(space,file_id,id) DEFERRABLE INITIALLY DEFERRED;
 END IF;
END $$;

CREATE TABLE acd_library.schema_migrations (version integer PRIMARY KEY);
INSERT INTO acd_library.schema_migrations(version) VALUES (1);
