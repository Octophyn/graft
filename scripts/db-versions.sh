#!/usr/bin/env bash
# Run the database-facing integration tests against other Postgres and MySQL
# versions than the ones scripts/services.sh starts (Postgres 17, MySQL 8.4).
#
#   scripts/db-versions.sh              # every pair below
#   scripts/db-versions.sh 16 9         # one pair: Postgres 16 with MySQL 9
#
# Each pair runs in containers of its own, on ports of its own, removed
# afterwards; the services of scripts/services.sh are left alone. The tests
# are those of the db, jobs, tenancy and security-store suites, run on both
# engines, plus the outbox suite on MySQL.
set -euo pipefail

PAIRS=("15 8.0" "16 9" "18 8.4")
(( $# == 2 )) && PAIRS=("$1 $2")
# Below the kernel's ephemeral range (32768-60999), so no outgoing connection
# can be holding them when the containers start.
PG_PORT=${GRAFT_IT_VERSIONS_PG_PORT:-25442}
MY_PORT=${GRAFT_IT_VERSIONS_MYSQL_PORT:-23316}
TESTS='^(TestRepositoryCRUD|TestTransactions|TestRetryOnRealSerializationConflict|TestMigrationsUpStatusDown|TestMigrationFailureRollback|TestConcurrentMigrationStart|TestStartFailsWhenDatabaseUnreachable|TestMigrationFailureLeavesDirtyOnlyWhereDDLIsNotTransactional|TestNoTransactionDirectivePostgres|TestMigrationLockTimeout|TestSchemaDriftOnRealDatabases|TestCheckModeStartup|TestHistoryTableWrittenByAnEarlierVersion|TestMySQLMultiStatementHint|TestMigrateToolOnRealDatabases|TestSQLSecurityStoresMeetTheirContracts|TestJobs.*|TestDatabasePerTenant|TestTenantColumnOnRealDatabases|TestDatabaseRestartUnderLoad)$'

cd "$(git rev-parse --show-toplevel)"
cleanup() { podman rm -f graft-it-ver-postgres graft-it-ver-mysql >/dev/null 2>&1 || true; }
trap cleanup EXIT

wait_for() { # description command...
  local what=$1; shift
  for _ in $(seq 1 180); do
    if timeout 10 "$@" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "  TIMEOUT waiting for $what" >&2; return 1
}

status=0
for pair in "${PAIRS[@]}"; do
  read -r pg my <<<"$pair"
  echo "== Postgres $pg, MySQL $my"
  cleanup
  podman run -d --name graft-it-ver-postgres -p 127.0.0.1:$PG_PORT:5432 -e POSTGRES_PASSWORD=graft -e POSTGRES_USER=graft \
    -e POSTGRES_DB=graft "docker.io/library/postgres:$pg-alpine" >/dev/null
  podman run -d --name graft-it-ver-mysql -p 127.0.0.1:$MY_PORT:3306 -e MYSQL_ROOT_PASSWORD=graft -e MYSQL_DATABASE=graft \
    "docker.io/library/mysql:$my" >/dev/null
  wait_for "postgres $pg" podman exec graft-it-ver-postgres pg_isready -U graft
  wait_for "mysql $my" podman exec graft-it-ver-mysql mysqladmin ping -h 127.0.0.1 -pgraft --silent
  echo "   $(podman exec graft-it-ver-postgres postgres --version) / $(podman exec graft-it-ver-mysql mysqld --version | awk '{print $1, $2, $3}')"
  pg_dsn="postgres://graft:graft@127.0.0.1:$PG_PORT/graft?sslmode=disable"
  my_dsn="root:graft@tcp(127.0.0.1:$MY_PORT)/graft?parseTime=true&multiStatements=true"
  # The restart test kills these containers by name.
  if ! (cd integration && GRAFT_IT_REQUIRED=1 GRAFT_IT_PG_DSN="$pg_dsn" GRAFT_IT_MYSQL_DSN="$my_dsn" \
        GRAFT_IT_PG_CONTAINER=graft-it-ver-postgres GRAFT_IT_MYSQL_CONTAINER=graft-it-ver-mysql \
        go test -race -count=1 -timeout 20m -run "$TESTS" .); then
    status=1
  fi
  if ! (cd outbox && GRAFT_OUTBOX_MYSQL_DSN="$my_dsn" go test -race -count=1 .); then
    status=1
  fi
done
exit $status
