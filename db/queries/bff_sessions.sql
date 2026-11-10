-- name: CreateBFFSession :exec
INSERT INTO bff_sessions(session_hash,issuer,subject,access_token_enc,refresh_token_enc,csrf_hash,expires_at,access_expires_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8);

-- name: GetBFFSession :one
SELECT * FROM bff_sessions WHERE session_hash = $1 AND expires_at > now();

-- name: DeleteBFFSession :exec
DELETE FROM bff_sessions WHERE session_hash = $1;

-- name: DeleteExpiredBFFSession :exec
DELETE FROM bff_sessions WHERE session_hash = $1 AND expires_at <= now();

-- name: PruneExpiredBFFSessions :exec
DELETE FROM bff_sessions WHERE expires_at <= now();

-- name: GetBFFSessionForUpdate :one
SELECT * FROM bff_sessions WHERE session_hash = $1 AND expires_at > now() FOR UPDATE;

-- name: UpdateBFFSessionTokens :exec
UPDATE bff_sessions
SET access_token_enc = $2, refresh_token_enc = $3, access_expires_at = $4, updated_at = now()
WHERE session_hash = $1;
