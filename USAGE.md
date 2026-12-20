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
| `-path <p>` | Sandbox path, directory or file. Repeatable; duplicates and nested duplicates are dropped. In MXC mode these are read-write grants. |
| `-readpath <p>` | Read-only MXC path grant, directory or file. Repeatable. Requires `-mxc`; see [The MXC backend](#the-mxc-backend). |
| `-mxc` | Use the MXC ProcessContainer backend instead of the token/label/ACL backend. Boolean, no path value. See [The MXC backend](#the-mxc-backend). |
| `-exec <program>` | Program to run inside the sandbox. Required unless the config file names it. |
| `-args "<cmdline>"` | Arguments for the program, split with the same rules the C runtime and `CommandLineToArgvW` use. Positional arguments after the flags are appended to it. |
| `-config <file>` | JSON config file; explicit flags override it. |
| `-cwd <dir>` | Working directory. Defaults to the first directory path. MXC mode requires it to be inside a grant. |
| `-integrity <level>` | Integrity level of the **child process**: `medium` (default), `low`, `high`. MXC mode accepts only `medium`. |
| `-label <level>` | Integrity label written onto the **paths**: `none` (default), `medium`, `low`, `high`. `low` also installs the write allowlist, `medium` removes it again. MXC mode accepts only `none`. |
| `-stdio <mode>` | `auto` (default), `inherit` or `pipe`. MXC mode accepts `pipe` (or `auto` without a console); `inherit` is refused. `-exec :shell:` accepts `auto` or `pipe` and always uses pipes. |
| `-shell-banner` | Show the `:shell:` startup help block. Default `true`; use `-shell-banner=false` to hide it. Only affects `-exec :shell:`. |
| `-shell-denials <mode>` | Denial diagnostics for `-exec :shell:`: `hints` (default) or `capture`. `capture` needs an MXC DLL that exposes capture metadata. |
| `-temp <dir>` | Use this directory as the child's `TEMP`/`TMP` instead of a generated one. A directory you name is reused and never deleted. Not allowed with `-mxc`; MXC supplies its container profile. |
| `-recursive` | Force each directory root's label/ACL to be rewritten so Windows re-propagates inheritance over the existing children, even when the root already looks provisioned. This is the repair mode; it does not make `sbxshell` walk the children. Not allowed with `-mxc`. |
| `-sidcache <file>` | Where the path → capability SID map is stored. See [The SID cache](#the-sid-cache). Not allowed with `-mxc`. |
| `-restore <file>` | Standalone action: remove every capability grant recorded in that SID cache JSON, restore the Medium label, and drop the cleaned entries from the file. Needs no `-exec` or `-path`. Cannot be combined with `-mxc`. See [Restoring from a SID cache](#restoring-from-a-sid-cache). |
| `-dry-run` | Print the plan; change nothing, launch nothing. In MXC mode this runs local validation plus the MXC host-support probe, and never spawns a child. |
| `-verbose` | Report the child's exit code after it ends. |
| `-version` | Print `sbxshell <version>` and exit `0`. |
| `-help` | Print the version and the usage text to stdout, exit `0`. `-h` and `--help` do the same. |
| `-license` | Print the version and the full license text to stdout, exit `0`. |

Flags are standard Go `flag` syntax: `-flag value` or `-flag=value`; a flag that
takes a value must not be given twice unless it is `-path` or `-readpath`.
`-mxc` is a boolean and takes no path value: use `-path` or `-readpath`.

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

# MXC ProcessContainer: read-write work, read-only reference
sbxshell -mxc -path "D:\work" -readpath "C:\Users\you\reference" `
         -cwd "D:\work" -stdio pipe -exec cmd.exe -args "/c dir"

# Self-contained cmd-compatible shell in MXC (no cmd.exe dependency)
sbxshell -mxc -path "D:\work" -cwd "D:\work" -stdio pipe -exec :shell:

# The same shell, with transient denial capture and no startup help
sbxshell -mxc -path "D:\work" -cwd "D:\work" -stdio pipe -exec :shell: `
         -shell-banner=false -shell-denials capture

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
| `1` | `sbxshell` itself failed — bad token, denied label, unusable cache, MXC load/probe/spawn/relay/cleanup failure, or an entry `-restore` could not clean. |
| `2` | Usage error: unknown flag, missing `-exec`, missing `-restore` path, invalid level, an MXC conflict, or an invalid MXC path/environment. |
| `130` | An explicit MXC cancellation (Ctrl+C or signal); sbxshell killed the MXC child and cleaned up. |

## Configuration file

```json
{
  "exec": "cmd.exe",
  "args": ["/k"],
  "paths": ["D:\\work\\scratch"],
  "read_paths": [],
  "cwd": "D:\\work\\scratch",
  "mxc": false,
  "integrity": "low",
  "stdio": "auto",
  "recursive": false,
  "sidcache": "",
  "verbose": false,
  "dry_run": false,
  "shell_banner": true,
  "shell_denials": "hints",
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

- `mxc` selects the MXC ProcessContainer backend. `read_paths` are read-only
  MXC grants; they are rejected when `mxc` is false. `-mxc=false` overrides
  `"mxc": true`, and `-readpath` on the command line adds to `read_paths`. See
  [The MXC backend](#the-mxc-backend).
- `shell_banner` (default `true`) and `shell_denials` (`"hints"`, the default, or
  `"capture"`) configure the `-exec :shell:` command loop. They have no effect
  on other programs, and `shell_denials: "capture"` is rejected unless `exec` is
  `:shell:` and the MXC DLL exposes capture metadata. `-shell-banner` and
  `-shell-denials` override them. See
  [The self-contained shell](#the-self-contained-shell).
- `env.inherit` starts from your environment; `false` uses a minimal block
  (`PATH`, `SystemRoot`, `USERPROFILE`, …). `env.set` adds or overrides;
  `env.unset` removes, case-insensitively.
- `temp.enabled` (default `true`) creates a private directory, labels it to the
  **child's** level, points `TEMP`/`TMP` at it, and deletes it when `sbxshell`
  exits. Without this most Windows tools fail inside a sandbox, because the
  inherited temp directory is at a higher integrity level. A directory given
  with `temp.dir` or `-temp` is reused and never deleted. MXC mode rejects both
  an explicit directory and `temp.enabled: false`; the default-on setting is
  accepted but not provisioned, because MXC supplies the only temp workspace.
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

Command-line flags win over the file. `-path` and `-readpath` on the command
line **add to** the file's `paths` and `read_paths` rather than replacing them,
so a config file can carry the baseline grants and a one-off run can add a
scratch folder on top. `-mxc=false` can turn off a file's `"mxc": true`.

## The MXC backend

`-mxc` runs the child under Microsoft Execution Containers' `processcontainer`
tier instead of building a restricted token and writing ACLs/labels. The flag is
boolean and takes no value. The config equivalent is `"mxc": true`;
`-mxc=false` overrides `"mxc": true`. `-path` grants are read-write, repeatable
`-readpath` grants (config `read_paths`) are read-only, and at least one grant
of either kind is required. MXC mode needs a working directory inside a
read-write or read-only grant: pass `-cwd`, or use a directory as the first
`-path` so it becomes the default. Volume roots are refused for both kinds of
grant; name a path below the root. `SYSTEMROOT` and `LOCALAPPDATA` must be
present and nonempty in the effective child environment.

### The DLL

`mxc_ffi.dll` is the only MXC file needed for this mode. It is loaded
dynamically: no CGo, no static MXC link, no `wxc-exec.exe`, no policy file and
no base64 request. The lookup order is:

1. the directory containing `sbxshell.exe`;
2. `%SystemRoot%\System32`.

`PATH`, the current directory and configured paths are never used. A file that
exists beside sbxshell but cannot be loaded is a hard failure; sbxshell does not
fall through to System32. The DLL must be exactly version `1.3.0`, match
sbxshell's architecture, advertise the `processcontainer` backend and export the
required functions. A missing or invalid DLL, missing export, unsupported host,
or any MXC failure is fatal: there is no fallback to the ACL backend. The user
supplies the DLL under its own license, and sbxshell does not bundle it.

### Directory listing

ProcessContainer separates file-content access from directory enumeration.
The request adds `processContainer.filesystem.enumeratePaths` for the volume
root of every read-write and read-only grant. This is what lets `cmd.exe`'s
`dir` work: cmd opens the volume root for volume metadata even for a relative
listing. The enumeration grant exposes directory names across those volumes,
but it does not grant file reads or writes outside `-path`/`-readpath`. The
summary prints the roots on an `enumerate` line. The field requires a Windows
BaseContainer host with PSEC 1.1 `fs_enumerate` support; a host that cannot
enforce it fails the host-support probe rather than running a shell whose
directory listings silently fail.

### What MXC mode does not do

MXC mode creates no restricted token, DACL, ACE, integrity label, sbxshell
private temp directory, SID cache or restore state. Settings that would imply
that work are rejected rather than ignored:

- `-label` other than `none`;
- `-integrity` other than `medium`;
- token restrictions (`token.restricted_sids`, `token.deny_only_sids`,
  `token.sandbox_inert`, or `token.disable_max_privilege: false`);
- `capability.enabled: false`;
- `job.kill_on_exit: false`, because MXC always destroys the container on exit;
- `-recursive`;
- `-sidcache` or a configured `sidcache`;
- `-restore` combined with `-mxc`;
- `-temp`, `temp.dir`, or `temp.enabled: false`;
- `env.set` or `env.unset` of `LOCALAPPDATA`, `TEMP` or `TMP`;
- `-stdio inherit`, or `-stdio auto` when sbxshell has a console, except that
  `-exec :shell:` accepts `auto` and always uses pipes;
- `-args` with `-exec :shell:`;
- `-readpath` / `read_paths` without `-mxc`.

MXC owns the child lifecycle: sbxshell uses MXC's kill/free operations rather
than the ACL backend's job object.

### The container profile

The child's `%TEMP%`, `%TMP%` and `%LOCALAPPDATA%` point at the implicit MXC
container profile, not at the host values. That profile, including its `Temp`
directory, is writable without an explicit `-path` grant; MXC creates and
removes it, and sbxshell does not create, label or clean it. The host's original
temp and local-app-data directories are not visible inside the container unless
they are named as grants. `-dry-run` and the summary show the explicit grants
plus the derived enumerate roots.

### Request, network and UI posture

The request uses schema `1.0.0` with `containment: "processcontainer"`,
`destroyOnExit: true`, `preservePolicy: false`, an explicit cwd, the effective
child environment with `inheritDefaultEnv: false`, no timeout, the read-write
and read-only grants as `filesystem` paths, and their volume roots in
`processContainer.filesystem.enumeratePaths`. There is no sbxshell temp grant
and no `deniedPaths`.

Network egress, ingress and host loopback are requested as `allow`; UI
restrictions are disabled, clipboard is `all`, injection is enabled, and the
process container requests the `internetClient` and
`privateNetworkClientServer` capabilities. These values are fixed in this cut;
there are no MXC-specific flags or config fields for them. A host that cannot
enforce this posture fails the host-support probe.

### Stdio, exit status and dry run

A normal MXC program is run-to-completion and does not attach to the host
console. It spawns with pipe stdio and relays stdin, stdout and stderr
concurrently, so a child that writes large amounts to both streams does not
deadlock. The FFI PTY path and console inheritance are not available. The
exception is `-exec :shell:`, which runs a command loop over the pipes, creates
a fresh container for each command line, and relays the host's stdin to that
line's children through the worker's pipe; see
[The self-contained shell](#the-self-contained-shell). A normal child exit
propagates its exit code exactly; an explicit cancellation returns `130`, and
a relay or cleanup failure returns nonzero. MXC's internal `-1` for a killed
child is not passed through as the shell's exit code.

`-dry-run` loads and checks the DLL, performs the MXC host-support probe on the
same request bytes a real spawn would use, prints the resolved DLL path and
version, and never spawns a child. It says explicitly that this is preflight plus
host support, not a guarantee that MXC will accept every policy detail at spawn
time.

The summary printed before launch identifies the backend and the DLL:

```
sbxshell 0.2.0
  exec      : cmd.exe
  args      : /c dir
  cwd       : D:\work
  backend   : MXC ProcessContainer
  dll       : C:\Program Files\sbxshell\mxc_ffi.dll
  version   : 1.3.0
  support   : base-container
  stdio     : pipe
  hardening : none: no restricted token, DACL, label, sbxshell temp or SID cache
  rw paths  : D:\work
  ro paths  : none
  enumerate : D:\
```

## The self-contained shell

`-exec :shell:` starts a command loop implemented by `sbxshell`; it does not
use `cmd.exe` for parsing, builtins or orchestration. It is MXC-only:
`-mxc` is required, and the working directory must be inside a grant. `-args`
is rejected, and `-stdio inherit` is rejected; `-stdio auto` and `-stdio pipe`
are both accepted and used as pipes.

The host process never parses or executes a user command line. For each line it
starts a hidden worker (`sbxshell.exe --sbxshell-worker …`) in a fresh MXC
container and sends the raw line plus the session cwd, environment and
errorlevel. The worker parses and runs the line inside the container. Stdout is
passed through raw. The worker's stderr carries user stderr plus framed state,
and the host applies the final state only after the worker exits and the output
streams drain. A worker crash, timeout, missing frame or invalid frame leaves
the session state unchanged. Child stderr cannot forge state: only the worker's
framed control records are `STATE`; child output is always `DATA`.

The host also relays its own stdin. MXC's pipe mode gives the host only the
write end of a child's stdin pipe, so the worker is started through a hidden
helper with inherited stdio and the host keeps a copy of the read end. While a
line runs, the host forwards buffered stdin into the worker, and external
children inherit that pipe: a bare `cmd.exe` can read commands from it. After
the worker exits the host recovers bytes still in the pipe and returns them to
the shell, so a child that does not read stdin cannot consume later command
lines. The child sees a pipe, not a console; MXC container processes are not
attached to the host console, so console-only programs and console APIs remain
unavailable. EOF on the host's stdin becomes EOF for the child. The per-line
helper request and result are staged in a transient
`%TEMP%\sbxshell-mxc-request-<random>.json` file that the host removes after the
helper exits.

State persists from line to line: cwd, environment variables and errorlevel.
The session environment starts from the environment `sbxshell` passes into the
container; MXC adds its own container values, and only the worker's non-MXC
changes are carried forward. `TEMP`, `TMP` and `LOCALAPPDATA` stay at MXC's
container values.

### Syntax and builtins

The parser accepts a cmd-like subset:

- `%VAR%` expansion at parse time; an undefined name stays literal. Dynamic
  names include `%CD%`, `%ERRORLEVEL%`, `%DATE%`, `%TIME%` and `%RANDOM%`.
- double quotes, `^` escapes, leading `@`, and `rem` / `::` comments;
- `&`, `&&`, `||`, `|`, `<`, `>`, `>>`, `2>`, `2>>`, `2>&1`, `1>&2`, and a
  single-line `( ... )` group.

The builtins are:

```text
cd / chdir    dir          type         copy         move
del / erase   mkdir / md   rmdir / rd   echo         set
path          ver          exit         help         rem
```

They use cmd-style switches. Unsupported switches fail with an error rather
than prompting. In particular, wildcard deletion and recursive deletion need
`/q`, and overwriting an existing copy or move destination needs `/y`; prompts
are not available. `help` and `COMMAND /?` print the generated reference.

External commands are resolved from the session cwd and `PATH`. Only `.exe` and
`.com` images are started directly. A direct `.bat`, `.cmd` or bare batch shim
is rejected with the message `batch files are not run directly; use: cmd /c
…`; run it explicitly through `cmd /c` when batch semantics are wanted. A
direct `cmd` or `cmd.exe` invocation is allowed and is resolved from cwd/`PATH`,
not `COMSPEC`. External processes are created with `CreateProcessW` using the
resolved image and the expanded command line beginning with the command as
typed, so arguments are not re-quoted through an argv array. A child's stdin is
the shell's stdin relayed through the worker's pipe, so interactive line input
works and a bare `cmd.exe` is usable; the child still sees a pipe, not a
console. Pipelines connect their stages with pipes.

### Errorlevel and exit

External exits propagate their code. A command that cannot be found sets
errorlevel `9009`; a builtin or syntax failure sets `1`; a pipeline sets the
result of its last stage. `exit N` and `exit /b N` override the code and end
the loop. End of input returns the last errorlevel as the `sbxshell` exit code.
An interrupt ends the current command line with errorlevel `130` and the loop
continues. A final `exit` with no argument uses the current errorlevel.

### Limits

One line is one command, up to 16,000 characters and no NUL bytes. This
version has no delayed expansion, `%VAR%` substring or substitution forms,
batch parameters, `if`, `for`, `call`, `goto`, labels, `setlocal`, `set /a`,
`set /p`, `pushd`/`popd`, `start`, `pause`, or multi-line constructs. It is not
a complete cmd or batch implementation; use `cmd /c …` when exact behavior is
required. Children use pipe stdio, not a console, so console-only programs and
programs that call console APIs directly do not work; a bare `cmd.exe` reads
line input correctly.

### Startup help and denial diagnostics

The startup help block is generated from the same command registry as `help`.
It is enabled by default, goes to stdout when stdin and stdout are both
consoles and to stderr otherwise, and can be hidden with
`-shell-banner=false` or `"shell_banner": false`.

Denial diagnostics have two modes:

- `hints` (default) is read-only. The host keeps a bounded 64 KiB in-memory tail
  of the worker's stderr and, after a command whose errorlevel or stderr
  indicates an access denial or process-initialization failure, prints a short
  reminder to check the read/write and read-only grants. It writes no capture
  files. The message says so and points at `-shell-denials capture`.
- `capture` asks MXC to record denials for the command line. MXC writes the
  capture files for that line; the host reports them to stderr after the worker
  exits and then deletes the actionable JSON, its verbose sibling and any ETL
  before the next prompt. A failed removal is reported with its path. The
  report includes file, network and capability denials on every exit; when the
  command failed it also includes verbose unsupported-object events (for example
  a named `Directory` object under `BaseNamedObjects`). UI, registry and other
  noise is suppressed. Entries are deduplicated and capped, and MXC's own
  truncation markers are reported. With no reportable entries, nothing is
  printed. The header calls these *recorded denials* and says they are evidence
  of access checks, not proof that they caused the exit code.

`capture` needs an MXC DLL that exports extended spawn, terminal wait, output
metadata and warnings retrieval; otherwise `sbxshell` fails before starting the
loop. Set the mode with `-shell-denials capture` or `"shell_denials": "capture"`.
The setting `"capture"` is rejected unless `-exec` is `:shell:`.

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

On the default ACL backend, the child gets a private `TEMP`/`TMP`. `sbxshell`
tries `%TEMP%` first, then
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

On the default ACL backend, the allowlist covers only the paths you granted — a
granted folder is fully writable, including everything already inside it (that
is the point). Also remember that only *writes* are checked: reads and network
access are not confined there.

### The summary shows `already labeled low`

Nothing was written; the object already matched. That is expected and is why
reruns are cheap.

### MXC: `mxc_ffi.dll` was not found or was rejected

sbxshell looks beside `sbxshell.exe`, then in native `%SystemRoot%\System32`. If
the app-local file exists but cannot be loaded, that is a hard failure; remove
or replace it rather than expecting a System32 copy to be tried. Check the
version (`1.3.0`), the architecture (amd64 or arm64 to match sbxshell), the
`processcontainer` backend, and whether the file is a complete DLL. `-dry-run`
prints the resolved path and version without spawning. MXC mode has no ACL
fallback: a missing or invalid DLL is fatal, and no MXC binary is shipped with
sbxshell.

### MXC: `dir` says access is denied

MXC ProcessContainer does not derive directory-enumeration access from
`-path` or `-readpath`; those grant file reads and writes. sbxshell adds the
volume root of each grant to `processContainer.filesystem.enumeratePaths` so
`cmd.exe` can read the volume metadata a listing needs. If directory listings
still fail, confirm the host supports `fs_enumerate` and use `-dry-run` to see
the enumerate roots. Directory names on those volumes are visible; file
content outside the grants remains denied.

### `MXC mode cannot inherit the console`

A normal MXC program is run-to-completion over pipes. Pass `-stdio pipe`;
`-stdio auto` is also refused when sbxshell itself has a console.
`-exec :shell:` is the exception: it accepts `auto` and `pipe`, always uses
pipes, and runs its own command loop. Interactive console and PTY support are
not part of this backend yet.

### `-exec :shell:` prints the startup help on stderr

The help block goes to stdout only when both stdin and stdout are consoles.
When the loop is driven through pipes — the usual MXC case — it goes to stderr.
Use `-shell-banner=false` or `"shell_banner": false` to hide it.

### `-exec :shell:`: a batch file is rejected

A direct `.bat`, `.cmd` or bare batch shim is not started by the shell. Use
`cmd /c name.bat` when batch semantics are required. This is deliberate: the
self-contained shell does not implement cmd batch execution, and silently
running a batch file with different semantics would be worse than refusing it.

### `-exec :shell:`: capture diagnostics are unavailable

`-shell-denials capture` requires an MXC DLL that exports extended spawn,
terminal wait, output metadata and warnings retrieval. If the DLL is older or
incomplete, `sbxshell` fails before starting the loop instead of silently
falling back to files or to hints. Use `-shell-denials hints` (the default) or
a compatible DLL.

### `-exec :shell:`: a command reports access denied

Check that the path or object is inside the read/write and read-only grants.
MXC can deny names and objects that file grants do not cover. The default hint
mode prints a reminder but writes no files. For a transient, filtered record of
the denials from one command line, use `-shell-denials capture`; the files are
deleted after the report. A recorded denial is evidence of an access check, not
proof that it caused the command's exit code.
