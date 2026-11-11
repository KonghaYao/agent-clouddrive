-- name: CreateBFFSession :exec
INSERT INTO bff_sessions(session_hash,issuer,subject,organization_id,access_token_enc,refresh_token_enc,id_token_enc,csrf_hash,expires_at,access_expires_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10);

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
SET access_token_enc = $2, refresh_token_enc = $3, id_token_enc = $4, access_expires_at = $5, updated_at = now()
WHERE session_hash = $1;

-- name: LockBFFPersonalOrganization :exec
SELECT pg_advisory_xact_lock(hashtextextended('bff-personal:' || $1 || E'\n' || $2, 0));

-- name: GetBFFPersonalOrganization :one
SELECT organization_id FROM bff_personal_organizations WHERE issuer = $1 AND subject = $2;

-- name: BindBFFPersonalOrganization :exec
INSERT INTO bff_personal_organizations(issuer,subject,organization_id)
VALUES($1,$2,$3)
ON CONFLICT (issuer,subject) DO NOTHING;
