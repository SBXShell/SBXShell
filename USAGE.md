# sbxshell — usage

Everything the [README](README.md) only summarizes: every flag, the config
file, examples, the SID cache, undo, and troubleshooting.

```
sbxshell [flags] [-- program-args...]
```

## Quick start

```powershell
# A confined interactive shell: writes only inside D:\work\scratch
sbxshell -path "D:\work\scratch" -integrity low -label low -exec cmd.exe

# Same thing, plus a scratch folder for the tools themselves
sbxshell -path "D:\work\scratch" -path "$env:TEMP\agent-scratch" `
         -integrity low -label low -exec pwsh.exe -args "-NoLogo"
```

If the child tries to write outside the granted folders it gets
`Access is denied`, and it can see that error and react to it.

## Flags

| Flag | Meaning |
| --- | --- |
| `-path <p>` | Sandbox path, directory or file. Repeatable; duplicates and nested duplicates are dropped. |
| `-exec <program>` | Program to run inside the sandbox. Required unless the config file names it. |
| `-args "<cmdline>"` | Arguments for the program, split with the same rules the C runtime and `CommandLineToArgvW` use. Positional arguments after the flags are appended to it. |
| `-config <file>` | JSON config file; explicit flags override it. |
| `-cwd <dir>` | Working directory. Defaults to the first directory path. |
| `-integrity <level>` | Integrity level of the **child process**: `medium` (default), `low`, `high`. |
| `-label <level>` | Integrity label written onto the **paths**: `none` (default), `medium`, `low`, `high`. `low` also installs the write allowlist, `medium` removes it again. |
| `-stdio <mode>` | `auto` (default), `inherit` or `pipe`. |
| `-temp <dir>` | Use this directory as the child's `TEMP`/`TMP` instead of a generated one. A directory you name is reused and never deleted. |
| `-recursive` | Force each directory root's label/ACL to be rewritten so Windows re-propagates inheritance over the existing children, even when the root already looks provisioned. This is the repair mode; it does not make `sbxshell` walk the children. |
| `-sidcache <file>` | Where the path → capability SID map is stored. See [The SID cache](#the-sid-cache). |
| `-restore <file>` | Standalone action: remove every capability grant recorded in that SID cache JSON, restore the Medium label, and drop the cleaned entries from the file. Needs no `-exec` or `-path`. See [Restoring from a SID cache](#restoring-from-a-sid-cache). |
| `-dry-run` | Print the plan; change nothing, launch nothing. |
| `-verbose` | Report the child's exit code after it ends. |
| `-version` | Print `sbxshell <version>` and exit `0`. |
| `-help` | Print the version and the usage text to stdout, exit `0`. `-h` and `--help` do the same. |
| `-license` | Print the version and the full license text to stdout, exit `0`. |

Flags are standard Go `flag` syntax: `-flag value` or `-flag=value`; a flag that
takes a value must not be given twice unless it is `-path`.

`-help`, `-license` and `-version` are **information flags**: each prints and
exits `0` before anything else happens. No config is loaded, no path is touched,
no token is built, no process is started, so `sbxshell -license` is safe on any
machine and needs no arguments. `-help` wins over `-license`, which wins over
`-version`. `-help` writes to stdout (so it can be piped); the usage text shown
after a usage *error* goes to stderr with exit code `2`.

All three name the build on their **first line**, so the version is answerable
from whichever flag you typed:

```text
> sbxshell -version
sbxshell 0.1.0

> sbxshell -help
sbxshell 0.1.0
usage: sbxshell [flags] [-- program-args...]
...
```

The version is the git tag for a build made at a tagged commit (`0.1.0`), gains
a `+dirty` suffix when the tree has uncommitted changes (`0.1.0+dirty`), and
turns into a Go pseudo-version when the build is past the tag
(`0.1.1-0.20261213205228-50fc2120c5d5`). A release build pins the tag explicitly
with `-ldflags -X`; see [VERSIONING.md](VERSIONING.md).

The license is compiled into the binary, which is what makes `-license` work
from a bare `.exe` — and is also how the MIT notice requirement is met for
binary-only distributions.

## Examples

```powershell
# Interactive shell confined to one folder
sbxshell -path "D:\work\scratch" -integrity low -label low -exec cmd.exe

# A directory and a file, with arguments containing spaces
sbxshell -path "D:\some path with space\123" -path "D:\some\file.txt" `
         -integrity low -label low -exec cmd.exe `
         -args "/k cd /d `"D:\some path with space\123`""

# Positional arguments are appended to -args
sbxshell -path "D:\work" -integrity low -label low -exec cmd.exe /c echo hi

# Run a build step with a different working directory
sbxshell -path "D:\repo\proj" -cwd "D:\repo\proj\src" `
         -integrity low -label low -exec msbuild.exe -args "proj.sln /t:Build"

# See what would happen, without touching anything
sbxshell -path "D:\work" -integrity low -label low -exec cmd.exe -dry-run

# Undo: give a folder its normal behavior back
sbxshell -path "D:\work" -label medium -exec cmd.exe

# Bulk undo: clean every grant recorded in a SID cache file
sbxshell -restore "C:\ProgramData\sbxshell\SIDCache.json"

# Everything from a config file
sbxshell -config config.json

# Nothing but information — no sandbox, no child process
sbxshell -help
sbxshell -license
sbxshell -version
```

The summary printed before launch tells you what actually happened:

```
sbxshell 0.2.0
  exec      : cmd.exe
  cwd       : D:\work\scratch
  process   : low (S-1-16-4096), writes restricted to low-or-below objects
  token     : restricted copy of your token (max privilege disabled, write-restricted), integrity=S-1-16-4096
  stdio     : auto
  temp      : C:\Users\you\AppData\Local\Temp\sbxshell-123456
  paths     : relabeled low via native API (2 object(s))
  allowlist : 2 capability SID(s), cached in C:\ProgramData\sbxshell\SIDCache.json
  sandbox   : D:\work\scratch (dir)
```

A rerun on an already-provisioned folder prints `paths     : already labeled low
(2 object(s))`, and `-dry-run` prints `would relabel …` instead of doing it.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | The child exited `0`, or an information flag (`-help`, `-license`, `-version`) was used and nothing ran. |
| *n* | The child's own exit code. |
| `1` | `sbxshell` itself failed — bad token, denied label, unusable cache, or an entry `-restore` could not clean. The child was not started. |
| `2` | Usage error: unknown flag, missing `-exec`, missing `-restore` path, invalid level. |

## Configuration file

```json
{
  "exec": "cmd.exe",
  "args": ["/k"],
  "paths": ["D:\\work\\scratch"],
  "cwd": "D:\\work\\scratch",
  "integrity": "low",
  "stdio": "auto",
  "recursive": false,
  "sidcache": "",
  "verbose": false,
  "dry_run": false,
  "env": {
    "inherit": true,
    "set": { "NPM_CONFIG_CACHE": "D:\\work\\scratch\\.npm" },
    "unset": ["AWS_SECRET_ACCESS_KEY"]
  },
  "temp": { "enabled": true, "dir": "" },
  "token": {
    "disable_max_privilege": true,
    "restricted_sids": [],
    "deny_only_sids": [],
    "sandbox_inert": false
  },
  "job": { "kill_on_exit": true },
  "label": { "level": "low" },
  "capability": { "enabled": true }
}
```

Every field is optional, and unknown fields are rejected so a typo fails loudly
instead of being ignored. `integrity` is the child process level and
`label.level` is the path label; they are independent, exactly like the flags.

- `env.inherit` starts from your environment; `false` uses a minimal block
  (`PATH`, `SystemRoot`, `USERPROFILE`, …). `env.set` adds or overrides;
  `env.unset` removes, case-insensitively.
- `temp.enabled` (default `true`) creates a private directory, labels it to the
  **child's** level, points `TEMP`/`TMP` at it, and deletes it when `sbxshell`
  exits. Without this most Windows tools fail inside a sandbox, because the
  inherited temp directory is at a higher integrity level. A directory given
  with `temp.dir` or `-temp` is reused and never deleted.
- `token.restricted_sids` adds a second access check: the child then additionally
  needs those SIDs for access. Empty by default because it breaks most programs.
  The write allowlist is separate and automatic: it uses the same mechanism
  (`WRITE_RESTRICTED` plus restricting SIDs) but forbids only writes, and only
  where you granted nothing.
- `token.disable_max_privilege` (default `true`) strips every privilege but
  `SeChangeNotifyPrivilege`.
- `job.kill_on_exit` (default `true`) puts the child tree in a job object that
  is killed when `sbxshell` exits, so a background grandchild cannot survive
  past the sandbox.
- `capability.enabled` (default `true`) installs the write allowlist whenever
  `label.level` is `low`, and removes it again on `medium`. Set it to `false` to
  get a plain integrity label with no per-path SIDs (and no sideways
  confinement).
- `sidcache` is the allowlist bookkeeping file; see below.

Command-line flags win over the file. `-path` on the command line **adds to**
the file's `paths` rather than replacing them, so a config file can carry the
baseline grants and a one-off run can add a scratch folder on top.

## The SID cache

The write allowlist needs a stable identity per granted path. `sbxshell` derives
it from the canonical path (resolved through `GetFinalPathNameByHandle`, then
folded to lower case) and records the result so it can be inspected and so every
spelling of one folder — `D:\A`, `d:\a\`, `D:\A\\`, `\\?\D:\A` — maps to the
same SID instead of stacking a second allow entry.

```json
{
  "version": 1,
  "sids": {
    "d:\\work\\scratch": "S-1-4-123456789-987654321"
  }
}
```

Locations, in order:

1. `%ProgramData%\sbxshell\SIDCache.json` — machine-wide, first choice.
2. `.sbxshell-SIDCache.json` in the working directory — used automatically if
   the first location cannot be written. `sbxshell` prints a `note:` saying so.
3. Neither works → exit with an error, before the child is launched.

An explicit `-sidcache <file>` **disables the fallback**: a path you named must
work, and a failure there is an error instead of a silent relocation. The parent
directory is created if missing.

A *malformed* cache is fatal wherever it lives, rather than quietly starting
over: rewriting it would orphan the ACEs already on disk and mint a second
identity for the same folder. Delete the file by hand if you really want to
start fresh, then run with `-recursive` to force a fresh root rewrite and
propagation.

The cache file, and the `%ProgramData%\sbxshell` directory, are labeled
**Medium**, so a Low-integrity sandbox cannot rewrite its own allowlist. The
working-directory fallback labels only the file, never the directory it has to
share with you.

## Children that already existed

`(OI)(CI)` inheritance covers objects created *after* the label is written, but
`SetNamedSecurityInfo` also runs Windows' inheritance pass over the children
that already exist. A grant therefore writes the root once and does no Go-side
tree walk: the existing children inherit the same capability ACE and Low label,
and the pre-existing-child problem is closed by Windows rather than by stamping
each child explicitly.

Reruns see the root already exact and do nothing. `-recursive` forces the root
rewrite so Windows re-runs the inheritance pass; that is how you repair a run
that was interrupted halfway through a large tree, without turning every child
into an explicit copy. Inherently, this is still Windows' best effort: a child
with a protected DACL or inheritance disabled keeps its own descriptor.

Trees provisioned by older sbxshell versions may still carry explicit copies of
the root's ACE and label on children. New grants do not add more; `-label medium`
and `-restore` remove them (see below).

## Undo

Labeling and granting are persistent. `-label medium` reverses both:

```powershell
sbxshell -path "D:\work\scratch" -label medium -exec cmd.exe
```

That removes the capability ACEs, the `Everyone` delete-child deny and the root
delete deny, and restores the Medium label. For a directory it still walks the
existing children: removing the root ACE already removes the inherited copies,
but older trees have explicit non-inherited copies that only the walk can
remove. Re-running a label on a path that already has it is a no-op that reports
`paths     : already labeled low (…)`.

## Restoring from a SID cache

`-label medium` needs every path on the command line. When a cache has
accumulated grants from several runs, or you no longer remember the paths,
`-restore` takes the cache file itself and undoes everything it records. It is a
standalone action: the other sandbox flags are ignored, and the information
flags (`-help`, `-license`, `-version`) still win if combined with it.

```powershell
sbxshell -restore "C:\ProgramData\sbxshell\SIDCache.json"
```

For every `path → SID` entry in that file it:

1. removes that capability SID's ACEs (the allow entry, the root `DENY DELETE`
   and the `Everyone` `FILE_DELETE_CHILD` deny) from the path and **all existing
   descendants**, restoring each object's label to Medium — the same end state
   as `-label medium`. The walk covers both generations: explicit copies left by
   older versions and inherited copies from the current root-only provisioning
   (a protected child that never inherited is checked and restored too);
2. drops the entry from the cache file.

Missing paths are dropped too, and an entry whose ACEs are already gone counts
as clean and is dropped: the cache is allowed to be stale after a partial
restore, and restoring the same file twice is harmless. An entry whose ACL write
fails stays in the cache and is reported, so a later run can retry it; the other
entries are still cleaned. The file is only rewritten when at least one entry
was dropped. As with `-label medium`, changing an object's DACL or label needs
write-owner/full control of it, so a path you do not own is reported rather than
forced.

## Troubleshooting

### The executable's own label

Windows applies the integrity label of the executable image to the resulting
process. If `sbxshell.exe` sits in a Low-labeled folder, it runs at Low integrity
and then cannot relabel anything above Low — it fails with `Access is denied`,
and even creating a directory in your `%TEMP%` fails.

`sbxshell` detects that case and prints a warning. Build the binary into a
folder that is not low-labeled. Relabeling the file afterwards also needs
write-owner rights on it, which is exactly what a foreign sandbox's ACL usually
withholds — and `sbxshell` refuses to relabel a path it cannot verify.

### `create temp dir ... Access is denied`

The child gets a private `TEMP`/`TMP`. `sbxshell` tries `%TEMP%` first, then
`%LOCALAPPDATA%\Temp`, and — when the process itself runs below Medium — the
folder the executable sits in, which is the one Low location such a process may
still be able to write. Whichever candidate works is used; if all of them are
refused, the error lists each attempt and says why.

On a Low process the cause is the section above: no-write-up refuses to create a
folder inside a Medium-integrity `%TEMP%`, whatever the DACL says. Either run
`sbxshell.exe` from a folder that is not low-labeled, or pass `-temp` with a
folder that process can write (a Low one). `-dry-run` needs no temp directory,
so it still works there.

### `Access is denied` while labeling a path

Changing a label or a DACL needs write-owner (full control) rights on that
object. For a folder provisioned by another sandbox, you do not have them. Pick
a folder you own, or report the denial — do not try to take ownership.

### `-label high` / `-integrity high` fails

Raising a token or an object above Medium needs `SeTcbPrivilege` /
`SeRelabelPrivilege`. That is SYSTEM-only by design; `high` exists for the
SYSTEM case, not for a normal user.

### `the child cannot write anywhere`

If you pass a `low` process without `-label low`, the note in the summary says
so: the child can only write to objects that are already Low. Either add
`-label low` for your workspace, or accept that the child writes almost nowhere.

### A write succeeds that you expected to fail

The allowlist covers only the paths you granted — a granted folder is fully
writable, including everything already inside it (that is the point). Also
remember that only *writes* are checked: reads and network access are not
confined.

### The summary shows `already labeled low`

Nothing was written; the object already matched. That is expected and is why
reruns are cheap.
