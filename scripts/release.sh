#!/usr/bin/env bash
# Release Graft modules. Each module is versioned and tagged on its own
# (`v0.0.2` for the root, `web/v0.3.1`, `cache/redis/v0.1.0`...), so a release
# can cover every module or only the ones that changed.
#
#   scripts/release.sh v0.1.0                         # dry run: every module at v0.1.0
#   scripts/release.sh v0.1.1 web security            # dry run: only web and security, at v0.1.1
#   scripts/release.sh - web@v0.2.0 db@v0.1.3         # dry run: a version per module
#   scripts/release.sh v0.1.1 web --edit-only         # rewrite go.mod files only (inspect with git diff)
#   scripts/release.sh v0.1.1 web --apply --push      # edit, verify, commit, tag and push
#
# The first argument is the default version ("-" for none: then every module
# needs its own @version). Modules are named by directory ("." or "graft" for
# the root). With no module named, every publishable module is released.
#
# Sibling requirements: a module requires each Graft module it imports at the
# version released in this run if that sibling is part of it, and otherwise at
# the sibling's latest existing tag. A sibling that has never been tagged must be
# part of the run. Modules that depend on a released module but are not part of
# the run keep requiring the older version (listed in the plan); release them
# too if they need the new one.
#
# Why it pushes as it goes: `go mod tidy` for a module fetches the sibling
# modules it requires at those versions, so a sibling's tag must already be on
# the remote. Hence one module at a time, in dependency order, each tag pushed
# before the next module is tidied. The repository may be private: the script
# adds the module path to GOPRIVATE for its own run, and git needs credentials.
#
# Not published: bench/, e2e/ and integration/ (they stay on `replace` and are never tagged).
set -euo pipefail

SEMVER='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
usage() {
  echo "usage: $0 <vX.Y.Z | -> [module[@vX.Y.Z]...] [--edit-only | --apply [--push]]" >&2
  exit 2
}

DEFAULT="${1:-}"
shift || true
[[ "$DEFAULT" == "-" || "$DEFAULT" =~ $SEMVER ]] || usage
APPLY=0 PUSH=0 EDIT_ONLY=0
SPECS=()
for a in "$@"; do
  case "$a" in
    --apply) APPLY=1 ;;
    --push) PUSH=1 ;;
    --edit-only) EDIT_ONLY=1 ;;
    -*) echo "unknown flag $a" >&2; usage ;;
    *) SPECS+=("$a") ;;
  esac
done

cd "$(git rev-parse --show-toplevel)"
PREFIX="$(awk '$1=="module"{print $2; exit}' go.mod)"   # the root module path, e.g. github.com/<owner>/graft

# Dependency order (a module comes after everything it requires). The check below
# fails if a module is added to go.work and forgotten here.
ORDER=(
  .
  web
  web/msgpack
  web/protobuf
  actuator
  cache
  cache/redis
  db
  events
  resilience
  httpclient
  jobs
  messaging
  messaging/avro
  messaging/kafka
  messaging/nats
  messaging/protobuf
  messaging/rabbitmq
  messaging/sqs
  otel
  outbox
  resilience/shed
  rpc
  secrets/aws
  secrets/azure
  secrets/gcp
  secrets/vault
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

tag_of() { [[ "$1" == "." ]] && echo "$2" || echo "$1/$2"; }   # dir, version -> tag
path_of() { [[ "$1" == "." ]] && echo "$PREFIX" || echo "$PREFIX/$1"; }
dir_of() { [[ "$1" == "$PREFIX" ]] && echo "." || echo "${1#"$PREFIX"/}"; }
name_of() { [[ "$1" == "." ]] && echo "graft" || echo "$1"; }

siblings_of() { # dir -> module paths of the Graft modules its go.mod names
  grep -oE "${PREFIX//./\\.}[A-Za-z0-9/_.-]*" "$1/go.mod" | sort -u | grep -vxF "$(path_of "$1")" || true
}

# Each module must come after the siblings it requires.
declare -A pos
for i in "${!ORDER[@]}"; do pos["${ORDER[$i]}"]=$i; done
for d in "${ORDER[@]}"; do
  for dep in $(siblings_of "$d"); do
    drel="$(dir_of "$dep")"
    [[ -n "${pos[$drel]:-}" && "${pos[$drel]}" -lt "${pos[$d]}" ]] || { echo "error: $d requires $drel, which is not released before it" >&2; exit 1; }
  done
done

# What this run releases: dir -> version.
declare -A REL
if (( ${#SPECS[@]} == 0 )); then
  [[ "$DEFAULT" != "-" ]] || { echo "error: no default version and no module named" >&2; usage; }
  for d in "${ORDER[@]}"; do REL["$d"]="$DEFAULT"; done
else
  for s in "${SPECS[@]}"; do
    m="${s%%@*}" v="$DEFAULT"
    [[ "$s" == *@* ]] && v="${s#*@}"
    m="${m%/}"; [[ "$m" == "graft" || "$m" == "" ]] && m="."
    [[ -n "${pos[$m]:-}" ]] || { echo "error: '$m' is not a publishable module (one of: ${ORDER[*]})" >&2; exit 1; }
    [[ "$v" =~ $SEMVER ]] || { echo "error: no valid version for '$(name_of "$m")' (give $m@vX.Y.Z or a default version)" >&2; exit 1; }
    REL["$m"]="$v"
  done
fi

# Tags on the remote are the truth: fetch them before resolving versions.
git fetch -q --tags origin 2>/dev/null || echo "warning: could not fetch tags from origin; using local tags" >&2

latest_tag() { # dir -> latest released version of that module, or empty
  local pat; [[ "$1" == "." ]] && pat='v*' || pat="$1/v*"
  git tag -l "$pat" | sed "s#^$( [[ "$1" == "." ]] || echo "$1/" )##" | { grep -E "$SEMVER" || true; } | sort -V | tail -1
}
version_for() { # sibling dir -> version this run's modules should require
  if [[ -n "${REL[$1]:-}" ]]; then echo "${REL[$1]}"; else latest_tag "$1"; fi
}
newer() { [[ "$1" != "$2" && "$(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -1)" == "$1" ]]; }

# Validate: new tags, moving forward, every sibling resolvable.
for d in "${ORDER[@]}"; do
  [[ -n "${REL[$d]:-}" ]] || continue
  v="${REL[$d]}" t="$(tag_of "$d" "${REL[$d]}")"
  git rev-parse -q --verify "refs/tags/$t" >/dev/null && { echo "error: tag $t already exists (tags are never moved: pick a new version)" >&2; exit 1; }
  prev="$(latest_tag "$d")"
  [[ -z "$prev" ]] || newer "$v" "$prev" || { echo "error: $(name_of "$d") $v is not newer than its latest release $prev" >&2; exit 1; }
  for dep in $(siblings_of "$d"); do
    [[ -n "$(version_for "$(dir_of "$dep")")" ]] || { echo "error: $(name_of "$d") requires $(name_of "$(dir_of "$dep")"), which has never been released; include it in this run" >&2; exit 1; }
  done
done

echo "plan (dependency order):"
for d in "${ORDER[@]}"; do
  [[ -n "${REL[$d]:-}" ]] || continue
  reqs=""
  for dep in $(siblings_of "$d"); do reqs+="$(name_of "$(dir_of "$dep")")@$(version_for "$(dir_of "$dep")") "; done
  prev="$(latest_tag "$d")"
  printf '  %-30s (was %s)  requires: %s\n' "$(tag_of "$d" "${REL[$d]}")" "${prev:-unreleased}" "${reqs:-nothing}"
done
stale=""
for d in "${ORDER[@]}"; do
  [[ -z "${REL[$d]:-}" ]] || continue
  for dep in $(siblings_of "$d"); do
    [[ -n "${REL[$(dir_of "$dep")]:-}" ]] && { stale+="  $(name_of "$d") (requires $(name_of "$(dir_of "$dep")"))"$'\n'; break; }
  done
done
[[ -z "$stale" ]] || printf 'not in this run, and keep requiring the previous version of a released module:\n%s' "$stale"
echo "never published: ${SKIP[*]}"

if (( ! APPLY && ! EDIT_ONLY )); then
  echo "dry run. Re-run with --edit-only to rewrite the go.mod files, or --apply --push to release."
  exit 0
fi

if (( APPLY )); then
  [[ -z "$(git status --porcelain)" ]] || { echo "error: the working tree is not clean; commit or stash first" >&2; exit 1; }
  (( PUSH )) || echo "note: without --push, tidying a module whose sibling was released in this run fails (it needs the tag on the remote)"
  # The repository may be private: fetch Graft's own modules directly, not through the public proxy.
  case ",$(go env GOPRIVATE)," in
    *",$PREFIX,"*|*",${PREFIX%/*}/*,"*) ;;
    *) export GOPRIVATE="$(go env GOPRIVATE)${GOPRIVATE:+,}$PREFIX"; GOPRIVATE="${GOPRIVATE#,}" ;;
  esac
fi

for d in "${ORDER[@]}"; do
  [[ -n "${REL[$d]:-}" ]] || continue
  v="${REL[$d]}"
  echo "== $(path_of "$d") $v"
  for dep in $(siblings_of "$d"); do
    (cd "$d" && go mod edit -dropreplace="$dep" -require="$dep@$(version_for "$(dir_of "$dep")")")
  done
  (( EDIT_ONLY )) && continue

  (cd "$d" && GOWORK=off go mod tidy)
  # The module must build, vet and test on its own, from the published form:
  # no workspace, no replace.
  (cd "$d" && GOWORK=off go build ./... && GOWORK=off go vet ./... && GOWORK=off go test -count=1 ./...)

  git add -A "$d"
  git commit -q -m "release $(path_of "$d") $v" --allow-empty
  git tag -a "$(tag_of "$d" "$v")" -m "$(path_of "$d") $v"
  if (( PUSH )); then
    git push -q origin "$(tag_of "$d" "$v")"
    echo "   pushed $(tag_of "$d" "$v")"
  fi
done
(( EDIT_ONLY )) && { echo "go.mod files rewritten; review with: git diff -- '*go.mod'   (undo: git checkout -- .)"; exit 0; }
(( PUSH )) && git push -q origin HEAD
echo "released: $(for d in "${ORDER[@]}"; do [[ -n "${REL[$d]:-}" ]] && printf '%s ' "$(tag_of "$d" "${REL[$d]}")"; done)"
