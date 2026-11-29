#!/usr/bin/env bash
# Tag every publishable module in dependency order, with real versions in each
# go.mod and no `replace` lines between Graft's own modules.
#
#   scripts/release.sh v0.1.0                      # dry run: show the plan
#   scripts/release.sh v0.1.0 --edit-only          # rewrite go.mod files only (inspect with git diff)
#   scripts/release.sh v0.1.0 --apply --push       # edit, verify, commit, tag and push each module
#
# Why it pushes as it goes: `go mod tidy` for a module fetches the sibling modules
# it requires at that version, so a sibling's tag must already be on the remote.
# Hence one module at a time, in order, each tag pushed before the next module is
# tidied. Fetching private repositories needs GOPRIVATE and credentials (RELEASING.md).
#
# Not published: bench/, e2e/ and integration/ (they stay on `replace` and are never tagged).
set -euo pipefail

VERSION="${1:-}"
shift || true
APPLY=0 PUSH=0 EDIT_ONLY=0
for a in "$@"; do
  case "$a" in
    --apply) APPLY=1 ;;
    --push) PUSH=1 ;;
    --edit-only) EDIT_ONLY=1 ;;
    *) echo "unknown flag $a" >&2; exit 2 ;;
  esac
done
if ! [[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "usage: $0 vX.Y.Z[-pre] [--edit-only | --apply [--push]]" >&2
  exit 2
fi

cd "$(git rev-parse --show-toplevel)"
PREFIX="$(awk '$1=="module"{print $2; exit}' go.mod)"   # the root module path, e.g. github.com/<owner>/graft

# Dependency order (a module comes after everything it requires). The check below
# fails if a module is added to go.work and forgotten here.
ORDER=(
  .
  web
  actuator
  cache
  cache/redis
  db
  resilience
  httpclient
  jobs
  messaging
  messaging/kafka
  messaging/nats
  otel
  outbox
  resilience/shed
  rpc
  security
  security/authserver
  security/oauth2
  security/passwordx
  security/webauthn
  tenancy
  test
)
SKIP=(bench e2e integration)

declare -A known
for d in "${ORDER[@]}" "${SKIP[@]}"; do known["$d"]=1; done
while read -r dir; do
  rel="${dir#"$PWD"}"; rel="${rel#/}"; rel="${rel:-.}"
  [[ -n "${known[$rel]:-}" ]] || { echo "error: module '$rel' is neither in ORDER nor SKIP in $0" >&2; exit 1; }
done < <(go list -m -f '{{.Dir}}')

# Each module must come after the siblings it requires.
declare -A pos
for i in "${!ORDER[@]}"; do pos["${ORDER[$i]}"]=$i; done
for d in "${ORDER[@]}"; do
  for dep in $(grep -oE "^\s*(require\s+)?${PREFIX//./\\.}[A-Za-z0-9/_.-]*\s+v" "$d/go.mod" | awk '{print $NF=="v"?$(NF-1):$NF}' | sed "s#^require##"); do
    [[ "$dep" == "$PREFIX" ]] && drel="." || drel="${dep#"$PREFIX"/}"
    [[ "$drel" == "$d" ]] && continue
    [[ -n "${pos[$drel]:-}" && "${pos[$drel]}" -lt "${pos[$d]}" ]] || { echo "error: $d requires $drel, which is not released before it" >&2; exit 1; }
  done
done

tag_of() { [[ "$1" == "." ]] && echo "$VERSION" || echo "$1/$VERSION"; }
path_of() { [[ "$1" == "." ]] && echo "$PREFIX" || echo "$PREFIX/$1"; }

siblings_of() { # module path -> sibling module paths required by dir $1
  grep -oE "${PREFIX//./\\.}[A-Za-z0-9/_.-]*" "$1/go.mod" | sort -u | grep -vxF "$(path_of "$1")" || true
}

if (( ! APPLY && ! EDIT_ONLY )); then
  echo "plan for $VERSION (dry run):"
  for d in "${ORDER[@]}"; do
    echo "  $(tag_of "$d")   $(path_of "$d")   requires: $(siblings_of "$d" | sed "s#$PREFIX/\?##; s#^\$#graft#" | tr '\n' ' ')"
  done
  echo "not published: ${SKIP[*]}"
  echo "re-run with --edit-only to rewrite the go.mod files, or --apply --push to release."
  exit 0
fi

if (( APPLY )); then
  [[ -z "$(git status --porcelain)" ]] || { echo "error: the working tree is not clean; commit or stash first" >&2; exit 1; }
  (( PUSH )) || echo "note: without --push, tidying the second module fails (it needs the first tag on the remote)"
fi

for d in "${ORDER[@]}"; do
  echo "== $(path_of "$d") $VERSION"
  for dep in $(siblings_of "$d"); do
    (cd "$d" && go mod edit -dropreplace="$dep" -require="$dep@$VERSION")
  done
  (( EDIT_ONLY )) && continue

  (cd "$d" && GOWORK=off go mod tidy)
  # The module must build, vet and test on its own, from the published form:
  # no workspace, no replace.
  (cd "$d" && GOWORK=off go build ./... && GOWORK=off go vet ./... && GOWORK=off go test -count=1 ./...)

  git add -A "$d"
  git commit -q -m "release $(path_of "$d") $VERSION" --allow-empty
  git tag -a "$(tag_of "$d")" -m "$(path_of "$d") $VERSION"
  if (( PUSH )); then
    git push -q origin "$(tag_of "$d")"
    echo "   pushed $(tag_of "$d")"
  fi
done
(( EDIT_ONLY )) && { echo "go.mod files rewritten; review with: git diff -- '*go.mod'   (undo: git checkout -- .)"; exit 0; }
(( PUSH )) && git push -q origin HEAD
echo "released $VERSION"
