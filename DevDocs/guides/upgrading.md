# Upgrading Graft

How to move to a new Graft version safely: read the changelog, let `graft upgrade` find and fix what breaks, regenerate, test.

## The steps

1. Read the [changelog](../../CHANGELOG.md) for each module you move, from your version to the new one.
2. Commit, then raise the versions: `go get github.com/Octophyn/graft/web@latest` (or a specific version) for each module.
3. Run `graft upgrade`. It reads your code and reports what the new version breaks: renamed or removed API, reshaped calls, API that is exported but not promised (`Internal:` or `Experimental:`), the pre-1.0 modules you depend on, and generated files that are out of date.
4. Run `graft upgrade --fix` to apply the mechanical rewrites (renames and reshaped calls with one clear new form) and regenerate generated files. Review the diff; run it again until it reports nothing. It is safe to repeat.
5. Run `graft generate`, then your tests.

```bash
graft upgrade                    # report
graft upgrade --fix              # rewrite what is mechanical
graft upgrade --fail-on error    # in CI: fail on anything that would break
```

`--format json` gives machine-readable findings. Under GitHub Actions (`GITHUB_ACTIONS=true`) the default output is `--format github`: each finding is a workflow command (`::error`, `::warning`, `::notice`) pointing at its file and line, so a warning shows as a warning. Plain `file:line:col:` lines would be caught by `actions/setup-go`'s problem matcher, which marks every one as an error.

## What `graft upgrade` cannot see

It reads source without type-checking or building, so it finds the names it can prove from the text. It does not see a changed *behaviour* behind an unchanged signature: the changelog records those, and every behaviour change that someone could have depended on is called out there.

## Generated files

`graft_gen.go` is tied to the Graft version that wrote it. A file from a different version fails the build with a message (it references `web.GeneratedCodeV2` and `di.GeneratedCodeV1`), never at run time. Regenerate after every upgrade: `graft generate`.

## Pre-1.0 modules

Until a module reaches `v1.0.0` it may change in a minor release. Pin versions, upgrade one minor at a time on busy services, and let `graft upgrade` tell you which pre-1.0 modules you depend on. See [Stability](../reference/stability.md).
