#!/usr/bin/env bash
# Real backing services for the integration tests, run with podman.
#
#   scripts/services.sh up      # start postgres, mysql, redis (+ cluster, sentinel), kafka, nats (+ a TLS nats), otel collector, keycloak
#   scripts/services.sh down    # stop and remove them
#   scripts/services.sh env     # print the GRAFT_IT_* variables the tests read
#   scripts/services.sh status
#
# Containers are named graft-it-* and bind 127.0.0.1 only. Credentials are
# throwaway test values. `up` also writes a throwaway CA and certificates
# (scripts/.it-certs, gitignored) for the TLS listeners: Postgres with ssl on,
# Redis on a TLS port that requires client certificates, MySQL with TLS, Kafka
# on a SASL_SSL listener (PLAIN for user graft, SCRAM-SHA-512 for users the
# tests create, OAUTHBEARER with tokens from Keycloak) and a NATS with TLS,
# client verification and a user and password. The Redis Cluster (3 masters)
# and Sentinel (a master and one sentinel) use host networking so the
# addresses they announce are the ones clients dial. A 3-broker Kafka cluster
# (KRaft, replication factor 3, min.insync.replicas 2) and a 3-node NATS
# JetStream cluster run on the graft-it network, for tests that kill a node.
set -euo pipefail

PG_PORT=${GRAFT_IT_PG_PORT:-55432}
MY_PORT=${GRAFT_IT_MYSQL_PORT:-53306}
REDIS_PORT=${GRAFT_IT_REDIS_PORT:-56379}
KAFKA_PORT=${GRAFT_IT_KAFKA_PORT:-59092}
NATS_PORT=${GRAFT_IT_NATS_PORT:-54222}
OTLP_PORT=${GRAFT_IT_OTLP_PORT:-54318}
KC_PORT=${GRAFT_IT_KEYCLOAK_PORT:-58180}
REDIS_TLS_PORT=${GRAFT_IT_REDIS_TLS_PORT:-56380}
KAFKA_SASL_PORT=${GRAFT_IT_KAFKA_SASL_PORT:-59094}
NATS_TLS_PORT=${GRAFT_IT_NATS_TLS_PORT:-54223}
REDIS_CLUSTER_PORTS=${GRAFT_IT_REDIS_CLUSTER_PORTS:-47001 47002 47003} # cluster bus: port + 10000
REDIS_SENTINEL_MASTER_PORT=${GRAFT_IT_REDIS_SENTINEL_MASTER_PORT:-57010}
REDIS_SENTINEL_PORT=${GRAFT_IT_REDIS_SENTINEL_PORT:-57020}
KAFKA_CLUSTER_PORTS=${GRAFT_IT_KAFKA_CLUSTER_PORTS:-59101 59102 59103}
NATS_CLUSTER_PORTS=${GRAFT_IT_NATS_CLUSTER_PORTS:-54231 54232 54233}
CERTS=${GRAFT_IT_CERTS:-$(cd "$(dirname "$0")" && pwd)/.it-certs}
IMG_PG=${IMG_PG:-docker.io/library/postgres:17-alpine}
IMG_MY=${IMG_MY:-docker.io/library/mysql:8.4}
IMG_REDIS=${IMG_REDIS:-docker.io/library/redis:7-alpine}
IMG_KAFKA=${IMG_KAFKA:-docker.io/apache/kafka:3.9.0}
IMG_NATS=${IMG_NATS:-docker.io/library/nats:2.10-alpine}
IMG_OTEL=${IMG_OTEL:-docker.io/otel/opentelemetry-collector:latest}
IMG_KC=${IMG_KC:-quay.io/keycloak/keycloak:26.0}

run() { # name args...
  local name=$1; shift
  podman rm -f "$name" >/dev/null 2>&1 || true
  podman run -d --name "$name" "$@" >/dev/null
}

# certs writes a CA, a server certificate for 127.0.0.1/localhost and a client
# certificate, plus what Kafka's image wants (a PKCS#12 keystore and its
# password). The files are world-readable: the services run as
# their own users inside the containers, and the keys are throwaway.
certs() {
  # Mounted into several containers: the SELinux label must be shared
  # (":z"); a private one (":Z") would lock out every container but the last.
  rm -rf "$CERTS"; mkdir -p "$CERTS"
  (
    cd "$CERTS"
    key() { openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1" 2>/dev/null; }
    key ca-key.pem
    openssl req -x509 -new -key ca-key.pem -subj "/CN=graft-it CA" -days 30 -out ca.pem 2>/dev/null
    for n in server client; do
      key $n-key.pem
      openssl req -new -key $n-key.pem -subj "/CN=$n" -out $n.csr 2>/dev/null
      if [[ $n == server ]]; then
        printf 'subjectAltName=IP:127.0.0.1,DNS:localhost\nextendedKeyUsage=serverAuth\n' > ext
      else
        printf 'extendedKeyUsage=clientAuth\n' > ext
      fi
      openssl x509 -req -in $n.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial -days 30 -extfile ext -out $n.pem 2>/dev/null
    done
    openssl pkcs12 -export -in server.pem -inkey server-key.pem -certfile ca.pem -name kafka -passout pass:graft-it -out kafka.p12
    printf graft-it > kafka-pass
    cat > nats.conf <<'NATS'
port: 4222
tls { cert_file: "/certs/server.pem", key_file: "/certs/server-key.pem", ca_file: "/certs/ca.pem", verify: true }
authorization { user: graft, password: graft-secret }
jetstream { store_dir: "/tmp/js" }
NATS
    rm -f ./*.csr ext ca.srl
    chmod 644 ./*
  )
}

wait_for() { # description command...
  local what=$1; shift
  for _ in $(seq 1 180); do
    if timeout 10 "$@" >/dev/null 2>&1; then echo "  ready: $what"; return 0; fi
    sleep 1
  done
  echo "  TIMEOUT waiting for $what" >&2; return 1
}

up() {
  certs
  # Identity provider: realm "graft" from keycloak-realm.json (clients graft-it, graft-api and
  # graft-web, which logs user alice in with the authorization code flow and PKCE).
  # Started first: Kafka fetches its signing keys to validate OAUTHBEARER tokens,
  # over a network the two share (Keycloak's published port is on the host's
  # loopback, which containers cannot reach).
  podman network exists graft-it || podman network create graft-it >/dev/null
  run graft-it-keycloak --network graft-it -p 127.0.0.1:$KC_PORT:8080 -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
    -e KC_HEALTH_ENABLED=true -v "$(cd "$(dirname "$0")" && pwd)/keycloak-realm.json:/opt/keycloak/data/import/graft.json:ro,Z" \
    "$IMG_KC" start-dev --import-realm --hostname=http://127.0.0.1:$KC_PORT
  # Postgres insists its key is private to it: copy it in as its own, then start.
  run graft-it-postgres -p 127.0.0.1:$PG_PORT:5432 -e POSTGRES_PASSWORD=graft -e POSTGRES_USER=graft -e POSTGRES_DB=graft \
    -v "$CERTS:/certs:ro,z" --entrypoint sh "$IMG_PG" -c \
    'install -o postgres -m 600 /certs/server-key.pem /tmp/server.key && exec docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/certs/server.pem -c ssl_key_file=/tmp/server.key' 
  run graft-it-mysql -p 127.0.0.1:$MY_PORT:3306 -e MYSQL_ROOT_PASSWORD=graft -e MYSQL_DATABASE=graft -v "$CERTS:/certs:ro,z" "$IMG_MY" \
    --ssl-ca=/certs/ca.pem --ssl-cert=/certs/server.pem --ssl-key=/certs/server-key.pem
  for p in $REDIS_CLUSTER_PORTS; do
    run graft-it-redis-c$p --network=host "$IMG_REDIS" redis-server --bind 127.0.0.1 --port $p --cluster-enabled yes \
      --cluster-config-file /tmp/nodes.conf --appendonly no --save ""
  done
  run graft-it-redis-sm --network=host "$IMG_REDIS" redis-server --bind 127.0.0.1 --port $REDIS_SENTINEL_MASTER_PORT --save ""
  run graft-it-redis-sentinel --network=host --entrypoint sh "$IMG_REDIS" -c \
    "printf 'port $REDIS_SENTINEL_PORT\nbind 127.0.0.1\nsentinel monitor graft 127.0.0.1 $REDIS_SENTINEL_MASTER_PORT 1\n' > /tmp/s.conf && exec redis-server /tmp/s.conf --sentinel"
  run graft-it-redis -p 127.0.0.1:$REDIS_PORT:6379 -p 127.0.0.1:$REDIS_TLS_PORT:6380 -v "$CERTS:/certs:ro,z" "$IMG_REDIS" \
    redis-server --port 6379 --tls-port 6380 --tls-cert-file /certs/server.pem --tls-key-file /certs/server-key.pem \
    --tls-ca-cert-file /certs/ca.pem --tls-auth-clients yes
  wait_for keycloak curl -sf "http://127.0.0.1:$KC_PORT/realms/graft/.well-known/openid-configuration"
  local jwks="http://graft-it-keycloak:8080/realms/graft/protocol/openid-connect/certs"
  run graft-it-kafka --network graft-it -p 127.0.0.1:$KAFKA_PORT:9092 -p 127.0.0.1:$KAFKA_SASL_PORT:9094 -v "$CERTS:/etc/kafka/secrets:ro,z" \
    -e KAFKA_NODE_ID=1 -e KAFKA_PROCESS_ROLES=broker,controller \
    -e KAFKA_LISTENERS=PLAINTEXT://:9092,CONTROLLER://:9093,SASL_SSL://:9094 \
    -e KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://127.0.0.1:$KAFKA_PORT,SASL_SSL://127.0.0.1:$KAFKA_SASL_PORT \
    -e KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER \
    -e KAFKA_LISTENER_SECURITY_PROTOCOL_MAP=CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT,SASL_SSL:SASL_SSL \
    -e KAFKA_SASL_ENABLED_MECHANISMS=PLAIN,SCRAM-SHA-512,OAUTHBEARER \
    -e KAFKA_OPTS="-Dorg.apache.kafka.sasl.oauthbearer.allowed.urls=$jwks" \
    -e KAFKA_LISTENER_NAME_SASL__SSL_PLAIN_SASL_JAAS_CONFIG='org.apache.kafka.common.security.plain.PlainLoginModule required user_graft="graft-secret";' \
    -e KAFKA_LISTENER_NAME_SASL__SSL_SCRAM___SHA___512_SASL_JAAS_CONFIG='org.apache.kafka.common.security.scram.ScramLoginModule required;' \
    -e KAFKA_LISTENER_NAME_SASL__SSL_OAUTHBEARER_SASL_JAAS_CONFIG='org.apache.kafka.common.security.oauthbearer.OAuthBearerLoginModule required;' \
    -e KAFKA_LISTENER_NAME_SASL__SSL_OAUTHBEARER_SASL_SERVER_CALLBACK_HANDLER_CLASS=org.apache.kafka.common.security.oauthbearer.OAuthBearerValidatorCallbackHandler \
    -e KAFKA_SASL_OAUTHBEARER_JWKS_ENDPOINT_URL="$jwks" \
    -e KAFKA_SASL_OAUTHBEARER_EXPECTED_ISSUER="http://127.0.0.1:$KC_PORT/realms/graft" \
    -e KAFKA_SASL_OAUTHBEARER_EXPECTED_AUDIENCE=graft-api \
    -e KAFKA_SSL_KEYSTORE_TYPE=PKCS12 -e KAFKA_SSL_KEYSTORE_FILENAME=kafka.p12 \
    -e KAFKA_SSL_KEY_CREDENTIALS=kafka-pass -e KAFKA_SSL_KEYSTORE_CREDENTIALS=kafka-pass \
    -e KAFKA_CONTROLLER_QUORUM_VOTERS=1@localhost:9093 \
    -e KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1 -e KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=1 \
    -e KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=1 -e KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS=0 \
    -e KAFKA_NUM_PARTITIONS=4 "$IMG_KAFKA"
  run graft-it-nats -p 127.0.0.1:$NATS_PORT:4222 "$IMG_NATS" -js
  local i=0 voters="" routes=""
  for p in $KAFKA_CLUSTER_PORTS; do i=$((i+1)); voters+="${voters:+,}$i@graft-it-kafka-c$i:9093"; done
  i=0
  for p in $KAFKA_CLUSTER_PORTS; do
    i=$((i+1))
    run graft-it-kafka-c$i --network graft-it -p 127.0.0.1:$p:9092 -e CLUSTER_ID=graft-it-cluster-0001 \
      -e KAFKA_NODE_ID=$i -e KAFKA_PROCESS_ROLES=broker,controller -e KAFKA_CONTROLLER_QUORUM_VOTERS=$voters \
      -e KAFKA_LISTENERS=EXTERNAL://:9092,CONTROLLER://:9093,INTERNAL://:19092 \
      -e KAFKA_ADVERTISED_LISTENERS=EXTERNAL://127.0.0.1:$p,INTERNAL://graft-it-kafka-c$i:19092 \
      -e KAFKA_LISTENER_SECURITY_PROTOCOL_MAP=CONTROLLER:PLAINTEXT,EXTERNAL:PLAINTEXT,INTERNAL:PLAINTEXT \
      -e KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER -e KAFKA_INTER_BROKER_LISTENER_NAME=INTERNAL \
      -e KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=3 -e KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=3 \
      -e KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=2 -e KAFKA_MIN_INSYNC_REPLICAS=2 -e KAFKA_DEFAULT_REPLICATION_FACTOR=3 \
      -e KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS=0 -e KAFKA_NUM_PARTITIONS=4 "$IMG_KAFKA"
  done
  for n in 1 2 3; do routes+="${routes:+,}nats://graft-it-nats-c$n:6222"; done
  i=0
  for p in $NATS_CLUSTER_PORTS; do
    i=$((i+1))
    run graft-it-nats-c$i --network graft-it -p 127.0.0.1:$p:4222 "$IMG_NATS" -js -sd /data -n c$i \
      --cluster_name graft --cluster nats://0.0.0.0:6222 --routes "$routes" --no_advertise
  done
  run graft-it-nats-tls -p 127.0.0.1:$NATS_TLS_PORT:4222 -v "$CERTS:/certs:ro,z" "$IMG_NATS" -c /certs/nats.conf
  if [[ -f "$(dirname "$0")/otel-collector.yaml" ]]; then
    run graft-it-otel -p 127.0.0.1:$OTLP_PORT:4318 -v "$(cd "$(dirname "$0")" && pwd)/otel-collector.yaml:/etc/otelcol/config.yaml:ro,Z" "$IMG_OTEL" --config /etc/otelcol/config.yaml
  fi
  echo "waiting for services..."
  wait_for postgres podman exec graft-it-postgres pg_isready -U graft
  wait_for mysql podman exec graft-it-mysql mysqladmin ping -h 127.0.0.1 -pgraft --silent
  wait_for redis podman exec graft-it-redis redis-cli ping
  # Not kafka-topics.sh inside the container: the broker advertises the host's
  # 127.0.0.1:$KAFKA_PORT, which nothing listens on in there, so it never answers.
  wait_for kafka bash -c "podman logs graft-it-kafka 2>&1 | grep -q 'Kafka Server started' && echo > /dev/tcp/127.0.0.1/$KAFKA_PORT"
  wait_for nats bash -c "echo > /dev/tcp/127.0.0.1/$NATS_PORT"
  wait_for nats-tls bash -c "echo > /dev/tcp/127.0.0.1/$NATS_TLS_PORT"
  wait_for redis-tls bash -c "echo | openssl s_client -connect 127.0.0.1:$REDIS_TLS_PORT -CAfile $CERTS/ca.pem -cert $CERTS/client.pem -key $CERTS/client-key.pem 2>&1 | grep -q 'Verify return code: 0'"
  wait_for kafka-sasl bash -c "echo | openssl s_client -connect 127.0.0.1:$KAFKA_SASL_PORT -CAfile $CERTS/ca.pem 2>&1 | grep -q 'Verify return code: 0'"
  for p in $REDIS_CLUSTER_PORTS; do wait_for redis-cluster-$p podman exec graft-it-redis-c$p redis-cli -p $p ping; done
  if ! podman exec graft-it-redis-c${REDIS_CLUSTER_PORTS%% *} redis-cli -p ${REDIS_CLUSTER_PORTS%% *} cluster info 2>/dev/null | grep -q 'cluster_state:ok'; then
    # shellcheck disable=SC2086
    podman exec graft-it-redis-c${REDIS_CLUSTER_PORTS%% *} redis-cli --cluster create $(printf '127.0.0.1:%s ' $REDIS_CLUSTER_PORTS) --cluster-yes >/dev/null
  fi
  wait_for redis-cluster-ok bash -c "podman exec graft-it-redis-c${REDIS_CLUSTER_PORTS%% *} redis-cli -p ${REDIS_CLUSTER_PORTS%% *} cluster info | grep -q cluster_state:ok"
  wait_for redis-sentinel bash -c "podman exec graft-it-redis-sentinel redis-cli -p $REDIS_SENTINEL_PORT sentinel get-master-addr-by-name graft | grep -q 127.0.0.1"
  wait_for mysql-tls bash -c "echo | openssl s_client -starttls mysql -connect 127.0.0.1:$MY_PORT -CAfile $CERTS/ca.pem 2>&1 | grep -q 'Verify return code: 0'"
  i=0
  for p in $KAFKA_CLUSTER_PORTS; do
    i=$((i+1))
    wait_for kafka-c$i bash -c "podman logs graft-it-kafka-c$i 2>&1 | grep -q 'Kafka Server started' && echo > /dev/tcp/127.0.0.1/$p"
  done
  i=0
  for p in $NATS_CLUSTER_PORTS; do
    i=$((i+1))
    wait_for nats-c$i bash -c "echo > /dev/tcp/127.0.0.1/$p"
  done
  env
}

down() {
  # shellcheck disable=SC2046
  podman rm -f graft-it-postgres graft-it-mysql graft-it-redis graft-it-kafka graft-it-nats graft-it-nats-tls graft-it-otel graft-it-keycloak \
    $(printf 'graft-it-redis-c%s ' $REDIS_CLUSTER_PORTS) graft-it-redis-sm graft-it-redis-sentinel \
    graft-it-kafka-c1 graft-it-kafka-c2 graft-it-kafka-c3 graft-it-nats-c1 graft-it-nats-c2 graft-it-nats-c3 >/dev/null 2>&1 || true
  podman network rm graft-it >/dev/null 2>&1 || true
  echo stopped
}

env() {
  cat <<EOT
export GRAFT_IT_PG_DSN="postgres://graft:graft@127.0.0.1:$PG_PORT/graft?sslmode=disable"
export GRAFT_IT_MYSQL_DSN="root:graft@tcp(127.0.0.1:$MY_PORT)/graft?parseTime=true&multiStatements=true"
export GRAFT_IT_REDIS_ADDR="127.0.0.1:$REDIS_PORT"
export GRAFT_IT_KAFKA_BROKERS="127.0.0.1:$KAFKA_PORT"
export GRAFT_IT_NATS_URL="nats://127.0.0.1:$NATS_PORT"
export GRAFT_IT_OTLP_ENDPOINT="127.0.0.1:$OTLP_PORT"
export GRAFT_IT_KEYCLOAK_ISSUER="http://127.0.0.1:$KC_PORT/realms/graft"
export GRAFT_IT_CERTS="$CERTS"
export GRAFT_IT_PG_TLS_DSN="postgres://graft:graft@127.0.0.1:$PG_PORT/graft?sslmode=verify-full&sslrootcert=$CERTS/ca.pem"
export GRAFT_IT_REDIS_TLS_ADDR="127.0.0.1:$REDIS_TLS_PORT"
export GRAFT_IT_KAFKA_SASL_BROKERS="127.0.0.1:$KAFKA_SASL_PORT"
export GRAFT_IT_NATS_TLS_URL="nats://127.0.0.1:$NATS_TLS_PORT"
export GRAFT_IT_MYSQL_TLS_DSN="root:graft@tcp(127.0.0.1:$MY_PORT)/graft?parseTime=true"
export GRAFT_IT_REDIS_CLUSTER_ADDRS="$(printf '127.0.0.1:%s,' $REDIS_CLUSTER_PORTS | sed 's/,$//')"
export GRAFT_IT_REDIS_SENTINEL_ADDR="127.0.0.1:$REDIS_SENTINEL_PORT"
export GRAFT_IT_REDIS_SENTINEL_MASTER="graft"
export GRAFT_IT_KAFKA_CLUSTER_BROKERS="$(printf '127.0.0.1:%s,' $KAFKA_CLUSTER_PORTS | sed 's/,$//')"
export GRAFT_IT_NATS_CLUSTER_URLS="$(printf 'nats://127.0.0.1:%s,' $NATS_CLUSTER_PORTS | sed 's/,$//')"
EOT
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  env) env ;;
  status) podman ps --filter name=graft-it- --format '{{.Names}}\t{{.Status}}' ;;
  *) echo "usage: $0 up|down|env|status" >&2; exit 2 ;;
esac
