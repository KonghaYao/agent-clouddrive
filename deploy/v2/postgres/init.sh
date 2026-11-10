#!/bin/sh
set -eu
# PostgreSQL creates POSTGRES_DB/POSTGRES_USER (the CloudDrive account) from
# its own entrypoint. This script creates a distinct Logto role and database.
# Passwords are passed through psql variables and are never printed or logged.
password=$(cat /run/secrets/logto_db_password)
logto_user=${LOGTO_DB_USER:-logto}
logto_db=${LOGTO_DB_NAME:-logto}
case "$logto_user" in
  [a-z_][a-z0-9_]*) ;;
  *) echo "invalid LOGTO_DB_USER" >&2; exit 1 ;;
esac
case "$logto_db" in
  [a-z_][a-z0-9_]*) ;;
  *) echo "invalid LOGTO_DB_NAME" >&2; exit 1 ;;
esac
psql --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" --set=ON_ERROR_STOP=1 \
  --set=logto_password="$password" --set=logto_user="$logto_user" --set=logto_db="$logto_db" <<'SQL'
SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', :'logto_user', :'logto_password')
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'logto_user') \gexec
-- Logto's idempotent seed creates a per-database RLS role
-- (logto_tenant_<database>) in _before_all.sql. Only the Logto account gets
-- CREATEROLE; the CloudDrive account remains a plain database owner.
ALTER ROLE :"logto_user" CREATEROLE;
SELECT format('CREATE DATABASE %I OWNER %I', :'logto_db', :'logto_user')
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = :'logto_db') \gexec
SQL
