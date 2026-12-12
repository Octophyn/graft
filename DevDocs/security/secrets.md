# Secrets

A configuration value can reference a secret in a secret manager instead of holding it. The reference is resolved when the value is bound, refreshed while the application runs, and never shown.

```yaml
database:
  dsn: ${awssm://prod/shop/db#dsn}                  # AWS Secrets Manager
security:
  jwt:
    secret: ${gcpsm://shop-jwt}                     # GCP Secret Manager
actuator:
  token: ${azkv://shop-vault/actuator-token}        # Azure Key Vault
messaging:
  kafka:
    sasl_password: ${vault://secret/data/shop/kafka#password}   # HashiCorp Vault
outbox:
  something: ${file:///run/secrets/x}               # a mounted secret file (built in)
```

```go
graft.Run(graft.Name("shop"), aws.Module(), vault.Module(), web.Module(), db.Module())
// aws:   github.com/Octophyn/graft/secrets/aws     (scheme awssm)
// gcp:   github.com/Octophyn/graft/secrets/gcp     (scheme gcpsm)
// azure: github.com/Octophyn/graft/secrets/azure   (scheme azkv)
// vault: github.com/Octophyn/graft/secrets/vault   (scheme vault)
```

`${VAR}` and `${VAR:default}` keep working as before, and both kinds can be
mixed in one value (`postgres://${DB_USER}:${awssm://prod/db#password}@db/shop`).

## When you need it

Injecting secrets as environment variables (Kubernetes, ECS) and reading them
with `${VAR}` is a valid production setup. A secret manager reference adds:

- **rotation without a restart**: the environment is read once; a reference
  is fetched again every `secrets.refresh_interval`;
- **short-lived credentials** (Vault's dynamic database users), which an
  environment variable cannot hold;
- **less exposure**: environment variables are visible in `/proc`, to child
  processes, in `docker inspect` and in pod specs;
- **per-service audit and access**: the manager logs which identity read which
  secret, and grants each service only its own;
- **no injector needed** on VMs, plain binaries and serverless.

## References

`${scheme://ref#field}`: the scheme selects the source, `ref` names the secret
(with `?option=value` where the source has options), and `#field` picks one key
of a secret whose value is a JSON object (a number or bool is returned as its
JSON text).

| Scheme | Reference | Options |
|---|---|---|
| `awssm` | secret name or ARN | `?version_stage=AWSPREVIOUS`, `?version_id=` |
| `gcpsm` | secret name (with `secrets.gcp.project`) or `projects/P/secrets/S[/versions/V]` | `?version=N` (default latest) |
| `azkv` | `<vault>/<secret>`: the vault's name or full host | `?version=` |
| `vault` | the API path: KV v2 includes `data/` (`secret/data/shop/db`), dynamic secrets `database/creds/role` | `?version=N` (KV v2) |
| `file` | a path (`file:///run/secrets/jwt`); one trailing newline is removed | |

`graft config secrets [--profile prod]` lists a profile's references, read from
the files, without fetching anything. `graft config validate --profile prod`
resolves them, so it needs the identity the application has.

## Behaviour

- **Fetched once.** Every key that uses the same secret (two `#field`s of one
  JSON secret) shares one fetch, so a username and password pair always match.
- **Fails closed.** A secret that cannot be fetched stops startup with the key,
  the reference and the reason, never the value. It never falls back to a value
  from a lower layer (the development DSN in `config.yaml`). The first fetch
  is retried for `secrets.startup_timeout` (30s); not found and access denied
  fail at once.
- **Never shown.** A value from a secret is masked in `graft config show`, the
  actuator, `graft doctor`, errors and logs, whatever its field's tag says. The
  source shows the reference (`config-prod.yaml (awssm://prod/shop/db#dsn)`).
- **Refreshed.** Every `secrets.refresh_interval` (5m), and a lease (Vault's
  dynamic credentials) at two thirds of its life. A failed refresh keeps the
  last value and logs a warning; the next one tries again.
- **Rotated live.** A changed value is applied like a configuration reload,
  all or nothing: every `config.Dynamic` is rebound and validated; if any
  fails, the previous values stay. Then:
  - **database** (`db`, and each datasource): new connections use the new DSN
    and idle ones are closed; busy ones finish their work and are retired by
    `conn_max_lifetime` (keep it shorter than a dynamic credential's lease);
  - **JWT secret** (`security.jwt.secret`): new tokens are signed and verified
    with the new secret, and tokens signed with the previous one are accepted
    for `secrets.rotation_grace` (5m); issuers from `Security.Issuer` follow;
  - **actuator token**: the new one works at once, the previous one for the
    grace;
  - **your own settings**: read them through `config.Dynamic`, or subscribe with
    `cfg.OnSecretRotation`;
  - **Kafka** (`messaging/kafka`, configured SASL: PLAIN, SCRAM,
    OAUTHBEARER client secret, MSK IAM keys): connections opened or
    re-authenticated from then on use the new credentials; open ones keep
    working. A rotation cannot change `sasl_mechanism` (that needs a restart);
  - **NATS** (`messaging/nats`, `password` or `token`): reconnections use the
    new value. A server that drops the connection for the old credentials is
    reconnected to with the new ones. `creds_file` and `nkey_seed_file` are
    read from disk at each connection already;
  - **Redis** (`cache/redis`, `password`): new connections use it; open ones
    stay authenticated (Redis does not drop them when a password changes);
  - **OAuth2 client secrets** (`security/oauth2`): set `ClientSecretFunc` on
    `ClientConfig` or `Provider` to read the secret at each token request,
    for example from a `config.Dynamic`;
  - **your own settings**: read them through `config.Dynamic`, or subscribe with
    `cfg.OnSecretRotation`;
  - everything else takes a rotated value at the next restart.

  A rotated value that is rejected (an empty Redis password, a NATS switch
  from password to token) is logged and the current credentials stay.

```yaml
secrets:
  refresh_interval: 5m
  fetch_timeout: 10s
  startup_timeout: 30s
  rotation_grace: 5m
```

## Providers

Credentials for the secret manager itself are never configuration values:
each provider uses the platform's identity.

### AWS Secrets Manager

```yaml
secrets:
  aws:
    region: eu-west-1                  # default: AWS_REGION, the instance or task metadata
    assume_role_arn: arn:aws:iam::123456789012:role/shop-secrets   # optional: another account
    endpoint: https://vpce-...         # optional: a VPC interface endpoint
```

Credentials: the AWS SDK's default chain (an EC2 instance profile, an ECS task
role, EKS IRSA or Pod Identity, the environment). Least privilege, one service
reading its own secrets:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": "secretsmanager:GetSecretValue",
      "Resource": "arn:aws:secretsmanager:eu-west-1:123456789012:secret:prod/shop/*"
    },
    {
      "Effect": "Allow",
      "Action": "kms:Decrypt",
      "Resource": "arn:aws:kms:eu-west-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab",
      "Condition": {"StringEquals": {"kms:ViaService": "secretsmanager.eu-west-1.amazonaws.com"}}
    }
  ]
}
```

(`kms:Decrypt` only when the secrets use a customer-managed key.)

### GCP Secret Manager

```yaml
secrets:
  gcp:
    project: shop-prod                 # for references by name only
    endpoint: secretmanager.europe-west1.rep.googleapis.com:443   # optional: a regional endpoint
```

Credentials: Application Default Credentials (GKE workload identity, the Cloud
Run or GCE service account, `GOOGLE_APPLICATION_CREDENTIALS`). Least
privilege: `roles/secretmanager.secretAccessor` granted on each secret, not
the project:

```sh
gcloud secrets add-iam-policy-binding shop-db-dsn \
  --member=serviceAccount:shop@shop-prod.iam.gserviceaccount.com \
  --role=roles/secretmanager.secretAccessor
```

Payloads are checked against the checksum the service sends.

### Azure Key Vault

```yaml
secrets:
  azure:
    dns_suffix: vault.azure.net        # vault.azure.cn, vault.usgovcloudapi.net for other clouds
```

Credentials: `DefaultAzureCredential` (a managed identity, AKS workload
identity, the environment; the Azure CLI in development). With several
user-assigned identities, `AZURE_CLIENT_ID` selects one. Least privilege: the
"Key Vault Secrets User" role scoped to the vault (or one secret), with Azure
RBAC enabled on the vault:

```sh
az role assignment create --role "Key Vault Secrets User" \
  --assignee <managed-identity-principal-id> \
  --scope /subscriptions/<sub>/resourceGroups/shop/providers/Microsoft.KeyVault/vaults/shop-vault/secrets/db-dsn
```

### HashiCorp Vault

```yaml
secrets:
  vault:
    address: https://vault.internal:8200
    namespace: team-a                  # Vault Enterprise / HCP
    tls_ca_file: /etc/vault/ca.pem     # tls_cert_file, tls_key_file for mutual TLS
    auth:
      method: kubernetes               # token, approle, kubernetes, jwt
      role: shop
      # token:      token_file: /vault/token (Vault Agent's sink)
      # approle:    role_id: ..., secret_id_file: /run/secrets/vault-secret-id
      # jwt:        role: shop, jwt_file: /var/run/secrets/tokens/vault
```

A plain `http://` address is refused unless `allow_insecure_http: true` (a
local development server only). The login token is renewed before it expires,
and the application logs in again if that fails or the token is revoked.
Dynamic secrets (`database/creds/shop`) are renewed while Vault allows; when a
lease cannot be extended, new credentials are fetched and the database rotates
to them. Least privilege policy:

```hcl
path "secret/data/shop/*"   { capabilities = ["read"] }
path "database/creds/shop"  { capabilities = ["read"] }
path "sys/leases/renew"     { capabilities = ["update"] }   # dynamic secrets only
```

### Several of one kind

Each module takes `Scheme` and `Section`, for a second account, project,
cloud or cluster:

```go
vault.Module(), vault.Module(vault.Scheme("vault-eu"), vault.Section("secrets.vault_eu"))
```

### Your own source

```go
graft.NewModule("secrets/mine", graft.SecretSource("mine",
    func(cfg *config.Config, log *slog.Logger) (config.SecretSource, error) {
        return config.SecretSourceFunc(func(ctx context.Context, ref string) (config.SecretValue, error) {
            v, err := fetch(ctx, ref)
            return config.SecretValue{Value: v}, err   // TTL for a lease; wrap "not found" in config.PermanentSecretError
        }), nil
    }))
```

## Tests

- **Vault:** the real server (in `scripts/services.sh`), including dynamic
  Postgres credentials rotated under a live pool.
- **AWS:** the real SDK against Moto, an open-source AWS emulator.
- **GCP and Azure:** the real clients against local servers speaking their
  protocols (a gRPC server from the published service definition; Key Vault's
  REST API behind its authentication handshake), as neither offers an
  emulator.
- **Real clouds (opt-in):** `TestRealCloud*` in `integration/cloud_secrets_test.go`
  reads one secret you name with your own credentials.
