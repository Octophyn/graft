# Messaging drivers

Connecting to Kafka, NATS JetStream, RabbitMQ and Amazon SNS and SQS: what each driver does, its configuration, TLS and authentication. Each driver is its own module. **Pre-1.0.**

## Kafka

```yaml
messaging:
  kafka:
    brokers: [kafka-1:9092, kafka-2:9092]   # required
    client_id: graft
    partitions: 12                 # used when the driver creates a missing topic
    replication_factor: 3
    disable_topic_creation: false
    ack_interval: 1s
    session_timeout: 10s
    tls: true                      # verify the brokers against the system roots
    tls_ca_file: /etc/graft/kafka-ca.pem  # or a private CA; tls_cert_file + tls_key_file for mutual TLS,
                                          # tls_server_name to verify another name (any tls_* turns TLS on)
    sasl_mechanism: SCRAM-SHA-512  # PLAIN, SCRAM-SHA-256, SCRAM-SHA-512, OAUTHBEARER, AWS_MSK_IAM (empty: none)
    sasl_username: billing             # PLAIN and SCRAM
    sasl_password: ${KAFKA_PASSWORD}   # secret
```

Use SASL with TLS: `PLAIN` sends the password as it is.

**OAUTHBEARER** gets tokens from an OAuth 2.0 token endpoint with the client-credentials
grant (Keycloak, Okta, Entra ID, Confluent Cloud identity pools) and renews them before they
expire:

```yaml
    sasl_mechanism: OAUTHBEARER
    sasl_oauth_token_url: https://idp.example.com/realms/prod/protocol/openid-connect/token
    sasl_oauth_client_id: billing
    sasl_oauth_client_secret: ${KAFKA_CLIENT_SECRET}   # secret
    sasl_oauth_scopes: [kafka]
    sasl_oauth_extensions: [logicalCluster=lkc-123, identityPoolId=pool-abc]   # Confluent Cloud
```

**AWS_MSK_IAM** signs in to Amazon MSK with `aws_access_key_id`, `aws_secret_access_key`
(secret) and `aws_session_token` (secret), or, left empty, the standard `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` environment variables read at each connection.

**Anything else** (Kerberos/GSSAPI, an IAM role through the AWS SDK, credentials from a secret
manager, a custom dialer or SASL mechanism, any franz-go option) is added in code to the options
read from configuration:

```go
// with messaging.driver: kafka (default and named brokers)
messaging.Module(kafka.DriverWith(func(in messaging.OpenInput, o *kafka.Options) error {
	creds := aws.NewCredentialsCache(...)   // AWS SDK: instance profile, EKS pod identity...
	o.Extra = append(o.Extra, kgo.SASL(msk.ManagedStreamingIAM(func(ctx context.Context) (msk.Auth, error) {
		c, err := creds.Retrieve(ctx)
		return msk.Auth{AccessKey: c.AccessKeyID, SecretKey: c.SecretAccessKey, SessionToken: c.SessionToken}, err
	})))
	return nil
}))

// or with WithBrokerFunc
messaging.WithBrokerFunc(func(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	o, err := kafka.OptionsFromSection(c, "messaging.kafka", log)
	if err != nil {
		return nil, err
	}
	o.Extra = append(o.Extra, kgo.SASL(kerberos.Auth{...}.AsMechanism()))   // franz-go/pkg/sasl/kerberos
	return kafka.New(o)
})
```

`in.Broker` tells named brokers apart and `in.Config` reads keys of your own. Set the SASL
mechanism in configuration or in code, not both: franz-go tries mechanisms in order and the
configured one comes first, so leave `sasl_mechanism` empty when code adds one.

```go
messaging.Module(kafka.Driver())      // with messaging.driver: kafka
// or, without messaging.driver: messaging.Module(messaging.WithBrokerFunc(kafka.FromConfig))
```

Kafka does not count deliveries, so `Meta.Delivery` is 1 for the first delivery a
process sees.

## NATS JetStream

```yaml
messaging:
  nats:
    url: nats://nats-1:4222,nats://nats-2:4222    # required
    partitions: 8
    subject_prefix: graft
    ack_wait: 30s
    max_age: 0s
    replicas: 3
    memory: false
    ping_interval: 20s                    # a dead connection (dead host, partition) is dropped and re-dialled
    max_pings_out: 3                      # after this many unanswered pings: about a minute with the defaults
    tls_ca_file: /etc/graft/nats-ca.pem   # tls: true, tls_ca_file, tls_cert_file, tls_key_file, tls_server_name: as for Kafka
    creds_file: /etc/graft/app.creds      # credentials: one of creds_file (JWT + NKey),
                                          # nkey_seed_file (an NKey seed, "SU..."),
                                          # user + password (secret), or token (secret)
```

```go
messaging.Module(nats.Driver())       // with messaging.driver: nats
// or, without messaging.driver: messaging.Module(messaging.WithBrokerFunc(nats.FromConfig))
```

Credentials from a secret manager or signing callbacks, a custom dialer or any nats.go option go
in code: `nats.DriverWith(func(in messaging.OpenInput, o *nats.Options) error { o.Connect =
append(o.Connect, natsgo.UserJWT(fetchJWT, sign)); return nil })`, or `nats.OptionsFromSection`
then `nats.New` with `WithBrokerFunc`.

## RabbitMQ

RabbitMQ 4.0 or later, over AMQP 0.9.1.

```yaml
messaging:
  rabbitmq:
    url: amqps://rabbit.internal:5671/orders   # required; the vhost is the path
    username: orders-svc
    password: ${awssm://prod/rabbit#password}  # secret; a rotated password is used by the next connection
    partitions: 4                              # queues per topic and group; do not change once queues exist
    exchange_prefix: "graft."
    heartbeat: 10s
    tls_ca_file: /etc/graft/rabbit-ca.pem      # tls_ca_file, tls_cert_file, tls_key_file, tls_server_name
```

```go
messaging.Module(rabbitmq.Driver())   // with messaging.driver: rabbitmq
```

How Graft's contract maps onto RabbitMQ:

- A topic is a durable direct exchange (`graft.<topic>`). Each group gets
  `partitions` **quorum queues** (`graft.<topic>.<group>.<n>`), and a message
  goes to one of them by a hash of its key: same key, same queue, same order.
- Each queue has a **single active consumer**. Every member of a group
  consumes every partition with a random priority, and RabbitMQ makes the
  highest the active one, so a group's partitions spread over its members and
  move to a survivor when a member leaves.
- Messages are persistent and published with **publisher confirms**: `Publish`
  returns once a quorum of nodes stored them. Quorum queues count deliveries,
  so `Delivery.Attempt` grows across redeliveries, crashes included. The
  queues never drop a message for being redelivered too often: Graft's
  `max_attempts` and dead-letter topic decide.
- The connection is re-established after a failure, with backoff, and
  subscriptions resume.

The difference from Kafka and NATS: **a queue is not a log**. A group receives
messages from the moment its queues first exist, so `StartAt` has no effect,
and a topic nobody subscribes to drops what is published to it. Subscribe
(deploy the consumers) before you publish. Dead-letter topics are the
exception: their queue exists from the first dead letter, so dead letters are
kept; `messaging dlq list` reads them without removing them, and `messaging
dlq replay` republishes them.

## Amazon SNS and SQS

```yaml
messaging:
  sqs:
    region: eu-west-1                      # or AWS_REGION; credentials from the environment (IAM role)
    prefix: shop-                          # every topic and queue name starts with it: scope IAM policies by it
    sns_kms_key_id: alias/shop-events      # default alias/aws/sns (AWS-managed)
    sqs_kms_key_id: ""                     # empty: SQS-managed encryption (SSE-SQS)
    visibility_timeout: 30s                # extended while a handler runs
    wait_time: 10s                         # long polling
    assume_role_arn: ""                    # topics and queues in another account
```

```go
messaging.Module(sqs.Driver())   // with messaging.driver: sqs
```

- A topic is an **SNS FIFO topic**; each group is an **SQS FIFO queue**
  subscribed to it (raw delivery), so every group gets every message.
- The message key is the FIFO **message group**: SQS delivers one key's
  messages in order and never two at once across a group's members; different
  keys run in parallel. A message without a key is its own group.
- Messages are de-duplicated for five minutes by Graft's message id, so an
  outbox retry is stored once. `Delivery.Attempt` is SQS's receive count.
- **Encrypted by default**: topics with KMS, queues with SSE-SQS (or your KMS
  key). Each queue's policy lets only its own topic send to it. No access key
  belongs in configuration: the default credential chain (an IAM role for the
  task, pod or instance) is used.
- The IAM permissions the application needs, scoped to the prefix:
  `sns:CreateTopic`, `sns:Subscribe`, `sns:Publish` on
  `arn:aws:sns:<region>:<account>:<prefix>*`; `sqs:CreateQueue`,
  `sqs:GetQueueAttributes`, `sqs:SetQueueAttributes`, `sqs:ReceiveMessage`,
  `sqs:DeleteMessage`, `sqs:ChangeMessageVisibility` on
  `arn:aws:sqs:<region>:<account>:<prefix>*`; and `kms:GenerateDataKey`,
  `kms:Decrypt` on your keys if you use your own.
- As with RabbitMQ, **a queue is not a log**: a group receives messages from
  when its queue is first subscribed, and a topic with no queue drops what is
  published to it. Dead letters are kept (up to SQS's 14 days), and
  `messaging dlq list` reads them without removing them.
- Bodies travel base64-encoded (SNS and SQS carry text), so the largest body is
  about 190 KiB. FIFO throughput limits apply: by default 300 publishes per
  second per topic.
