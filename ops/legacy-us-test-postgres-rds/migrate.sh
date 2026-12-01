#!/usr/bin/env bash
set -Eeuo pipefail

umask 077

SOURCE_DATABASE_URL=${SOURCE_DATABASE_URL:-}
TARGET_DATABASE_URL=${TARGET_DATABASE_URL:-}
TARGET_ADMIN_URL=${TARGET_ADMIN_URL:-}
TARGET_ADMIN_PASSWORD=${TARGET_ADMIN_PASSWORD:-}
TARGET_ROLE_PASSWORD=${TARGET_ROLE_PASSWORD:-}

SOURCE_DOCKER_NETWORK=${SOURCE_DOCKER_NETWORK:-shared-network}
TARGET_DOCKER_NETWORK=${TARGET_DOCKER_NETWORK:-shared-network}
PG_CLIENT_IMAGE=${PG_CLIENT_IMAGE:-postgres:17-alpine}
MIGRATION_EXECUTE=${MIGRATION_EXECUTE:-no}

TARGET_ROLE=open_newapi
TARGET_DATABASE=open_newapi
SOURCE_DATABASE=open_newapi
TARGET_ADMIN_ROLE=postgres
TARGET_ADMIN_DATABASE=postgres
EXPECTED_TARGET_HOST=${TEST_POSTGRES_HOST:-aibrary-postgres-test.cwnwouqsosgq.us-east-1.rds.amazonaws.com}
case "$EXPECTED_TARGET_HOST" in
  aibrary-pg-test.cwnwouqsosgq.us-east-1.rds.amazonaws.com|aibrary-postgres-test.cwnwouqsosgq.us-east-1.rds.amazonaws.com) ;;
  *) printf '%s\n' "TEST_POSTGRES_HOST must select a reviewed Test PostgreSQL host" >&2; exit 64 ;;
esac
MIGRATION_LOCK_FILE=/run/lock/open-newapi-migration.lock

log() {
  printf '[open-newapi-migration] %s\n' "$*"
}

die() {
  log "ERROR: $*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "required command is missing: $1"
}

require_postgresql_url() {
  local name=$1
  local value=$2

  [ -n "$value" ] || die "$name is required"
  [[ "$value" != *$'\n'* ]] || die "$name must not contain a newline"
  [[ "$value" == postgresql://* ]] || die "$name must be a postgresql:// URL"
  [[ "$value" != *'#'* ]] || die "$name must not contain a fragment"
}

require_sslmode() {
  local name=$1
  local value=$2
  local query

  [[ "$value" == *'?'* ]] || die "$name must set sslmode=require"
  query=${value#*\?}
  case "&$query&" in
    *"&sslmode=require&"*) ;;
    *) die "$name must set sslmode=require" ;;
  esac
}

database_name_from_url() {
  local url=${1%%\?*}

  printf '%s' "${url##*/}"
}

host_from_url() {
  local authority=${1#postgresql://}

  authority=${authority%%/*}
  authority=${authority##*@}
  printf '%s' "${authority%%:*}"
}

username_from_url() {
  local authority=${1#postgresql://}
  local userinfo

  authority=${authority%%/*}
  userinfo=${authority%@*}
  printf '%s' "${userinfo%%:*}"
}

url_embeds_password() {
  local authority=${1#postgresql://}
  local userinfo

  authority=${authority%%/*}
  [[ "$authority" == *'@'* ]] || return 1
  userinfo=${authority%@*}
  [[ "$userinfo" == *':'* ]]
}

database_url_for() {
  local url=$1
  local database=$2
  local base=${url%%\?*}
  local prefix=${base%/*}
  local query=

  [ "$prefix" != "$base" ] || die "cannot replace database name in PostgreSQL URL"
  if [[ "$url" == *'?'* ]]; then
    query="?${url#*\?}"
  fi
  printf '%s/%s%s' "$prefix" "$database" "$query"
}

source_psql() {
  local sql=$1

  {
    printf '%s\n' "$SOURCE_DATABASE_URL"
    printf '%s\n' "$sql"
  } | docker run --rm -i --network "$SOURCE_DOCKER_NETWORK" "$PG_CLIENT_IMAGE" \
    sh -ceu 'IFS= read -r dsn; exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 -A -t'
}

target_admin_psql() {
  local sql=$1

  {
    printf '%s\n' "$TARGET_ADMIN_URL"
    printf '%s\n' "$TARGET_ADMIN_PASSWORD"
    printf '%s\n' "$sql"
  } | docker run --rm -i --network "$TARGET_DOCKER_NETWORK" "$PG_CLIENT_IMAGE" \
    sh -ceu '
      IFS= read -r dsn
      IFS= read -r admin_password
      export PGPASSWORD=$admin_password
      exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 -A -t
    '
}

target_database_psql() {
  local sql=$1

  {
    printf '%s\n' "$TARGET_DATABASE_URL"
    printf '%s\n' "$sql"
  } | docker run --rm -i --network "$TARGET_DOCKER_NETWORK" "$PG_CLIENT_IMAGE" \
    sh -ceu 'IFS= read -r dsn; exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 -A -t'
}

target_database_exists() {
  local database=$1

  target_admin_psql \
    "select exists (select 1 from pg_database where datname = '$database');"
}

write_row_counts() {
  local network=$1
  local dsn=$2
  local output=$3

  {
    printf '%s\n' "$dsn"
    cat <<'SQL'
select format(
  'select %L, count(*)::bigint from %I.%I',
  schemaname || '.' || tablename,
  schemaname,
  tablename
)
from pg_tables
where schemaname not in ('pg_catalog', 'information_schema')
  and schemaname !~ '^pg_toast'
order by schemaname, tablename
\gexec
SQL
  } | docker run --rm -i --network "$network" "$PG_CLIENT_IMAGE" \
    sh -ceu 'IFS= read -r dsn; exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 -A -t -F "	"' \
    >"$output"
}

create_target_role_and_database() {
  {
    printf '%s\n' "$TARGET_ADMIN_URL"
    printf '%s\n' "$TARGET_ADMIN_PASSWORD"
    printf '%s\n' "$TARGET_ROLE_PASSWORD"
    cat <<'SQL'
select format('create role %I login password %L', :'target_role', :'target_password')
where not exists (
  select 1 from pg_roles where rolname = :'target_role'
)
\gexec

select format('create database %I owner %I', :'target_database', :'target_role')
where not exists (
  select 1 from pg_database where datname = :'target_database'
)
\gexec
SQL
  } | docker run --rm -i --network "$TARGET_DOCKER_NETWORK" "$PG_CLIENT_IMAGE" \
    sh -ceu '
      IFS= read -r dsn
      IFS= read -r admin_password
      IFS= read -r target_password
      export PGPASSWORD=$admin_password
      exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 \
        -v target_role="$1" \
        -v target_database="$2" \
        -v target_password="$target_password"
    ' sh "$TARGET_ROLE" "$TARGET_DATABASE"
}

create_staging_database() {
  local staging_database=$1

  target_admin_psql \
    "create database \"$staging_database\" owner \"$TARGET_ROLE\" template template0;"
}

restore_staging_database() {
  local staging_database=$1
  local staging_url
  staging_url=$(database_url_for "$TARGET_DATABASE_URL" "$staging_database")

  {
    printf '%s\n' "$staging_url"
  } | docker run --rm -i --network "$TARGET_DOCKER_NETWORK" \
    -v "$WORK_DIR:/work:ro" "$PG_CLIENT_IMAGE" \
    sh -ceu '
      IFS= read -r dsn
      exec pg_restore \
        --dbname="$dsn" \
        --exit-on-error \
        --single-transaction \
        --no-owner \
        --no-privileges \
        /work/source.dump
    '
}

ownership_violation_count() {
  local database=$1
  local database_url
  database_url=$(database_url_for "$TARGET_ADMIN_URL" "$database")

  {
    printf '%s\n' "$database_url"
    printf '%s\n' "$TARGET_ADMIN_PASSWORD"
    cat <<'SQL'
with violations as (
  select 'schema' as object_type, n.nspname as object_name
  from pg_namespace n
  where n.nspname not in ('pg_catalog', 'information_schema')
    and n.nspname !~ '^pg_toast'
    and pg_get_userbyid(n.nspowner) <> :'target_role'

  union all

  select 'relation', n.nspname || '.' || c.relname
  from pg_class c
  join pg_namespace n on n.oid = c.relnamespace
  where n.nspname not in ('pg_catalog', 'information_schema')
    and n.nspname !~ '^pg_toast'
    and c.relkind in ('r', 'p', 'v', 'm', 'S', 'f')
    and pg_get_userbyid(c.relowner) <> :'target_role'

  union all

  select 'routine', n.nspname || '.' || p.proname
  from pg_proc p
  join pg_namespace n on n.oid = p.pronamespace
  where n.nspname not in ('pg_catalog', 'information_schema')
    and n.nspname !~ '^pg_toast'
    and pg_get_userbyid(p.proowner) <> :'target_role'

  union all

  select 'type', n.nspname || '.' || t.typname
  from pg_type t
  join pg_namespace n on n.oid = t.typnamespace
  where n.nspname not in ('pg_catalog', 'information_schema')
    and n.nspname !~ '^pg_toast'
    and t.typtype in ('c', 'd', 'e', 'r', 'm')
    and pg_get_userbyid(t.typowner) <> :'target_role'

  union all

  select 'extension', e.extname
  from pg_extension e
  where e.extname <> 'plpgsql'
    and pg_get_userbyid(e.extowner) <> :'target_role'
)
select count(*) from violations;
SQL
  } | docker run --rm -i --network "$TARGET_DOCKER_NETWORK" "$PG_CLIENT_IMAGE" \
    sh -ceu '
      IFS= read -r dsn
      IFS= read -r admin_password
      export PGPASSWORD=$admin_password
      exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 -A -t -v target_role="$1"
    ' sh "$TARGET_ROLE"
}

staging_psql() {
  local database=$1
  local sql=$2
  local database_url
  database_url=$(database_url_for "$TARGET_ADMIN_URL" "$database")

  {
    printf '%s\n' "$database_url"
    printf '%s\n' "$TARGET_ADMIN_PASSWORD"
    printf '%s\n' "$sql"
  } | docker run --rm -i --network "$TARGET_DOCKER_NETWORK" "$PG_CLIENT_IMAGE" \
    sh -ceu '
      IFS= read -r dsn
      IFS= read -r admin_password
      export PGPASSWORD=$admin_password
      exec psql "$dsn" -X -q -v ON_ERROR_STOP=1 -A -t
    '
}

terminate_database_connections() {
  local database=$1

target_admin_psql \
    "select pg_terminate_backend(pid) from pg_stat_activity where datname = '$database' and pid <> pg_backend_pid();" \
    >/dev/null
}

database_name_for_oid() {
  local database_oid=$1

  target_admin_psql \
    "select datname from pg_database where oid = $database_oid;"
}

drop_database_if_exists() {
  local database=$1

  terminate_database_connections "$database"
  target_admin_psql "drop database if exists \"$database\" with (force);" >/dev/null
}

main() {
require_command docker
require_command mktemp
require_command cmp
require_command date
require_command diff
require_command sed
require_command tr
require_command wc

case "$MIGRATION_EXECUTE" in
  yes | no) ;;
  *) die "MIGRATION_EXECUTE must be yes or no" ;;
esac

if [ "$MIGRATION_EXECUTE" = yes ]; then
  require_command flock
  exec 9>"$MIGRATION_LOCK_FILE" \
    || die "cannot open migration lock file: $MIGRATION_LOCK_FILE"
  flock -n 9 \
    || die "another open-newapi migration is already running on this host"
  log "exclusive migration lock acquired"
fi

require_postgresql_url SOURCE_DATABASE_URL "$SOURCE_DATABASE_URL"
require_postgresql_url TARGET_DATABASE_URL "$TARGET_DATABASE_URL"
require_postgresql_url TARGET_ADMIN_URL "$TARGET_ADMIN_URL"
require_sslmode TARGET_DATABASE_URL "$TARGET_DATABASE_URL"
require_sslmode TARGET_ADMIN_URL "$TARGET_ADMIN_URL"
[ "$(database_name_from_url "$SOURCE_DATABASE_URL")" = "$SOURCE_DATABASE" ] \
  || die "SOURCE_DATABASE_URL must select $SOURCE_DATABASE"
[ "$(database_name_from_url "$TARGET_DATABASE_URL")" = "$TARGET_DATABASE" ] \
  || die "TARGET_DATABASE_URL must select $TARGET_DATABASE"
[ "$(database_name_from_url "$TARGET_ADMIN_URL")" = "$TARGET_ADMIN_DATABASE" ] \
  || die "TARGET_ADMIN_URL must select $TARGET_ADMIN_DATABASE"
[ "$(host_from_url "$TARGET_DATABASE_URL")" = "$EXPECTED_TARGET_HOST" ] \
  || die "TARGET_DATABASE_URL must use $EXPECTED_TARGET_HOST"
[ "$(host_from_url "$TARGET_ADMIN_URL")" = "$EXPECTED_TARGET_HOST" ] \
  || die "TARGET_ADMIN_URL must use $EXPECTED_TARGET_HOST"
[ "$(username_from_url "$TARGET_ADMIN_URL")" = "$TARGET_ADMIN_ROLE" ] \
  || die "TARGET_ADMIN_URL must use role $TARGET_ADMIN_ROLE"
[[ "$TARGET_ADMIN_PASSWORD" != *$'\n'* ]] \
  || die "TARGET_ADMIN_PASSWORD must not contain a newline"
if url_embeds_password "$TARGET_ADMIN_URL"; then
  die "TARGET_ADMIN_URL must not embed a password; use TARGET_ADMIN_PASSWORD"
fi
if ! url_embeds_password "$TARGET_DATABASE_URL"; then
  die "TARGET_DATABASE_URL must include the application role credential"
fi
if ! url_embeds_password "$SOURCE_DATABASE_URL"; then
  die "SOURCE_DATABASE_URL must include the source role credential"
fi
[[ -n "$TARGET_ADMIN_PASSWORD" ]] \
  || die "TARGET_ADMIN_PASSWORD is required"
[[ "$TARGET_ROLE_PASSWORD" != *$'\n'* ]] \
  || die "TARGET_ROLE_PASSWORD must not contain a newline"
[ -n "$TARGET_ROLE_PASSWORD" ] || die "TARGET_ROLE_PASSWORD must not be empty"

docker network inspect "$SOURCE_DOCKER_NETWORK" >/dev/null 2>&1 \
  || die "source Docker network does not exist: $SOURCE_DOCKER_NETWORK"
docker network inspect "$TARGET_DOCKER_NETWORK" >/dev/null 2>&1 \
  || die "target Docker network does not exist: $TARGET_DOCKER_NETWORK"

docker image inspect "$PG_CLIENT_IMAGE" >/dev/null 2>&1 \
  || docker pull "$PG_CLIENT_IMAGE" >/dev/null
client_major=$(
  docker run --rm "$PG_CLIENT_IMAGE" pg_dump --version \
    | sed -E 's/.* ([0-9]+)(\..*)?$/\1/'
)
[ "$client_major" = 17 ] \
  || die "PG_CLIENT_IMAGE must provide PostgreSQL 17 clients (found major $client_major)"

source_database=$(source_psql 'select current_database();')
[ "$source_database" = "$SOURCE_DATABASE" ] \
  || die "source URL resolved to unexpected database: $source_database"
source_version=$(source_psql "select current_setting('server_version_num')::integer;")
[ "$source_version" -ge 160000 ] && [ "$source_version" -lt 170000 ] \
  || die "source must be PostgreSQL 16 (server_version_num=$source_version)"

target_admin_database=$(target_admin_psql 'select current_database();')
[ "$target_admin_database" != "$TARGET_DATABASE" ] \
  || die "TARGET_ADMIN_URL must connect to a maintenance database, not $TARGET_DATABASE"
target_admin_can_manage=$(target_admin_psql \
  'select rolcreatedb and rolcreaterole from pg_roles where rolname = current_user;')
[ "$target_admin_can_manage" = t ] \
  || die "TARGET_ADMIN_URL must authenticate as a role with CREATEDB and CREATEROLE"
target_version=$(target_admin_psql "select current_setting('server_version_num')::integer;")
[ "$target_version" -ge 170000 ] && [ "$target_version" -lt 180000 ] \
  || die "target RDS server must be PostgreSQL 17 (server_version_num=$target_version)"
target_admin_endpoint=$(target_admin_psql \
  "select coalesce(inet_server_addr()::text, 'local') || ':' || inet_server_port();")

source_system_id=$(source_psql 'select system_identifier from pg_control_system();')
target_system_id=$(target_admin_psql 'select system_identifier from pg_control_system();')
[ "$source_system_id" != "$target_system_id" ] \
  || die "source and target resolve to the same PostgreSQL cluster"

source_connections=$(source_psql \
  'select count(*) from pg_stat_activity where datname = current_database() and pid <> pg_backend_pid();')
[ "$source_connections" -eq 0 ] \
  || die "source database has $source_connections other connection(s); stop source writers first"

if [ "$(target_database_exists "$TARGET_DATABASE")" = t ]; then
  target_connections=$(target_admin_psql \
    "select count(*) from pg_stat_activity where datname = '$TARGET_DATABASE';")
  [ "$target_connections" -eq 0 ] \
    || die "target database has $target_connections connection(s); stop open-newapi first"
fi

WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/open-newapi-migration.XXXXXX")
chmod 700 "$WORK_DIR"
SOURCE_COUNTS="$WORK_DIR/source-row-counts.tsv"
TARGET_COUNTS="$WORK_DIR/target-row-counts.tsv"
DUMP_FILE="$WORK_DIR/source.dump"

timestamp=$(date -u +%Y%m%dT%H%M%SZ)
STAGING_DATABASE="${TARGET_DATABASE}_staging_${timestamp}_$$"
BACKUP_DATABASE="${TARGET_DATABASE}_backup_${timestamp}_$$"

ORIGINAL_TARGET_OID=
STAGING_DATABASE_OID=
migration_complete=no

rollback_failed_migration() {
  local original_name
  local staging_name

  [ "$MIGRATION_EXECUTE" = yes ] || return 0
  [ "$migration_complete" = no ] || return 0

  log "migration failed; attempting automatic target rollback"

  if [ -z "$ORIGINAL_TARGET_OID" ] || [ -z "$STAGING_DATABASE_OID" ]; then
    if [ "$(target_database_exists "$TARGET_DATABASE" 2>/dev/null || true)" = t ]; then
      target_admin_psql \
        "alter database \"$TARGET_DATABASE\" with allow_connections true;" >/dev/null 2>&1 || true
    fi
    if [ "$(target_database_exists "$STAGING_DATABASE" 2>/dev/null || true)" = t ]; then
      drop_database_if_exists "$STAGING_DATABASE" || true
    fi
    return 0
  fi

  original_name=$(database_name_for_oid "$ORIGINAL_TARGET_OID" 2>/dev/null || true)
  staging_name=$(database_name_for_oid "$STAGING_DATABASE_OID" 2>/dev/null || true)

  if [ "$original_name" = "$TARGET_DATABASE" ]; then
    target_admin_psql \
      "alter database \"$TARGET_DATABASE\" with allow_connections true;" >/dev/null 2>&1 || true
    if [ "$staging_name" = "$STAGING_DATABASE" ]; then
      drop_database_if_exists "$STAGING_DATABASE" || true
    elif [ -n "$staging_name" ]; then
      log "ERROR: staging database has unexpected name $staging_name; left untouched" >&2
    fi
    log "automatic rollback confirmed $TARGET_DATABASE"
    return 0
  fi

  if [ "$original_name" != "$BACKUP_DATABASE" ]; then
    log "ERROR: original target OID has unexpected name ${original_name:-missing}; manual recovery required" >&2
    return 0
  fi

  if [ "$staging_name" = "$TARGET_DATABASE" ]; then
    target_admin_psql \
      "alter database \"$TARGET_DATABASE\" with allow_connections false;" >/dev/null 2>&1 || true
    terminate_database_connections "$TARGET_DATABASE" || true
    if ! target_admin_psql \
      "alter database \"$TARGET_DATABASE\" rename to \"$STAGING_DATABASE\";" >/dev/null 2>&1; then
      log "ERROR: could not move failed promoted database aside; manual recovery required" >&2
      return 0
    fi
    staging_name=$STAGING_DATABASE
  elif [ "$staging_name" != "$STAGING_DATABASE" ] && [ -n "$staging_name" ]; then
    log "ERROR: staging OID has unexpected name $staging_name; manual recovery required" >&2
    return 0
  fi

  if ! target_admin_psql \
    "alter database \"$BACKUP_DATABASE\" rename to \"$TARGET_DATABASE\";" >/dev/null 2>&1; then
    log "ERROR: automatic rollback could not restore $BACKUP_DATABASE" >&2
    return 0
  fi
  target_admin_psql \
    "alter database \"$TARGET_DATABASE\" with allow_connections true;" >/dev/null 2>&1 || true
  if [ "$staging_name" = "$STAGING_DATABASE" ]; then
    drop_database_if_exists "$STAGING_DATABASE" || true
  fi
  log "automatic rollback restored $TARGET_DATABASE"
}

cleanup() {
  local status=$?
  trap - EXIT
  rollback_failed_migration
  rm -rf -- "$WORK_DIR"
  exit "$status"
}
trap cleanup EXIT

log "dumping PostgreSQL 16 source with PostgreSQL 17 pg_dump"
{
  printf '%s\n' "$SOURCE_DATABASE_URL"
} | docker run --rm -i --network "$SOURCE_DOCKER_NETWORK" \
  -v "$WORK_DIR:/work" "$PG_CLIENT_IMAGE" \
  sh -ceu '
    IFS= read -r dsn
    exec pg_dump "$dsn" \
      --format=custom \
      --compress=6 \
      --no-owner \
      --no-privileges \
      --file=/work/source.dump
  '
[ -s "$DUMP_FILE" ] || die "source dump is empty"

write_row_counts "$SOURCE_DOCKER_NETWORK" "$SOURCE_DATABASE_URL" "$SOURCE_COUNTS"
source_table_count=$(wc -l <"$SOURCE_COUNTS" | tr -d ' ')
[ "$source_table_count" -gt 0 ] || die "source database has no user tables"
source_connections_after_dump=$(source_psql \
  'select count(*) from pg_stat_activity where datname = current_database() and pid <> pg_backend_pid();')
[ "$source_connections_after_dump" -eq 0 ] \
  || die "source database gained a connection during export; discard this snapshot"
log "source snapshot ready: tables=$source_table_count"

if [ "$MIGRATION_EXECUTE" = no ]; then
  migration_complete=yes
  log "preflight completed; target was not modified (set MIGRATION_EXECUTE=yes to migrate)"
  exit 0
fi

create_target_role_and_database
target_role_is_safe=$(target_admin_psql \
  "select rolcanlogin and not rolsuper and not rolcreatedb and not rolcreaterole and not rolreplication and not rolbypassrls from pg_roles where rolname = '$TARGET_ROLE';")
[ "$target_role_is_safe" = t ] \
  || die "target role must be LOGIN, NOSUPERUSER, NOCREATEDB, NOCREATEROLE, NOREPLICATION, and NOBYPASSRLS"
target_app_database=$(target_database_psql 'select current_database();')
[ "$target_app_database" = "$TARGET_DATABASE" ] \
  || die "target URL resolved to unexpected database: $target_app_database"
target_app_user=$(target_database_psql 'select current_user;')
[ "$target_app_user" = "$TARGET_ROLE" ] \
  || die "target URL authenticated as unexpected role: $target_app_user"
target_app_endpoint=$(target_database_psql \
  "select coalesce(inet_server_addr()::text, 'local') || ':' || inet_server_port();")
[ "$target_app_endpoint" = "$target_admin_endpoint" ] \
  || die "TARGET_DATABASE_URL and TARGET_ADMIN_URL resolve to different server endpoints"
target_connections=$(target_admin_psql \
  "select count(*) from pg_stat_activity where datname = '$TARGET_DATABASE';")
[ "$target_connections" -eq 0 ] \
  || die "target database gained $target_connections connection(s); refusing to continue"

[ "$(target_database_exists "$STAGING_DATABASE")" = f ] \
  || die "staging database already exists: $STAGING_DATABASE"
[ "$(target_database_exists "$BACKUP_DATABASE")" = f ] \
  || die "backup database already exists: $BACKUP_DATABASE"

create_staging_database "$STAGING_DATABASE"
staging_psql "$STAGING_DATABASE" \
  "alter schema public owner to \"$TARGET_ROLE\";" >/dev/null
ORIGINAL_TARGET_OID=$(target_admin_psql \
  "select oid from pg_database where datname = '$TARGET_DATABASE';")
STAGING_DATABASE_OID=$(target_admin_psql \
  "select oid from pg_database where datname = '$STAGING_DATABASE';")
[ -n "$ORIGINAL_TARGET_OID" ] && [ -n "$STAGING_DATABASE_OID" ] \
  || die "could not capture database identities before cutover"
log "restoring source snapshot into temporary database $STAGING_DATABASE"
restore_staging_database "$STAGING_DATABASE"

staging_url=$(database_url_for "$TARGET_DATABASE_URL" "$STAGING_DATABASE")
write_row_counts "$TARGET_DOCKER_NETWORK" "$staging_url" "$TARGET_COUNTS"
if ! cmp -s "$SOURCE_COUNTS" "$TARGET_COUNTS"; then
  diff -u "$SOURCE_COUNTS" "$TARGET_COUNTS" || true
  die "staging row counts do not match source"
fi

ownership_violations=$(ownership_violation_count "$STAGING_DATABASE")
[ "$ownership_violations" -eq 0 ] \
  || die "staging database has $ownership_violations object(s) not owned by $TARGET_ROLE"
staging_owner=$(staging_psql "$STAGING_DATABASE" \
  "select pg_get_userbyid(datdba) from pg_database where datname = current_database();")
[ "$staging_owner" = "$TARGET_ROLE" ] \
  || die "staging database owner is $staging_owner, expected $TARGET_ROLE"
log "staging verified: tables=$source_table_count ownership=$TARGET_ROLE"

target_admin_psql \
  "alter database \"$TARGET_DATABASE\" with allow_connections false;" >/dev/null
terminate_database_connections "$TARGET_DATABASE"
target_admin_psql \
  "alter database \"$TARGET_DATABASE\" rename to \"$BACKUP_DATABASE\";" >/dev/null

target_admin_psql \
  "alter database \"$STAGING_DATABASE\" rename to \"$TARGET_DATABASE\";" >/dev/null
target_admin_psql \
  "alter database \"$TARGET_DATABASE\" with allow_connections true;" >/dev/null

target_identity=$(target_database_psql \
  "select current_database() || '|' || current_user || '|' || pg_get_userbyid(datdba) from pg_database where datname = current_database();")
[ "$target_identity" = "$TARGET_DATABASE|$TARGET_ROLE|$TARGET_ROLE" ] \
  || die "promoted target identity is unexpected: $target_identity"
write_row_counts "$TARGET_DOCKER_NETWORK" "$TARGET_DATABASE_URL" "$TARGET_COUNTS"
if ! cmp -s "$SOURCE_COUNTS" "$TARGET_COUNTS"; then
  diff -u "$SOURCE_COUNTS" "$TARGET_COUNTS" || true
  die "promoted target row counts do not match source"
fi

migration_complete=yes
log "migration complete: target=$TARGET_DATABASE backup=$BACKUP_DATABASE tables=$source_table_count"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
