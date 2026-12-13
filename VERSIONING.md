# Versioning

`sbxshell` does not carry a hand-maintained version number. **The git tag is
the version.** Nothing in the source tree, the README or the CI files needs to
be edited when a release happens; you tag the commit and the build picks the
number up.

## The tag format

Tags are annotated and look like `v0.1.0`, `v1.4.0`, `v2.0.0-rc1` — a leading
`v` followed by [SemVer](https://semver.org/) `MAJOR.MINOR.PATCH`, optionally
with a pre-release suffix. The leading `v` is stripped for display, so the tag
`v0.1.0` prints `sbxshell 0.1.0`.

While the tool is pre-1.0 (`v0.x.y`) the `MINOR` field is the breaking axis and
`PATCH` is for fixes and additions.

## Where the number comes from

`version.go` resolves the version in this order, and prints the first hit:

| # | Source | Applies to | Example |
| --- | --- | --- | --- |
| 1 | `-ldflags "-X main.version=<tag>"` | release builds; the CI release job passes the tag here | `0.1.0` |
| 2 | `debug.ReadBuildInfo().Main.Version` | `go install <module>@vX.Y.Z` | `1.2.3` |
| 3 | the VCS stamp Go records for a build inside a checkout | any `go build` in the repo | `dev+4f2a9c1` |
| 4 | nothing | a build outside git, or `-buildvcs=false` with no `-X` | `dev` |

Source 3 is the "git fills it in" part: when the go command builds a module
inside a git checkout it stamps `vcs.revision`, `vcs.time` and `vcs.modified`
into the binary with no flags at all (`-buildvcs=auto`, the default). A `.dirty`
suffix means the working tree had uncommitted changes, so a `dev+…` version is
never mistaken for a release.

`version` must stay a package-level `string` variable named `main.version` —
`-X` can only patch that — and it must keep an **empty** initializer, because a
function call in the initializer would run after the linker patch and overwrite
it.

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
  string` with no value; a literal there would silently win over nothing and
  drift from the last tag.
- **Never reuse or move a published tag.** Users pin `v0.1.0`; re-pointing it
  makes two different binaries claim the same version. Cut `v0.1.1` instead.
- **Tag after the release commit, not before.** The tag must point at the commit
  you intend to ship, and release notes are written against it.
- **Do not delete `-buildvcs` from the local build.** Removing the VCS stamp only
  loses information; the release job already passes `-buildvcs=false` together
  with `-X`, so its output is unaffected.
- **Pre-releases are tags too.** `v0.2.0-rc1` builds and reports `0.2.0-rc1`;
  there is no separate channel and no version arithmetic in the code.
- The `-version` output stays a single line with no commit hash on release
  builds, so scripts can compare it to a tag with `=`/`contains`. Local
  development builds are the only ones that carry `dev+…`.
