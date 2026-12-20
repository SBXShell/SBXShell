<p align="center">
  <img src="assets/logo.png" alt="sbxshell — a shell prompt on the dial of a riveted safe door" width="128" height="128">
</p>

# sbxshell

**Windows file-system sandbox without using a VM** — a good tool for AI agents
and development environments.

`sbxshell` runs a Windows program (normally a shell) under a restricted copy of
your own token and confines its writes to the folders you name, with no
hypervisor, container, driver or elevation. You keep full read access to the
machine; anything that tries to write outside the granted folders gets
`Access is denied` — including into *other* sandboxed folders.

That describes the default backend. An optional `-mxc` backend delegates to
Microsoft Execution Containers' ProcessContainer instead; it is a separate
mechanism with its own grants and read allowlist, described below. An opt-in
`-exec :shell:` mode goes one step further: it runs a self-contained,
cmd-compatible command loop in MXC without using `cmd.exe` for parsing or
builtins.

```powershell
sbxshell -path "D:\work\scratch" -integrity low -label low -exec cmd.exe
```

## Why this shape

A VM or container gives you a separate machine or filesystem view, and you pay
for it in boot time, image size, RAM, and a second copy of the toolchain. Most
of the time the thing you actually need to constrain is narrower: *this process
must not write outside this folder.*

`sbxshell` enforces exactly that, using mechanisms Windows already ships:

- **No VM, no driver, and (on the default backend) no container.** Nothing to
  install, nothing to boot. The default sandbox is a process, created in
  milliseconds. The opt-in MXC backend uses a ProcessContainer instead.
- **No elevation and no admin rights.** The token is derived from your own, so
  an ordinary user can use it.
- **No CGo and one dependency** (`golang.org/x/sys/windows`); the binary is a
  single `.exe`.
- **Any program works.** `cmd.exe`, PowerShell, `node`, `msbuild`, a test
  runner — anything that is a process.
- **Read access is unmodified on the default backend.** Compilers and tools keep
  working: only writes are confined. The MXC backend adds a read allowlist
  (`-readpath`).
- **Per-run and per-folder.** Grant three folders for one command, and the next
  command gets a different set. Nothing is baked into an image.

### For AI agents

A coding agent needs to run commands, and you need those commands to stay inside
the project directory — not because the model is malicious, but because a
plausible-looking `rm -rf` or a misgenerated path should not reach the rest of
your disk. `sbxshell` gives an agent a workspace it can freely write to, and
turns every write outside it into an error the agent can see and correct:

```powershell
sbxshell -path "D:\repo\myproject" -path "$env:TEMP\agent-scratch" `
         -integrity low -label low -exec pwsh.exe -args "-NoLogo"
```

Two agents, or two tasks, get two granted folders with two different capability
identities, and neither can write to the other's.

### For development environments

Useful whenever you run something you do not fully trust with your disk: an
installer, a `postinstall` script, a downloaded build tool, a generated
makefile, a fuzzer. You do not have to prepare a container image or a VM; you
point it at a scratch folder and run it.

### For a restricted remote shell

Windows OpenSSH has no `ChrootDirectory`, and `ForceCommand` on its own only
picks which command runs — it confines nothing. Put `sbxshell` there and every
session gets a shell that can write in one folder and nowhere else, while
`ForceCommand` keeps ignoring whatever command the client asked for:

```text
Match User guest
    ForceCommand C:/ProgramData/sbxshell/sbxshell.exe -path D:/srv/guest -integrity low -label low -exec C:/Windows/System32/cmd.exe
```

Three things make it work in practice:

- **Win32-OpenSSH runs a force command through `cmd.exe /c`**, so keep the line
  free of spaces and inner quoting; a space-free install path is the easy way.
- **Label the folder once, as an administrator.** The account still needs write
  access of its own — pass 1 of the access check uses its normal rights — but
  *granting* the capability ACE and *writing* the label both need write-owner
  rights on the object. Provision it once and every later session finds it
  already labelled.
- **Give it a standard user account, not an administrator.** An SSH session is
  never elevated, but a standard account makes the account's own rights the
  outer bound, and the sandbox narrows them further to the granted folder.

Disconnecting kills the tree: the child lives in a
`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` job object, so no `^C` and no dropped
connection leaves a process behind.

It is not a chroot. Reads are not confined, so the account still reads whatever
its rights allow — what it cannot do is write outside that folder. And if the
same account also needs SFTP, give it a separate one: `ForceCommand` applies to
the whole session, subsystem requests included.

## How it works

This section describes the default ACL backend. The optional MXC backend does no
token, DACL or label work and is covered under "Optional MXC backend".

1. `OpenProcessToken` opens your process token, and `CreateRestrictedToken`
   derives a restricted copy of it (`DISABLE_MAX_PRIVILEGE` by default).
   Deriving from your own token is what lets an unelevated user call
   `CreateProcessAsUser` without `SeAssignPrimaryTokenPrivilege`.
2. If `-integrity` is `low` or `high`, `SetTokenInformation(TokenIntegrityLevel)`
   writes that level into the derived token. This decides **what the child
   process may write to** — and nothing else.
3. If `-label` is set, each `-path` target gets that integrity label, written
   with a no-write-up (`NW`) ACE. Directories get `(OI)(CI)` inheritance so
   files created later stay writable, and Windows applies the inheritable ACE
   and label to the children that already exist when the root is written. This
   decides **which objects are writable** — and nothing else.
4. With `-label low`, the token also becomes **write-restricted**
   (`WRITE_RESTRICTED`) and carries one **capability SID** per granted path as a
   *restricting* SID. Each granted path then gets three ACEs: an allow entry for
   its capability SID (write, append, delete, delete-child), a `DENY
   FILE_DELETE_CHILD` for `Everyone` on directories, and a non-inheritable
   `DENY DELETE` for the capability SID on the granted root so the child cannot
   delete its own grant.
5. Provisioning writes the granted root only. Windows performs the synchronous
   inheritance pass over the existing children; `sbxshell` does not walk them or
   stamp per-child copies. `-recursive` forces one root rewrite so Windows
   re-propagates inheritance (the repair path). Children whose own DACL blocks
   inheritance do not receive the grant — see "What this is not".
6. The child is created with `CreateProcessAsUser` through
   `exec.Cmd.SysProcAttr.Token`, is placed in a job object configured with
   `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, and inherits your console.
7. The root label and allow entry are read back and compared before the child
   starts; descendant propagation is Windows' job. If anything fails, the child
   is never launched.

Windows enforces the rest. The access check runs twice: once against your normal
groups, and — for write-class access only — once against the restricting SIDs.
Reads therefore behave exactly as they do for you, while a write needs an allow
entry that names one of the capability SIDs.

## Two independent knobs

`-integrity` is about the **process**; `-label` is about the **paths**. Neither
implies the other.

| `-integrity` | Child process | Effect |
| --- | --- | --- |
| `medium` (default) | your level, privileges stripped | No integrity change at all. |
| `low` | Low (`S-1-16-4096`) | The child can only write to Low (or lower) *objects*. |
| `high` | High (`S-1-16-12288`) | Normally fails for a normal user: raising a token needs `SeTcbPrivilege`. |

| `-label` | Paths | Effect |
| --- | --- | --- |
| `none` (default) | untouched | Nothing is relabeled, nothing is at risk. |
| `low` | Low (`S-1-16-4096`) | Low-integrity processes may write there, and the write allowlist is installed. |
| `medium` | Medium (`S-1-16-8192`) | Restores the normal label and removes the allowlist — this is the undo. |
| `high` | High (`S-1-16-12288`) | Needs `SeRelabelPrivilege`, so normally SYSTEM only. |

Confinement therefore takes **both**: a Low child (so it cannot write upward)
plus Low-labeled paths (so those are the only places it can write). The allowlist
adds the third layer the label alone cannot give: *sideways* confinement.

| Layer | Stops | Does not stop |
| --- | --- | --- |
| Low label on the paths | writing **up** to Medium/High objects | writing to any other Low object |
| Capability allowlist | writing to **any** path you did not grant, Low or not | a path you did grant |
| Restricted token | privileges the child would otherwise use | reads, network, registry |

## The write allowlist

A Low label alone confines writes *upward* only: every other Low object stays
writable, so two "isolated" sandboxes could write into each other. Each granted
path therefore gets a **capability SID**, and the child token carries it as a
restricting SID. The identity is derived from the canonical path, so every
spelling of a folder (`D:\A`, `d:\a\`, `\\?\D:\A`) lands on the same SID instead
of stacking a second allow entry.

| ACE | Scope | Purpose |
| --- | --- | --- |
| allow capability SID | `(OI)(CI)` | write/append/delete/delete-child, without `WRITE_DAC`/`WRITE_OWNER`, so the child cannot edit its way out |
| `DENY Everyone FILE_DELETE_CHILD` | `(CI)` | stops the child from unlinking files it may not write |
| `DENY <capability> DELETE` | root only | stops the child from deleting the folder that grants it |

So two sandboxes are genuinely separate: a Low child holding folder A's
capability SID cannot create, modify or delete anything in Low folder B, because
B's DACL never names A's SID and B denies `FILE_DELETE_CHILD` to `Everyone`.

Details — the SID cache and its fallback locations, the `-recursive` forced
re-propagation, and how to undo all of this (including `-restore <cache.json>`,
a bulk undo driven by a SID cache file) — are in **[USAGE.md](USAGE.md)**.

## Optional MXC backend

`-mxc` selects Microsoft Execution Containers' ProcessContainer instead of the
token/label/ACL backend. It is a boolean flag with no path argument; the config
file equivalent is `"mxc": true`, and `-mxc=false` overrides it. `-path` entries
become read-write grants and repeatable `-readpath` entries (or `read_paths` in
the config) are read-only grants. MXC adds its own baseline for Windows system
locations and its container profile.

MXC separates file-content grants from directory enumeration. `cmd.exe`'s
`dir` opens the volume root for volume metadata even for a relative listing, so
the request adds `processContainer.filesystem.enumeratePaths` for the volume
root of every grant. That enumeration-only grant exposes directory names
across those volumes, but file contents outside `-path`/`-readpath` remain
unreadable. The summary prints those roots on an `enumerate` line. A host that
cannot enforce `enumeratePaths` fails the host-support probe rather than
running a shell whose directory listings silently fail.

MXC mode creates **no restricted token, DACL, ACE, integrity label, sbxshell
private temp directory, SID cache or restore state**. The ACL-specific settings
are rejected instead of being silently ignored: a non-`none` label, a token
integrity other than `medium`, token restrictions, `-recursive`, `-sidcache`,
`-restore`, a disabled capability allowlist, a disabled job kill-on-exit, an
explicit temp directory or disabled temp, environment settings for
`LOCALAPPDATA`/`TEMP`/`TMP`, and console-inherit stdio (or `-stdio auto` when
sbxshell has a console). A normal MXC program does not attach to the host
console: use `-stdio pipe`, or `auto` when there is no console. The exception is
`-exec :shell:`, which runs a command loop over the pipes, creates a fresh
container for each command line, and relays the host's stdin to the running
line's children through a pipe. A child still sees a pipe, not a console;
console inheritance and the FFI PTY path are not part of this cut.

`mxc_ffi.dll` is loaded dynamically from beside `sbxshell.exe` first, then from
`%SystemRoot%\System32`; the search does not use `PATH`, the current directory
or a configured path. A file that exists beside sbxshell but cannot be loaded is
a hard failure and does not fall through to System32. The DLL must be exactly
version `1.3.0`, match sbxshell's architecture, advertise the `processcontainer`
backend and export the required functions. A missing or wrong DLL, missing
export, unsupported host, or any MXC failure is fatal; sbxshell never falls back
to the ACL backend. The first cut uses no CGo, no static MXC link, no
`wxc-exec.exe`, no policy file and no base64 request. The user supplies the DLL
under its own license, and sbxshell does not bundle it.

The child's `%TEMP%`, `%TMP%` and `%LOCALAPPDATA%` point at the implicit MXC
container profile, not at the host values. That profile is writable without an
explicit grant and is owned by MXC; sbxshell does not create, label or clean it.
The user's original temp or local-app-data directories are not available unless
they are named as grants. The request keeps the same network and UI posture as
the default backend: egress, ingress and host loopback are allowed, UI
restrictions are off, clipboard is `all`, injection is enabled, and the process
container requests `internetClient` and `privateNetworkClientServer`. There are
no MXC-specific knobs for those values in this cut.

`-dry-run` performs local validation, loads and checks the DLL, and runs the MXC
host-support probe, but never spawns a child. It prints the resolved DLL path and
version and says explicitly that this is preflight plus host support, not a
guarantee that MXC will accept every policy detail at spawn time. A normal run
propagates the child's exit code exactly; explicit cancellation returns `130`,
and an MXC load, probe, spawn, relay or cleanup failure returns nonzero.

## Self-contained shell

`-exec :shell:` starts a command loop implemented by `sbxshell` itself. It is
MXC-only, rejects `-args` and `-stdio inherit`, and uses pipes. The host never
parses or executes a user command line: for each line it starts the same
executable with a hidden worker flag in a fresh MXC container and passes the raw
line plus the session cwd, environment and errorlevel. The worker parses and
runs the line; stdout passes through raw, while the worker's stderr carries user
stderr plus framed state. The host applies the returned cwd, environment and
errorlevel only after the worker exits and both streams drain. A crash, missing
frame or invalid frame leaves the previous state untouched, and child stderr
cannot forge state.

The parser supports a cmd-like subset: `%VAR%` expansion (with dynamic `%CD%`,
`%ERRORLEVEL%`, `%DATE%`, `%TIME%`, `%RANDOM%`), quotes and `^`, `&`, `&&`, `||`,
pipes, redirection (`<`, `>`, `>>`, `2>`, `2>>`, `2>&1`, `1>&2`), single-line
groups, and the builtins `cd`/`chdir`, `dir`, `type`, `copy`, `move`,
`del`/`erase`, `mkdir`/`md`, `rmdir`/`rd`, `echo`, `set`, `path`, `ver`, `exit`,
`help` and `rem`. External `.exe`/`.com` images are launched with
`CreateProcessW` from the resolved image and the command line as typed.
`.bat`/`.cmd` files and bare batch shims are rejected with guidance to use
`cmd /c`; an explicit `cmd` or `cmd.exe` is allowed. A child's stdin is the
shell's stdin relayed through the worker's pipe: a child that reads stdin,
including a bare `cmd.exe`, receives the host input, and bytes it does not
consume are returned to the shell after it exits. The child sees a pipe, not a
console. Pipelines connect their stages with pipes.

The startup help block is on by default and can be disabled with
`-shell-banner=false`. Denial diagnostics default to `hints`, which keeps a
bounded 64 KiB in-memory stderr tail and writes no file. `-shell-denials capture`
asks MXC to record denials for one command line, reports a filtered summary, and
deletes the capture files before the next prompt. Recorded denials are evidence
of access checks, not proof that they caused a later exit code. There is no
delayed expansion, `if`, `for`, `call`, labels, batch parameters or multi-line
syntax; exact cmd or batch behavior needs `cmd /c`. See
**[USAGE.md](USAGE.md#the-self-contained-shell)** for the full syntax, limits,
exit conventions and diagnostics details.

## What this is not

- **Not a security boundary against hostile code.** On the default ACL backend
  the child runs with your identity and reads everything you can read. The label
  and the allowlist stop accidental and naive writes, not a determined attacker:
  kernel or broker-service bugs are out of scope, and code that can convince
  *you* to run something else is not addressed at all. Treat it as a guardrail,
  not a jail. The MXC backend adds a read allowlist and container isolation, but
  MXC is a separate runtime outside sbxshell's control.
- **Not read-confidential on the default backend.** Only writes take the
  restricting-SID pass, so a sandboxed child can still read another sandbox's
  files. It cannot modify them. The MXC backend's read allowlist is separate.
- **Not a promise about protected children.** Granting a directory relies on
  Windows inheritance. A child with a protected DACL or inheritance disabled
  keeps its descriptor and does not receive the capability ACE or Low label;
  a normal grant does not walk descendants to detect that case.
- **Not an elevation helper.** `-exec` runs as you; there is no "run as
  administrator" path, and `high` is only for the SYSTEM case.
- **Not a network or registry sandbox on the default backend.** Integrity labels
  apply to securable objects; a Low process is not stopped from using the
  network, and registry keys are usually unlabeled, so they are not a barrier
  either. The MXC backend's network posture is described above.

## Requirements and build

Windows 10/11 (x64 or ARM64). Go 1.26 is needed only to build, and the only
dependency is `golang.org/x/sys/windows`.

```powershell
git clone https://github.com/SBXShell/SBXShell.git
cd SBXShell
go build -o "$env:LOCALAPPDATA\Programs\sbxshell.exe" .
```

Prebuilt binaries for **windows/amd64** and **windows/arm64** are attached to
every GitHub release, together with a `SHA256SUMS.txt`. Running `-mxc`
additionally needs a matching user-supplied `mxc_ffi.dll` version `1.3.0`; the
DLL is not built or bundled by sbxshell. The version is never edited by hand:
the git tag is the version. Since Go 1.24 the go command derives
the main module's version from the tag and commit by itself, so a plain build on
a clean, tagged commit reports `0.1.0`, uncommitted changes report
`0.1.0+dirty`, and a commit past the tag reports a Go pseudo-version such as
`0.1.1-0.20261213205228-50fc2120c5d5`. A release build pins the tag explicitly
with `-ldflags -X main.version`. See **[VERSIONING.md](VERSIONING.md)** for the
full resolution order and the release checklist.

`sbxshell -help` prints the usage, `sbxshell -version` prints the version, and
both print the version on their first line — `sbxshell -license` does the same
above the terms. All three print and exit `0` without touching the sandbox.

Put the binary in a folder that is **not low-labeled**. An ordinary developer
folder under your profile qualifies; a folder that some other sandbox has
already relabeled Low does not, because Windows makes the process inherit the
image's label. `sbxshell` detects that case and warns — see
[USAGE.md](USAGE.md#the-executables-own-label).

## Testing

```powershell
go test ./...          # unit tests, no special privileges needed
Push-Location shell
go test ./...
Pop-Location
```

The end-to-end checks create scratch folders, label them, and run `cmd.exe`
inside to prove that a write inside succeeds, a write outside is denied, a read
still works, two sandboxes cannot write each other, and that `-integrity` alone
really does not touch the filesystem. They need a normal (medium-integrity)
token, because a sandboxed process cannot write labels:

```powershell
$env:SBXSHELL_E2E = "1"
go test -run TestE2E -v .
```

The optional MXC checks need a directory containing the 1.3.0 `mxc_ffi.dll`;
they copy that DLL beside a freshly built binary and drive the real backend,
including the `:shell:` state, pipeline, batch, diagnostic and cancellation
cases:

```powershell
$env:SBXSHELL_MXC_DIR = "C:\path\to\mxc-1.3.0\x64"
go test -run 'TestMXCE2E|TestShellMXCE2E' -v .
```

They are skipped when `SBXSHELL_MXC_DIR` is unset, and with `-short`. No MXC
binary is stored in the repository.

## License

`sbxshell` is **dual-licensed** — free under MIT for learners, non-profits and
small operations, a paid commercial license for larger users:

| You are | License |
| --- | --- |
| An individual using it **only to learn** — study, coursework, experimentation | MIT |
| A **non-profit public organisation recognised by the government or by law** — registered charity, university, public research institute | MIT |
| Any individual, business or organisation whose total annual revenue — **together with all affiliated companies** — is **US$1,000,000 or less** | MIT |
| Anything larger, plus commercial arms of non-profits | Commercial license — request it before use |

Two exemptions, then one test. Both exemptions are use-specific: they do not
spread to a for-profit arm, and affiliated companies are assessed as **one group**
for the revenue test, so a small subsidiary of a large group is not covered.
Handing a copy to someone else does not upgrade them either — a recipient is
bound by the same rules ([LICENSE.md](LICENSE.md) §2, §3).

The full terms, the exact definitions (learning-only use, recognised non-profits,
revenue aggregation, affiliates, downstream recipients, change of control), and
how to request a commercial license are in **[LICENSE.md](LICENSE.md)** — the
request goes through
[the Commercial licensing issue template](https://github.com/SBXShell/SBXShell/issues/new?template=commercial-licensing.yml).
The terms are also compiled into the binary: `sbxshell -license` prints them in
full, which is how the notice requirement is satisfied when only the `.exe` is
distributed. In short: the source is available for everyone to read, audit and
learn from, but commercial use is granted by revenue rather than to the world.

## See also

- **[USAGE.md](USAGE.md)** — every flag, the config file, examples, the SID
  cache, undo, and troubleshooting.
- **[VERSIONING.md](VERSIONING.md)** — how the git tag becomes the version, and
  how to cut a release.
- **`AGENTS.md`** — the invariants and API notes this code follows.

## Layout

| File | Responsibility |
| --- | --- |
| `main.go` | CLI parsing, orchestration, exit codes, summary output. |
| `version.go` | Resolves the version: git tag override, module version, `dev+<commit>`. |
| `license_text.go` | Embeds `LICENSE.md` into the binary for `-license`. |
| `config.go` | Schema, defaults, CLI merge, validation, target safety guards. |
| `cmdline.go` | Command-line tokenizer for `-args`. |
| `token.go` | Restricted token from the current process, allowlist SIDs, integrity level. |
| `capability.go` | Capability SID derivation and path canonicalization. |
| `acl.go` | DACL editing: the grant ACEs, verification, byte-precise revoke. |
| `sidcache.go` | Path → SID map, fallback locations, atomic write. |
| `restore.go` | The `-restore` subaction: revoke every grant in a SID cache and drop the cleaned entries. |
| `integrity.go` | Targets, labels, the provisioner, private temp dir. |
| `env.go` | Child environment block. |
| `launch.go` | `CreateProcessAsUser` via `SysProcAttr.Token`, stdio modes. |
| `job.go` | Kill-on-close job object for the child tree. |
| `mxc_windows.go` | MXC request builder, summary, pipe relays, cancellation and cleanup. |
| `mxc_ffi_windows.go` | No-CGo `mxc_ffi.dll` loader and 1.3.0 FFI bindings. |
| `shell_runner_windows.go` | Host side of `-exec :shell:`: per-line worker containers, framed state, hints and capture reports. |
| `shell_capture_windows.go` | Transient MXC capture parsing, filtering, caps and cleanup. |
| `shell/` | Nested `sbxshell/shell` module: parser, builtins, external launch, worker state and REPL. |
