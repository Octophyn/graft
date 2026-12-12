# Frozen API baselines

One file per module that carries the v1 compatibility promise. Each lists every exported declaration of the module's packages, one per line, as `graft api snapshot` prints them.

`make api-check` (run in CI) compares the source with these files:

- removing or changing an exported declaration is **breaking** and fails the check;
- adding one is compatible, except adding a method to an interface (it breaks every implementer), which fails too.

Declarations whose doc comment has a paragraph starting `Internal:` or `Experimental:` (or whose package doc does) are left out of the baselines and outside the promise. See [Stability](../DevDocs/reference/stability.md). They are listed, with their reasons, in `cmd/graft/unpromised.txt` (embedded in the CLI so `graft upgrade` can warn about them); `make api-check` fails when that list is stale, and `make api-update` rewrites it with the baselines. Every exported declaration of a v1 module is either in a baseline or covered by an entry in that list (the methods and fields of an unpromised type go with the type).

An intentional, reviewed API change updates the baseline in the same commit: `make api-update`. A breaking one is a major version.
