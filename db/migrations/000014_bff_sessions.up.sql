CREATE TABLE bff_sessions (
    session_hash bytea PRIMARY KEY CHECK (octet_length(session_hash) = 32),
    issuer text NOT NULL CHECK (issuer <> '' AND length(issuer) <= 512),
    subject text NOT NULL CHECK (subject <> '' AND length(subject) <= 256),
    access_token_enc bytea NOT NULL CHECK (octet_length(access_token_enc) >= 1),
    refresh_token_enc bytea,
    csrf_hash bytea NOT NULL CHECK (octet_length(csrf_hash) = 32),
    expires_at timestamptz NOT NULL,
    access_expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (expires_at > created_at),
    CHECK (access_expires_at > created_at)
);
CREATE INDEX bff_sessions_expiry ON bff_sessions(expires_at);
