# Code generation

`graft generate` writes plain Go for what would otherwise use reflection: request binders and validators, JSON response encoders, typed constructor adapters and API documentation. A reflective fallback behaves identically, so generating is an optimisation, never a requirement.

## Running it

```bash
graft generate                 # writes graft_gen.go next to the code it covers
graft generate --check         # in CI: fails if a generated file is stale
GRAFT_NO_CODEGEN=1 go test ./...   # force the reflective path, to compare
```

Add `//go:generate graft generate` to `main.go` (projects from `graft new` have it) so `go generate ./...` runs it. Never edit `graft_gen.go`: rerun the generator. A generated file references a protocol constant (`web.GeneratedCodeV2`, `di.GeneratedCodeV1`), so a file written by a different Graft version fails the build with a message instead of misbehaving.

## Request binders and response encoders

Request binders and validators are plain Go, keyed by request type, and pick up
your doc comments for the API docs. Endpoints use them automatically; a request
type the generator cannot translate stays on the reflective path with identical
behaviour, and `graft generate` reports it.

It also writes a JSON encoder for every response type: the results of your
handler-shaped functions (`func(ctx context.Context, in Req) (Res, error)`) and
the `Res` of `web.Endpoint[Req, Res]`, when `Res` is a struct declared in the
package or a slice, map or pointer of one. The envelope writer, SSE and
WebSocket messages use it instead of `encoding/json`, and it writes **the same
bytes** (a conformance test compares hundreds of random values in every shape:
value, pointer, slice element, map value). On the framework's benchmarks it
takes about a third off a request (hello 676 to 445 ns, a typed request 1189
to 785 ns).

The generator reads source, so it encodes what it can see: fields of basic
kinds, `time.Time`, `time.Duration`, slices, `[]byte` (base64), string-keyed
maps, pointers and other structs of the package, with `omitempty`, `-` and
embedded structs promoted exactly as `encoding/json` does. What it cannot see
into (another package's types, interfaces, a type with its own `MarshalJSON` or
`MarshalText`, arrays) is handed to `encoding/json` from inside the generated
code, field by field. A struct whose layout it cannot reproduce stays entirely
on `encoding/json`, and `graft generate` says why: `,string` or `omitzero`
tags, a recursive type (a cyclic value must fail as `encoding/json` fails), an
embedded pointer or a type embedded twice, `omitempty` on another package's
type, an unusual tag name. Response types declared in another package (a
`model` package without endpoints) are encoded by `encoding/json` too.

## Generated wiring and the routing styles

`graft generate` emits request binders keyed by request *type*, so it does not
care which style registered the route. It does read `graft.Provide`,
`ProvideAs`, `ProvideConfig`, `Supply` and `Invoke` to check wiring and emit
typed constructor adapters. `web.Routes` is not one of those, so the function
you pass to it is wired through the reflective path (which only runs at
startup). Constructors you list in `graft.Provide` still get generated adapters
in every style.
