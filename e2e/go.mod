module e2e

go 1.27.4

require (
	github.com/aws/aws-sdk-go-v2 v1.49.0 // indirect
	github.com/aws/aws-sdk-go-v2/config v1.33.26 // indirect
	github.com/aws/aws-sdk-go-v2/credentials v1.21.7 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.12 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.27 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.15 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.14.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sns v1.48.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sqs v1.53.3 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.39.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.44.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.54.0 // indirect
	github.com/aws/smithy-go v1.28.13 // indirect
	github.com/cenkalti/backoff/v7 v7.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.34.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.4 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/nats-io/nats.go v1.56.0 // indirect
	github.com/nats-io/nkeys v0.4.18 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	github.com/ncruces/go-strftime v1.2.0 // indirect
	github.com/pierrec/lz4/v4 v4.1.34 // indirect
	github.com/rabbitmq/amqp091-go v1.17.0 // indirect
	github.com/redis/go-redis/v9 v9.24.1 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/twmb/franz-go v1.22.4 // indirect
	github.com/twmb/franz-go/pkg/kadm v1.20.1 // indirect
	github.com/twmb/franz-go/pkg/kmsg v1.15.3 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/contrib/bridges/otelslog v0.21.0 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp v0.24.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdoutlog v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdoutmetric v1.48.0 // indirect
	go.opentelemetry.io/otel/exporters/stdout/stdouttrace v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk/log v1.48.0 // indirect
	go.opentelemetry.io/proto/otlp v1.11.1 // indirect
	go.opentelemetry.io/proto/slim/otlp v1.11.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20261202194610-22e8acf14972 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
	modernc.org/libc v1.82.14 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.13.1 // indirect
)

replace github.com/Octophyn/graft => ../

replace github.com/Octophyn/graft/web => ../web

replace github.com/Octophyn/graft/db => ../db

replace github.com/Octophyn/graft/actuator => ../actuator

replace github.com/Octophyn/graft/security => ../security

replace github.com/Octophyn/graft/cache => ../cache

replace github.com/Octophyn/graft/cache/redis => ../cache/redis

replace github.com/Octophyn/graft/messaging/kafka => ../messaging/kafka

replace github.com/Octophyn/graft/messaging/nats => ../messaging/nats

replace github.com/Octophyn/graft/messaging/rabbitmq => ../messaging/rabbitmq

replace github.com/Octophyn/graft/messaging/sqs => ../messaging/sqs

replace github.com/Octophyn/graft/events => ../events

replace github.com/Octophyn/graft/jobs => ../jobs

replace (
	github.com/Octophyn/graft/messaging => ../messaging
	github.com/Octophyn/graft/outbox => ../outbox
)

replace github.com/Octophyn/graft/otel => ../otel

require (
	github.com/Octophyn/graft v0.2.0
	github.com/Octophyn/graft/actuator v0.2.0
	github.com/Octophyn/graft/cache v0.2.0
	github.com/Octophyn/graft/cache/redis v0.0.0
	github.com/Octophyn/graft/db v0.2.0
	github.com/Octophyn/graft/events v0.0.0
	github.com/Octophyn/graft/httpclient v0.0.0
	github.com/Octophyn/graft/jobs v0.0.0
	github.com/Octophyn/graft/messaging v0.2.0
	github.com/Octophyn/graft/messaging/kafka v0.0.0
	github.com/Octophyn/graft/messaging/nats v0.0.0
	github.com/Octophyn/graft/messaging/rabbitmq v0.0.0
	github.com/Octophyn/graft/messaging/sqs v0.0.0
	github.com/Octophyn/graft/otel v0.0.0
	github.com/Octophyn/graft/outbox v0.0.0
	github.com/Octophyn/graft/resilience v0.2.0
	github.com/Octophyn/graft/resilience/shed v0.0.0
	github.com/Octophyn/graft/rpc v0.0.0
	github.com/Octophyn/graft/security v0.0.0
	github.com/Octophyn/graft/tenancy v0.0.0
	github.com/Octophyn/graft/test v0.0.0
	github.com/Octophyn/graft/web v0.2.0
	github.com/jackc/pgx/v5 v5.13.0
	go.opentelemetry.io/otel/sdk v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
	modernc.org/sqlite v1.64.0
)

replace github.com/Octophyn/graft/httpclient => ../httpclient

replace github.com/Octophyn/graft/test => ../test

replace github.com/Octophyn/graft/resilience => ../resilience

replace github.com/Octophyn/graft/resilience/shed => ../resilience/shed

replace github.com/Octophyn/graft/rpc => ../rpc

replace github.com/Octophyn/graft/tenancy => ../tenancy
