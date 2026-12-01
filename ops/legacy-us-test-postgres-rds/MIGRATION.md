# open-newapi Test PostgreSQL 16 to RDS PostgreSQL 17 migration

This runbook covers only the `open_newapi` database slice of the Aibrary Test
PostgreSQL migration:

- source: the retained PostgreSQL 16 `pgvector` container on the US Test host;
- target: Amazon RDS `aibrary-pg-test`, PostgreSQL 17;
- application role/database: `open_newapi` / `open_newapi`;
- transport: TCP 5432 with `sslmode=require` on every RDS connection.

The leader/operator owns AWS changes, credential access, dumps/restores, service
cutover, and live verification. Repository validation must not contact AWS.

## Safety contract

`migrate.sh` is fail-closed and defaults to `MIGRATION_EXECUTE=no`. The default
run validates both endpoints, creates a temporary local dump and row-count
manifest, and makes no target changes. `MIGRATION_EXECUTE=yes` is required for
role/database creation, restore, and database renames.

The script:

1. requires every connection URL and password through the process environment;
2. contains no credential defaults;
3. requires PostgreSQL 17 client tools;
4. requires a PostgreSQL 16 source and PostgreSQL 17 RDS target;
5. requires `sslmode=require` in both target URLs and preserves query parameters
   when deriving staging/backup database URLs;
6. accepts the RDS master capability contract (`CREATEDB` and `CREATEROLE`);
7. refuses to continue while source or target application sessions exist;
8. restores into a timestamped staging database, compares every user-table row
   count, verifies ownership, and only then promotes it;
9. attempts to restore the original target name after an interrupted executing
   run and retains successful backup databases for operator rollback.

Do not enable shell tracing, put secrets on command lines, commit an operator
env file, or print URL/password values to logs or team messages.

## Prerequisites

- Run only from the authorized US Test deployment host checkout.
- Keep the source PostgreSQL 16 container running on `shared-network`.
- Stop every writer using the source `open_newapi` database before preflight.
- Ensure Docker, Bash, `flock`, `cmp`, `date`, `diff`, `mktemp`, `sed`, `tr`, and
  `wc` are installed.
- Ensure `postgres:17-alpine` is available or pullable.
- Obtain the RDS master password from its approved managed secret without
  printing it. The master username is `postgres`; the password must not be
  embedded in `TARGET_ADMIN_URL`.
- Preserve the existing `open_newapi` application-role password.

Executing runs use `/run/lock/open-newapi-migration.lock`. Prepare it once:

```bash
sudo install -d -m 0755 /run/lock
sudo touch /run/lock/open-newapi-migration.lock
sudo chown "$(id -u):$(id -g)" /run/lock/open-newapi-migration.lock
sudo chmod 0600 /run/lock/open-newapi-migration.lock
```

## Required environment

Create `/run/secrets/open-newapi-rds-migration.env` outside the repository with
mode `0600`. Values below are placeholders; load real values only from approved
secret sources.

```dotenv
SOURCE_DATABASE_URL=postgresql://<source-role>:<source-password>@pgvector:5432/open_newapi
TARGET_DATABASE_URL=postgresql://open_newapi:<application-role-password>@aibrary-pg-test.cwnwouqsosgq.us-east-1.rds.amazonaws.com:5432/open_newapi?sslmode=require
TARGET_ADMIN_URL=postgresql://postgres@aibrary-pg-test.cwnwouqsosgq.us-east-1.rds.amazonaws.com:5432/postgres?sslmode=require
TARGET_ADMIN_PASSWORD=<managed-rds-master-password>
TARGET_ROLE_PASSWORD=<existing-open-newapi-role-password>
SOURCE_DOCKER_NETWORK=shared-network
TARGET_DOCKER_NETWORK=shared-network
PG_CLIENT_IMAGE=postgres:17-alpine
```

`TARGET_DATABASE_URL` and `SOURCE_DATABASE_URL` must contain their application
credentials because their client calls do not use separate password variables.
`TARGET_ADMIN_URL` must not contain a password; the script passes
`TARGET_ADMIN_PASSWORD` through stdin to the client container.

Load the file without echoing it:

```bash
umask 077
SECRET_FILE=/run/secrets/open-newapi-rds-migration.env
test -f "$SECRET_FILE"
test ! -L "$SECRET_FILE"
test "$(stat -c '%a' "$SECRET_FILE")" = 600
test "$(stat -c '%u' "$SECRET_FILE")" = "$(id -u)"
set -a
. "$SECRET_FILE"
set +a
```

## Preflight

Confirm the source network and stop `open-newapi` plus any remaining source
writer. Do not stop the source database container.

```bash
cd /www/devops
docker network inspect shared-network >/dev/null
docker compose -f deployments/test/open-newapi/docker-compose.yaml stop open-newapi
deployments/test/open-newapi/migrations/migrate.sh
```

Success ends with:

```text
[open-newapi-migration] preflight completed; target was not modified (set MIGRATION_EXECUTE=yes to migrate)
```

The preflight must confirm:

- source database/user resolves to the expected PostgreSQL 16 cluster;
- target admin URL resolves to a different PostgreSQL 17 cluster;
- both RDS URLs use SSL;
- the RDS admin role has `CREATEDB` and `CREATEROLE`;
- source and target business connection counts are zero;
- the local dump is non-empty and contains user tables.

## Execute

Only after the preflight and leader approval:

```bash
set -o pipefail
MIGRATION_EXECUTE=yes \
  deployments/test/open-newapi/migrations/migrate.sh \
  2>&1 | tee /var/tmp/open-newapi-rds-migration.log
test "${PIPESTATUS[0]}" -eq 0
```

The final line reports the retained backup database name. Keep that database,
the source container/volume, and the verified dump evidence for the agreed
rollback window.

## Independent verification

Keep applications stopped while the leader verifies, without printing DSNs:

- `current_database()` is `open_newapi`;
- `current_user` and database owner are `open_newapi`;
- `server_version_num` is PostgreSQL 17 on the target;
- `pg_stat_ssl.ssl` is true for the verification session;
- source/staging/promoted user-table row-count manifests are identical;
- the target role remains LOGIN, NOSUPERUSER, NOCREATEDB, NOCREATEROLE,
  NOREPLICATION, and NOBYPASSRLS;
- no unexpected target or source writer sessions appeared during the snapshot.

After verification, confirm `deployments/test/open-newapi/.env` targets
`aibrary-pg-test` with `sslmode=require`, then start only `open-newapi` and check
its Compose status, recent logs, and `/api/status` health endpoint.

## Rollback

If cutover validation fails:

1. stop `open-newapi`;
2. keep the source database and dump evidence intact;
3. use the exact backup database name printed by `migrate.sh`;
4. with the same managed RDS admin credential, disable connections to the failed
   target, rename it aside, rename the retained backup to `open_newapi`, and
   re-enable connections;
5. verify row counts and SSL before restarting any application.

Never delete the failed forward database, retained backup, source volume, or
dumps until the incident and rollback window are closed.
