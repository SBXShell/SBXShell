# Versioning

`sbxshell` does not carry a hand-maintained version number. **The git tag is
the version.** Nothing in the source tree, the README or the CI files needs to
be edited when a release happens; you tag the commit and the build picks the
number up on its own.

## The tag format

Tags are annotated and look like `v0.1.0`, `v1.4.0`, `v2.0.0-rc1` — a leading
`v` followed by [SemVer](https://semver.org/) `MAJOR.MINOR.PATCH`, optionally
with a pre-release suffix. The leading `v` is stripped for display, so the tag
`v0.1.0` prints `sbxshell 0.1.0`.

While the tool is pre-1.0 (`v0.x.y`) the `MINOR` field is the breaking axis and
`PATCH` is for fixes and additions.

## Where the number comes from

`version.go` resolves the version in this order and prints the first hit:

| # | Source | Example |
| --- | --- | --- |
| 1 | `-ldflags "-X main.version=<tag>"` — what the release job passes | `0.1.0` |
| 2 | the main module version the go command derives from the tag | `0.1.0` |
| 3 | … the same, with uncommitted changes | `0.1.0+dirty` |
| 4 | … the same, on a commit *after* the tag | `0.1.1-0.20261213205228-50fc2120c5d5` |
| 5 | … the same, with no tag in the repository at all | `0.0.0-20261213205228-50fc2120c5d5` |
| 6 | the VCS stamp, when no module version was derived (module in a subdirectory, say) | `dev+50fc212` |
| 7 | nothing: `-buildvcs=false` and no `-X` | `dev` |

Rows 2–5 are the "git fills it in" part and need **no build flags at all**.
Since Go 1.24 the go command sets the main module's version in the binary from
the VCS tag and/or commit, and appends `+dirty` when the working tree has
uncommitted changes ([Go 1.24 release notes](https://go.dev/doc/go1.24), issue
[golang/go#50603](https://github.com/golang/go/issues/50603)). So a plain
`go build` on a clean, tagged commit already reports the tag, and rows 4–5 —
[Go pseudo-versions](https://go.dev/ref/mod#pseudo-versions) — are what a commit
past the tag or an untagged repository reports instead:

- `0.1.1-0.20261213205228-50fc2120c5d5` sorts **after** `0.1.0` and before
  `0.1.1` (the `-0.` marks it as a pre-release), so it can never be mistaken for
  a published version;
- the timestamp is UTC commit time and the tail is the commit hash, so the
  version identifies the exact tree;
- `.dirty`/`+dirty` never appears on a release build: CI builds a committed tag.

`version` must stay a package-level `string` variable named `main.version` —
`-X` can only patch that — and it must keep an **empty** initializer, because a
function call in the initializer would run after the linker patch, overwrite it,
and silently fall back to the derived version.

## Where the version shows up

- `sbxshell -version` — one line, `sbxshell <version>`.
- `sbxshell -help` (and `-h`, `--help`) — first line of the usage text.
- `sbxshell -license` — first line, above the terms.
- the run summary printed before the child starts.

All four report the same string, so "which build am I running?" is answerable
from whichever flag the user happened to type.

## Cutting a release

```powershell
# 1. the commit that ships the release, with a release-style message
git add -A
git commit -m "release: v0.1.0 - basic features and ..."

# 2. tag it (annotated, so the tag carries a message and a date)
git tag -a v0.1.0 -m "sbxshell v0.1.0"

# 3. publish
git push origin main
git push origin v0.1.0
```

Then publish a GitHub release from the tag. `.github/workflows/release.yml`
reads the tag, builds with `-X main.version=<tag without v>`, and **fails the
job** if the produced binary's `-version` does not contain the tag — so a
release whose binaries misreport themselves cannot be published.

A draft release counts too: the workflow runs on `published`, so promoting a
draft to published builds and attaches the artifacts.

## Rules

- **Never hardcode a version in the source.** `version.go` holds `var version
  string` with no value; a literal there would win over nothing and drift from
  the last tag.
- **Never reuse or move a published tag.** Users pin `v0.1.0`; re-pointing it
  makes two different binaries claim the same version. Cut `v0.1.1` instead.
- **Tag after the release commit, not before.** The tag must point at the commit
  you intend to ship, and release notes are written against it.
- **Do not assert a literal version in CI.** The derived version moves with
  every commit: tag `v0.1.0`, then commit once, and the automatic version is
  already `0.1.1-0.<timestamp>-<sha>`. `.github/workflows/ci.yml` therefore
  checks the *shape* (`sbxshell <token>`) and that `-help`/`-license` start with
  the same line; only the release job matches against the tag.
- **Keep `-buildvcs` on for ordinary builds.** Removing the VCS stamp only
  discards information; the release job passes `-buildvcs=false` together with
  `-X`, so its output is unaffected.
- **Pre-releases are tags too.** `v0.2.0-rc1` builds and reports `0.2.0-rc1`;
  there is no separate channel and no version arithmetic in the code.
