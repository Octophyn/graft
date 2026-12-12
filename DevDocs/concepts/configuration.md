# Configuration

Configuration is layered (defaults, files, profiles, environment, flags), bound into typed structs with validation, reloadable where you ask for it, and able to reference secrets in a secret manager.

## Sources and precedence

Layers, lowest to highest precedence:

```
struct-tag defaults < config.yaml < config-{profile}.yaml < .env < environment < CLI flags
```

- Environment: `<APPNAME>_<SECTION>_<KEY>`, upper-cased, `-` and `.` become `_`.
  App `shop` + section `database` + key `dsn` is `SHOP_DATABASE_DSN`.
- Flags: `--database.dsn=...` or `--database.dsn ...`.
- Every value remembers which source supplied it; `/_graft/config` and
  `graft doctor` show that, with secrets masked.

## Binding a section to a struct

```go
type OrdersConfig struct {
	MaxItems  int           `config:"max_items" default:"25" validate:"min=1,max=500"`
	Timeout   time.Duration `default:"5s" validate:"min=1ms"`
	Mode      string        `default:"fast" validate:"oneof=fast safe"`
	APIKey    string        `config:"api_key" secret:"true" validate:"required"`
}
```

| Tag | Meaning |
|---|---|
| `config:"name"` | Key name (default: snake_case of the field) |
| `default:"v"` | Value when no source sets it |
| `validate:"..."` | `required`, `min=`, `max=`, `oneof=a b` |
| `secret:"true"` | Never printed in errors, `/_graft/config` or `doctor` |

Implement `config.Validator` on the struct for cross-field rules.

```go
graft.Provide(...)                              // style 1: module item
graft.ProvideConfig[OrdersConfig]("orders")     // style 2: bound + injected
cfg, err := config.Bind[OrdersConfig](c, "orders") // style 3: manual, from *config.Config
```

In tests use `config.FromMap(map[string]any{...})` or `config.Load(config.Options{...})`
with `LookupEnv` overridden.

## Profiles

The profile selects `config-<profile>.yaml` on top of `config.yaml` and changes a few defaults. It comes from `graft.Profile(p)`, else `$GRAFT_PROFILE`, else `prod`.

| Profile | Logs | Development tools, Graft Docs default | Management endpoints | `database.migrate: auto` |
|---|---|---|---|---|
| `prod` (the default) | JSON | off | need `actuator.token` | does not migrate |
| `dev` (`graft dev` sets it) | readable text | on | open | migrates |
| `test` (`test.Start` sets it) | readable text | off | open | migrates |

Any other name (`staging`) behaves like `prod` apart from its own file. `graft config show --profile prod` prints what a profile binds, and where each value came from.

Every key of every module, with its default, is in the [configuration reference](../reference/configuration.md).

## Dynamic configuration

Only values wrapped in `config.Dynamic[T]` change while the app runs; everything bound the ordinary way is fixed for the life of the process, so there is no question of which components saw the new value.

```go
graft.ProvideDynamicConfig[Limits]("limits")                       // module item
func NewBatcher(l *config.Dynamic[Limits]) *Batcher { ... l.Get().MaxBatch ... }   // lock-free read; call Get each time
stop := l.OnChange(func(old, new Limits) { ... })                   // after a changed value is installed
```

`graft.New(..., graft.WatchConfig(5*time.Second))` re-reads `config.yaml`, `config-{profile}.yaml` and `.env` when they change; SIGHUP and `app.ReloadConfig()` / `cfg.Reload()` do it on demand. A reload is **all or nothing**: the files are read, every `Dynamic` is bound and validated, and only if all succeed are the new values installed and then the `OnChange` callbacks called, after every section is in place, so a callback sees the others' new values. A file that does not parse, or one section that fails validation, changes nothing: no section, not the files a later `Bind` reads, and not the provenance the actuator shows. The failure is logged and returned. Reloads are serialised, and a callback that panics is recovered and reported. Environment variables and flags never change at runtime, and still win over a reloaded file value. No built-in module reads its settings through a `Dynamic`: ports, pools, timeouts and the modules keep their startup values. `e2e/liveconfig.go` is a sample.

## Secrets

A value in a configuration file can reference a secret instead of holding it:
`${file:///run/secrets/jwt}` is built in, and the secret-manager modules add
`${awssm://...}`, `${gcpsm://...}`, `${azkv://...}` and `${vault://...}`
(`graft.SecretSource` registers a scheme of your own). A value read from a
secret is always masked; a secret that cannot be fetched stops the bind and
never falls back to a lower layer. Secrets are fetched again every
`secrets.refresh_interval`, and a changed one is applied like a reload, all or
nothing; `cfg.OnSecretRotation` tells components that bound one at startup.
See [Secrets](../security/secrets.md).
