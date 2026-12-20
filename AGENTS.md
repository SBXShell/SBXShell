# AGENTS.md — sbxshell

`sbxshell` is a Windows-only Go CLI that runs a child process (normally an
interactive shell) under a **restricted copy of the caller's own token**,
optionally behind a **mandatory integrity label** plus a **per-path capability
write allowlist**. An opt-in MXC-only `-exec :shell:` mode instead runs a
self-contained, cmd-compatible command loop with no dependency on `cmd.exe` for
parsing or builtins. No CGo, no elevation, no driver, no `LogonUser`.

```
sbxshell -config config.json -exec cmd.exe
sbxshell -path "D:\some path with space\123" -path "D:\some\file.txt" -integrity low -label low -exec cmd.exe
```

An opt-in `-mxc` backend uses Microsoft Execution Containers' ProcessContainer
instead; it does not derive a restricted token or write ACLs/labels. The
invariants below describe the default ACL backend unless a section says
otherwise. MXC mode still stays no-CGo and does not shell out; it loads the
user-supplied DLL in-process. Never bundle MXC or copy its DLL into the
repository. ProcessContainer separates file-content access from directory
enumeration: sbxshell requests `processContainer.filesystem.enumeratePaths`
for the volume roots of its grants so `cmd.exe`'s `dir` works. That exposes
directory names on those volumes, not file contents; do not replace it with
read grants or drop it without accepting that shell listings fail.

`README.md` is the positioning and architecture overview, `USAGE.md` is the
user-facing reference (flags, config schema, SID cache, undo, troubleshooting),
`VERSIONING.md` explains how the git tag becomes the version, and `LICENSE.md`
holds the dual license. Keep them accurate when behavior changes.

## Environment (read this first)

- Go: `D:\Programs\go\bin\go.exe` (1.26.x). It is **not** on `PATH`.
- **Never edit `E:\msys64\gccenv.bat`** — machine-wide, read-only, shared.
- Dependency is `golang.org/x/sys@v0.46.0`, already in the module cache. The
  machine may be offline, so builds run with `GOPROXY=off`.
- `GOCACHE` lives inside the repo (`.gocache/`, gitignored) so builds never
  depend on writable state elsewhere.

```powershell
$env:GOCACHE = "D:\Develop\golang\sandboxed-shell\.gocache"
$env:GOPROXY  = "off"
$env:GOSUMDB  = "off"
$env:GOFLAGS  = "-mod=mod"
& D:\Programs\go\bin\go.exe build -o sbxshell.exe .
& D:\Programs\go\bin\go.exe vet ./...
& D:\Programs\go\bin\go.exe test ./...
Push-Location shell
& D:\Programs\go\bin\go.exe vet ./...
& D:\Programs\go\bin\go.exe test ./...
Pop-Location
```

### Machine quirks that have already cost time

1. **An executable's integrity label becomes the process's label.** This
   workspace is Low-labeled by the desktop sandbox, so `sbxshell.exe` built here
   inherits a Low label and *runs* at Low integrity. It then cannot relabel
   medium folders and cannot even create a directory in `%TEMP%`
   (`Access is denied`). Symptom: `process IL : S-1-16-4096` for a binary in the
   repo versus `S-1-16-8192` for the same bytes copied to `%TEMP%`. Building the
   binary elsewhere is the fix — relabeling it in place also fails with access
   denied, because a foreign sandbox withholds write-owner rights on the file.
   `processRunsBelowMedium()` detects the situation and warns.
2. **Sandbox escalation can be one-shot per command.** When running under a
   restricted harness, only the first exec may get full access; later execs in
   the same command fall back to the confined mode. That makes a `go test`
   followed by `sbxshell.exe` in one command look like a tool failure. Put the
   privileged work first, or drive everything from one process (`go test`).
3. **`ERROR_ACCESS_DENIED` from `SetNamedSecurityInfo`** on a given path means
   the caller lacks write-owner rights there; changing a label or a DACL needs
   full control. Expected for folders provisioned by the desktop sandbox —
   report it, do not try to take ownership.
4. **A path that already has the wanted label is skipped**, so `sbxshell` still
   works on a workspace whose ACL it cannot modify. Verification still runs.

## Layout

| File | Responsibility |
| --- | --- |
| `main.go` | CLI parse, orchestration, summary output, exit codes. Thin. |
| `version.go` | Version resolution: `-X` tag → VCS-derived module version (`0.1.0`, `+dirty`, pseudo-version) → `dev+<commit>` → `dev`. |
| `license_text.go` | `//go:embed LICENSE.md` — the terms travel inside the binary (`-license`). |
| `config.go` | Schema, defaults, CLI merge, validation, target safety guards. Pure Go. |
| `cmdline.go` | `-args` tokenizer (CRT / `CommandLineToArgvW` quoting rules). |
| `token.go` | Restricted token derived from the current process, integrity level. |
| `integrity.go` | Targets, label read/write and verification, the provisioner (root-only label + allowlist; legacy undo sweep for `-label medium`), the private temp dir. |
| `capability.go` | Capability SID derivation, path canonicalization, temp identity. |
| `acl.go` | DACL editing: the three grant ACEs, byte-precise revoke, ACE inspection, forced root rewrite for `-recursive`. |
| `sidcache.go` | Path → SID map, candidate locations, atomic write, Medium protection. |
| `restore.go` | `-restore` subaction: revoke every grant in a SID cache (walking descendants for both legacy explicit and current inherited state) and drop the cleaned entries. |
| `env.go` | Child environment block. |
| `launch.go` | `CreateProcessAsUser` via `SysProcAttr.Token`, stdio modes, Ctrl+C. |
| `job.go` | Kill-on-close job object so no sandboxed process outlives `sbxshell`. |
| `mxc_windows.go` | MXC ProcessContainer request, summary, pipe relays, cancellation and cleanup. |
| `mxc_ffi_windows.go` | No-CGo `mxc_ffi.dll` loader and 1.3.0 FFI bindings. |
| `mxc_inherit_windows.go` | Hidden helper that launches one MXC shell worker with inherited stdio, so the host can own both ends of the worker's stdin pipe. |
| `shell_runner_windows.go` | Host side of `-exec :shell:`: one worker container per line, state validation, hint diagnostics and capture reporting. |
| `shell_input_windows.go` | Host stdin pump and per-command forwarder; recovers unread worker-pipe bytes after each command. |
| `shell_worker_exec_windows.go` | Host-side per-line helper launch, pipe ownership, output relays, cancellation and helper-result handling. |
| `shell_capture_windows.go` | Transient MXC capture-denial report parser, filtering, caps and cleanup. No capture file survives a command line. |
| `shell/` | Nested `sbxshell/shell` module: cmd-compatible parser, builtins, external process launch, framed worker state and REPL. It has no MXC import. |
| `assets/logo.svg` | The logo: a shell prompt on the dial of a riveted safe door. Hand-written vector, no text, no external refs. |
| `assets/logo.png` | 512×512 raster of the same mark, transparent outside the tile. `README.md` shows this file. |
| `main_test.go` | Unit tests: tokenizer, config merge/defaults/validation, guards, env, SDDL. |
| `e2e_windows_test.go` | Real runs of a freshly built binary (needs `SBXSHELL_E2E=1`). |
| `mxc_windows_test.go` | Unit tests for MXC config, request, loader, ABI and dry-run. |
| `mxc_e2e_windows_test.go` | Real MXC runs (needs `SBXSHELL_MXC_DIR` with `mxc_ffi.dll` 1.3.0). |
| `shell_capture_windows_test.go` | Unit tests for capture metadata parsing, filtering, caps and cleanup. |
| `shell_mxc_e2e_windows_test.go` | Real MXC `:shell:` runs: state, banner, args, pipelines, interactive stdin (including a bare `cmd.exe`), batch rejection, hint/capture diagnostics and signal cancellation. |
| `shell/*_test.go` | Unit tests for the shell module's parser, state frames, builtins, help and REPL. |

### Logo

`assets/logo.png` is **generated from `assets/logo.svg`, never edited**. The
machine has no ImageMagick, no `rsvg-convert` and no Inkscape, so the raster
comes out of headless Edge:

1. inline the SVG in an HTML page (`html,body{margin:0;background:transparent}`,
   `svg{display:block;width:512px;height:512px}`);
2. screenshot it with `--headless=new --hide-scrollbars
   --force-device-scale-factor=2 --window-size=512,512
   --default-background-color=00000000` — 1024×1024 with alpha preserved;
3. downscale to 512×512 with LANCZOS and `optimize=True` (`PIL` is available
   through `E:\Programs\Miniconda3\python.exe`).

Keep the SVG self-contained: no external fonts, images or CSS, or the render
stops matching the file. The mark is text-free on purpose — a terminal prompt
sitting on the dial of a riveted safe door — so it renders identically
everywhere. `README.md` links `assets/logo.png` by relative path, so the logo
shows up in a clone and on GitHub without any CDN.

## Invariants — do not break these

1. **The token is always derived from the caller's own token** with
   `CreateRestrictedToken`. That is what lets an unelevated user call
   `CreateProcessAsUser` without `SeAssignPrimaryTokenPrivilege`. Never
   `LogonUser`, never request elevation, never `CreateProcessWithTokenW`.
2. **`integrity` is the process, `label` is the objects — never couple them.**
   `-integrity` writes only the child token's level; `-label` writes only the
   targets' labels. Do not "helpfully" relabel paths because the process level
   is low: relabeling is a persistent security downgrade of the user's files and
   stays opt-in. `medium` process = no token change, `none` label = no
   relabeling, and the summary must say which of the two actually happened, so
   nobody mistakes a restricted token for a write barrier.
3. **Never label a filesystem root, and never demote a path that contains a
   protected root** (`%SystemRoot%`, `%ProgramFiles%`, `%ProgramData%`,
   `C:\Users`, …). Relabeling is a security downgrade of the object; a guard in
   `config.go` refuses obviously dangerous targets and warns about the merely
   risky ones.
4. **Fail closed.** If token creation, labeling, or the label readback fails, do
   not launch the child. Order matters: build the token first, so a bad token
   never leaves half-relabeled paths behind.
5. **Reuse instead of re-labeling.** If an object already carries the expected
   label (plus `OI|CI` when it is a directory), skip the write but still verify
   it. This keeps reruns idempotent and works on workspaces whose DACL the
   caller cannot change.
6. **Open the source token with `TOKEN_ALL_ACCESS`** (falling back to
   `DUPLICATE|ASSIGN_PRIMARY|QUERY|ADJUST_DEFAULT`). The handle returned by
   `CreateRestrictedToken` mirrors the source handle's access, and
   `SetTokenInformation(TokenIntegrityLevel)` needs `TOKEN_ADJUST_DEFAULT`.
7. **Never log or persist token handles, restricted SIDs, or secrets.** Labels
   and well-known integrity SIDs are fine.
8. **No elevation path.** `-exec` runs as the caller; there is no "run as
   administrator" mode, and `high` exists only for the SYSTEM case.
9. **The private temp directory follows the child's level, never the label
   level.** The child has to be able to write there, so when the process level
   is the one that changes, the temp dir is labeled to match it. Never label it
   with the `-label` value: with `-integrity medium -label low` that would hand
   a Medium child a Low temp dir and break every Windows tool. Creation tries
   `%TEMP%`, then `%LOCALAPPDATA%\Temp`, then — only when this process runs
   below Medium — the executable's own folder, because that is the Low place the
   image's label came from. An explicit `-temp` is used as given and never
   swapped for a candidate.
10. **The allowlist identity comes from the canonical path, once.** Derive it
    from `GetFinalPathNameByHandle` output folded to lower case, remember it in
    the SID cache, and never key on the spelling the user typed (`D:\A`,
    `d:\a\`, `D:\A\\`, `\\?\D:\A` must all be one SID and one ACE set).
11. **The grant is exactly three ACEs, and never more access than it needs.**
    Allow the capability SID with `writeGrantMask` (writes, append, delete,
    delete-child — **no** `WRITE_DAC`/`WRITE_OWNER`/`READ_CONTROL`), deny
    `Everyone` `FILE_DELETE_CHILD` on directories, and deny the capability SID
    `DELETE|FILE_DELETE_CHILD` on the granted root itself, non-inheritable. The
    last one is what stops the child deleting its own grant.
12. **Use Windows inheritance, and do not stamp children in a normal grant.**
    `SetNamedSecurityInfo` runs Windows' inheritance propagation synchronously,
    so the inheritable `(OI)(CI)` allow ACE, the `Everyone` deny and the label
    written at a granted root reach the children that already exist. A grant
    writes the root only; children inherit and take the *root's* SID, not one of
    their own. `-recursive` forces one root rewrite so Windows re-imposes
    inheritance; it does not walk. A walk remains mandatory only for undo:
    `-label medium` and `-restore` walk existing children to remove the explicit
    non-inherited ACEs and labels left by older sbxshell versions (and to repair
    a stale or partly restored tree), reusing the root's SID. Descendant
    propagation is Windows' best effort: a child with a protected DACL or
    inheritance disabled will not receive the grant, and sbxshell does not walk
    to discover it. Do not reintroduce per-child provisioning on the grant path
    "just in case" — it triggers a fresh subtree propagation and readback at
    every node, which is the cost this design removes.
13. **Cache policy.** An explicit `-sidcache` never falls back — a write failure
    is an error. The default location falls back from
    `%ProgramData%\sbxshell\SIDCache.json` to `.sbxshell-SIDCache.json` in the
    working directory; if both fail, exit before launching. Never relocate
    silently, never leave a malformed cache in place (it is fatal: rewriting
    would orphan the ACEs on disk), and keep the file Medium so a Low child
    cannot rewrite its own allowlist. The working-directory fallback labels the
    file only — never the user's directory.
14. **Capability SIDs use `S-1-4-<a>-<b>`.** `CreateRestrictedToken` rejects an
    `S-1-15-3-1024-*` capability SID with `ERROR_INVALID_PARAMETER`; do not
    "restore" the AppContainer form from the design document.
15. **No shelling out, ever.** Every DACL, ACE and label read/write goes through
    the Win32 API (`SetNamedSecurityInfo`, `SetEntriesInAcl`,
    `SetTokenInformation`). `icacls` is not a fallback, not a verification step
    and not a repair path.
16. **The license is dual and stays dual.** `LICENSE.md` grants MIT in three
    cases: (a) **learning-only use by an individual**, whatever their revenue;
    (b) a **recognised non-profit public organisation** — charity, university,
    public research institute, public body — recognised by a government or under
    the law, whatever its revenue; (c) anyone whose group revenue is at or below
    US$1,000,000. Everyone else needs an explicit written grant. **Both
    exemptions are use-specific and do not travel**: they never extend to a
    for-profit arm, a commercial spin-out, or Affiliates — see `LICENSE.md` §5
    "Exemptions are use-specific and do not travel". **Affiliates are aggregated**
    for the revenue test, so a small subsidiary of a large group is not covered,
    restructuring does not reset eligibility, and a change of control makes the
    acquired company an Excluded Entity. **Downstream recipients are bound by the
    same rules** — the MIT text permits sublicensing, so §3's "no new license
    class" paragraph and the §5 sublicensing paragraph are what stop a licensee
    from laundering a grant to an Excluded Entity; never delete or soften them.
    Do not relicense, do not weaken the eligibility definitions, do not paste in
    code under an incompatible license (that would make the dual grant
    impossible), and keep the copyright/notice text intact in every copy —
    including forks. New dependencies must be permissively licensed
    (MIT/BSD/Apache-2.0 style) or the header/License section must say so.
17. **The trusted parent must never parse or execute a `:shell:` user line.**
    The host sends the raw line to a hidden worker inside a fresh MXC container;
    the worker owns parsing, builtins and external launch. The worker returns cwd,
    environment and errorlevel only through the framed control stream, and the
    parent applies that state only after the worker exits and stdout/stderr are
    drained. A missing, invalid or truncated state frame leaves the session state
    unchanged. Children may not forge state: their stderr is `DATA`, never
    `STATE`.
18. **The `:shell:` state delta is limited to what MXC did not own.** Send only
    non-MXC environment changes back to the parent, reject attempts to change
    `TEMP`, `TMP` or `LOCALAPPDATA`, and preserve those names from the base
    environment. The worker's cwd must remain inside a grant.
19. **Do not persist denial diagnostics.** Hint mode keeps only a bounded
    in-memory stderr tail and writes no file. Capture mode keeps MXC's capture
    files only for the life of one command line, reports after the worker exits,
    and removes the actionable file, verbose sibling and ETL before the next
    prompt. A failed cleanup is reported, not hidden. Recorded denials are
    evidence of access checks, not proof that they caused a later exit code.
20. **In `:shell:`, a child's stdin is the shell's stdin, not EOF.** MXC's pipe
    spawn gives the host only the write end of the worker's stdin pipe, so the
    worker is launched through the hidden helper with inherited stdio and the
    host keeps a copy of the read end. The host REPL must read command lines
    without read-ahead, and after each worker exits the host must stop the
    forwarder, drain the read end, and restore unread bytes before future
    command lines. A child that does not read stdin must not consume later
    commands. The child sees a pipe, not a console: MXC container processes are
    not attached to the host console, so console inheritance and console-only
    programs remain unsupported.

## Windows API notes (hard-won, keep them)

- `golang.org/x/sys/windows` exports **neither** `CreateRestrictedToken` nor
  `TOKEN_MANDATORY_LABEL`. `token.go` calls the former through `LazyProc` and
  declares the latter locally. The SID must be copied into the *same*
  allocation as the struct; a separate `SID` pointer does not work.
- `CreateRestrictedToken` with only `DUPLICATE|ASSIGN_PRIMARY|QUERY` on the
  source handle yields a token whose integrity level can never be set:
  `SetTokenInformation` fails with `ERROR_ACCESS_DENIED` (not
  `ERROR_PRIVILEGE_NOT_HELD`). This was the first real bug in this project.
- **Lowering** a token's integrity level needs no special privilege;
  **raising** it needs `SeTcbPrivilege`, hence `high` fails for normal users
  with `ERROR_PRIVILEGE_NOT_HELD`.
- Changing an *object's* label needs write-owner/full control of that object.
- The label lives in the SACL as ACE type `0x11`
  (`SYSTEM_MANDATORY_LABEL_ACE_TYPE`); `LABEL_SECURITY_INFORMATION` is the write
  mask. `securityDescriptor.SACL()` **errors** when the descriptor has no SACL —
  treat that as "no label", not as a failure.
- Directory label SDDL: `S:(ML;OICI;NW;;;S-1-16-4096)`; file:
  `S:(ML;;NW;;;S-1-16-4096)`.
- **`WRITE_RESTRICTED` (`0x8`) is what confines writes without touching reads.**
  With it, the kernel runs the access check twice: pass 1 with the token's
  normal SIDs, pass 2 with the restricting SIDs — and pass 2 only for
  write-class access. A read therefore never consults the allowlist. Do not try
  to confine reads this way; it breaks every shell.
- The restricting list must contain the caller's **logon SID** and
  **`Everyone`** in addition to the capability SIDs. Without the logon SID, DLL
  initialization and CNG fail; without `Everyone`, several per-logon objects
  cannot be opened.
- After `CreateRestrictedToken`, merge `FILE_ALL_ACCESS` for each capability SID
  into the token's **default DACL** (`TokenDefaultDacl`). Otherwise objects the
  child creates itself get a default DACL with no restricting SID and the child
  cannot write to what it just created.
- `CreateRestrictedToken` **rejects `S-1-15-3-1024-*`** as a restricting SID
  (`ERROR_INVALID_PARAMETER`, measured with a probe). `S-1-4-<a>-<b>` is
  accepted; the temp variant adds a `-1` third sub-authority to separate it.
- The capability SID is not a secret. Its power is entirely in the ACEs that
  name it and in tokens that carry it; a Low process cannot forge a token that
  passes pass 1, so a leaked SID is not an escalation on its own.
- `x/sys` exports `ACLFromEntries` (a `SetEntriesInAcl` wrapper),
  `GetNamedSecurityInfo`, `SetNamedSecurityInfo`, `GetAce`, `GetLengthSid`,
  `EqualSid`, `LocalFree`, `SetTokenInformation`, `GetTokenInformation`, and
  `TokenDefaultDacl`/`TokenGroups`/`TokenIntegrityLevel`. It does **not** export
  `CreateRestrictedToken`, `WRITE_RESTRICTED`, `TOKEN_MANDATORY_LABEL`,
  `InitializeAcl`/`AddAce`/`AddMandatoryAce`.
- `Token.GetTokenGroups()` returns a buffer that `x/sys` keeps alive; copy any
  SID out of it with `StringToSid(sid.String())` before storing it.
- ACE flags: `objectInheritAce = 0x01`, `containerInheritAce = 0x02`,
  `inheritedAce = 0x10`. A directory grant is `OI|CI`; the `Everyone` deny is
  `CI`-only, because `FILE_DELETE_CHILD` on a file means nothing. Inherited ACEs
  must be ignored when checking whether an object is already provisioned,
  otherwise the check can never converge.

## Testing

- `go test ./...` in the root runs the unit tests; no special privileges
  required. Run `go test ./...` in `shell` as well: it is a real nested module,
  and its parser, builtins, worker frames and REPL are tested there.
- The end-to-end tests build a fresh `sbxshell.exe` into `t.TempDir()` (quirk 1)
  and require `SBXSHELL_E2E=1` plus a medium-integrity token, because a
  sandboxed process cannot write labels:

```powershell
$env:SBXSHELL_E2E = "1"
& D:\Programs\go\bin\go.exe test -run TestE2E -v .
```

- The optional MXC end-to-end tests need a real `mxc_ffi.dll` 1.3.0 in a
  directory named by `SBXSHELL_MXC_DIR`. They build `sbxshell.exe` into
  `t.TempDir()`, copy the DLL beside it, and drive containment, read-only
  grants, directory listing, stdin/stdout/stderr streaming, container temp,
  kill/free, external termination, signal cancellation, open-stdin exit,
  loopback posture and no-ACL-fallback cases. The `TestShellMXCE2E` cases add
  `:shell:` state and banner checks, external argument fidelity, pipelines,
  interactive child stdin (a child reading the shell's stdin, a bare `cmd.exe`,
  and recovery when a child does not read), batch rejection, hint/capture
  diagnostics, unsupported-object reporting and Ctrl+Break cancellation:

```powershell
$env:SBXSHELL_MXC_DIR = "C:\path\to\mxc-1.3.0\x64"
& D:\Programs\go\bin\go.exe test -run 'TestMXCE2E|TestShellMXCE2E' -v .
```

- MXC tests are skipped without `SBXSHELL_MXC_DIR` and with `-short`, and are
  not part of the CI e2e job. Never add MXC binaries to the repository; the test
  copies the user-supplied DLL only into its throwaway directory.
- Assertions stay **behavioural**: a write inside a sandboxed path succeeds, a
  write outside is denied, a read outside works, the exit code propagates, and
  the label read back is the expected SID. `-integrity` alone must leave the
  paths untouched (there is a test for exactly that), and `-label medium` must
  be able to restore an object to Medium.
- The allowlist needs its own assertions, because it is the part that is not
  obvious: **two sandboxes cannot write each other**, a sandbox cannot delete
  its own root, the ACE set does not grow across reruns, different spellings of
  one path share one cache entry, and `-label medium` removes the capability
  ACEs rather than only relabeling.
- The cache policy is tested by pointing `ProgramData` at a path that cannot be
  created (a file): the default location must fall back to the working
  directory, an explicit `-sidcache` must fail instead.
- **Assert on the child's last output line, not `strings.Contains`.** The
  summary echoes the command line, so a marker word like `WRITTEN` or `GONE`
  also appears in the echoed `-args`. `lastNonEmptyLine` exists for this.
- **Never pre-label a test path by hand.** `sbxshell` must do the labeling, or
  the test proves nothing.
- **`-help`, `-license` and `-version` must short-circuit before everything
  else.** They are handled immediately after `fs.Parse`, before the config is
  even looked at, so `sbxshell -license -exec nope.exe` still prints the license
  and exits `0`. There are tests for exactly that (`TestRealMainInfoFlagsShortCircuit`,
  and `TestE2EInfoFlagsLeaveNoTrace`, which also asserts the run created no file
  in the working directory). Keep `-license`'s text coming from `//go:embed
  LICENSE.md`, never from a hand-copied string that can drift from the real terms.
- **All three information flags print the version on their first line.** `-help`
  and `-license` are what people type when asking "which build is this?", so the
  version cannot be reachable only through `-version`. `TestInfoFlagsPrintVersion`
  pins the first line of `-version`, `-help`, `-h` and `-license` to
  `sbxshell <version>`.
- Manual scratch trees go under `.\.sbxtest\` (gitignored).

### Test scopes — how and where tests touch the disk

Nothing in the test suite depends on machine state, and nothing outside a
throwaway directory is modified on purpose, except the temporary MXC container
profile that the MXC runtime creates under the real `%LOCALAPPDATA%` and removes
itself.

| Scope | Location | Created by | Removed by |
| --- | --- | --- | --- |
| unit tests | `t.TempDir()` per test | `testing` | automatically |
| e2e binary | `<t.TempDir()>\sbxshell.exe` | `buildSbxshell` | automatically |
| e2e workspaces | `<t.TempDir()>\box`, `\a`, `\b`, `\file.txt`, `\outside` | the test | automatically |
| e2e allowlist cache | `<t.TempDir()>\SIDCache.json`, passed as `-sidcache` | `sbxshell` | automatically |
| child temp dir | `%TEMP%\sbxshell-<random>` | `sbxshell` at launch | `sbxshell` on exit |
| shell helper request | `%TEMP%\sbxshell-mxc-request-<random>.json` | `sbxshell`, one per `:shell:` command line | `sbxshell` after the helper exits |
| MXC container profile | `%LOCALAPPDATA%\Packages\sandbox.<guid>\AC` and its `Temp` | MXC | MXC when the container exits |
| default allowlist cache | `%ProgramData%\sbxshell\SIDCache.json` | `sbxshell`, **only** when `-sidcache` is omitted | never — delete by hand |
| cache fallback | `<workdir>\.sbxshell-SIDCache.json` | `sbxshell` when ProgramData is unusable | never — delete by hand |
| manual scratch tree | `.\.sbxtest\` | you | you (gitignored) |
| build cache | `.\.gocache\` | Go via `GOCACHE` | never (gitignored) |

Rules that keep this true:

1. **Every ACL e2e run passes an explicit `-sidcache` under `t.TempDir()`.**
   That is what keeps a test run from touching the machine-wide cache and from
   leaving capability ACEs keyed to an identity nobody remembers. MXC e2e runs
   must not pass a `-sidcache`; they assert that no cache, ACL, label or
   sbxshell temp appears.
2. The cache-fallback tests are the only ones that exercise the default
   location, and they never touch the real one: `t.Setenv("ProgramData", <file
   path>)` makes it unusable, and `t.Chdir(t.TempDir())` gives the fallback a
   private home. Restore nothing afterwards — `t.Setenv` and `t.Chdir` do it.
3. **Never launch a built binary from the repo root.** The repo is Low-labeled
   (quirk 1), so the process inherits Low and can label nothing. E2E builds into
   `t.TempDir()`; manual runs copy the binary to `%TEMP%` or
   `%LOCALAPPDATA%\Programs`.
4. Unit tests that write labels or DACLs only touch `t.TempDir()` paths. The
   test binary itself runs from `%TEMP%`, so it is Medium and allowed to.
5. **Each test labels a fresh tree and never reuses another test's folder**, so
   a leftover ACE cannot make a later test pass. `t.TempDir()` is unique per
   test, which is exactly why it is used everywhere.
6. `%TEMP%\sbxshell-<random>` dirs are the tool's own private temp workspaces.
   If a run is killed hard, one can survive; they are safe to delete.
7. After a manual run, `.sbxshell-SIDCache.json` and any `_probe*.exe` may
   appear in the repo root. Both are gitignored; delete them when done.
8. `GOCACHE` is always set to `.gocache\` — the machine may have no writable
   `%LOCALAPPDATA%\go-build`, and this keeps builds reproducible.

## CI and releases

Two workflows in `.github/workflows/`:

- `ci.yml` — runs on push to `main`/`master`, on pull requests and on demand.
  - `verify`: `gofmt -l .` must be empty, then `go vet ./...`,
    `go build ./...`, `go test ./...`; the same checks run in the nested
    `shell/` module.
  - `build`: cross-compile matrix for windows **amd64 and arm64** with
    `CGO_ENABLED=0`, including a `shell/` module build. This is what catches an
    arm64-only breakage before a release does.
  - `e2e`: `SBXSHELL_E2E=1 go test -run TestE2E` on `windows-latest`, whose
    account is elevated enough to write labels. These are the privileged tests,
    and their failure is a real failure.
- `release.yml` — runs when a GitHub release is **published** (a draft becoming
  published counts), or on demand with a `tag` input. `verify` → `build` matrix
  → `publish`.

What a release build does:

1. `go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=<tag>"`.
   The tag's leading `v` is stripped, so `v1.2.3` and `1.2.3` both report
   `sbxshell 1.2.3`.
2. It runs the produced `.exe` with `-version` and fails the job if the reported
   version does not contain the tag — a broken `-X` pattern is otherwise silent.
   It also runs it with `-license` and fails if the embedded terms are missing,
   so a broken `//go:embed` cannot ship a binary without its notice.
3. Packages `sbxshell-<version>-windows-<arch>.zip` containing the exe,
   `README.md`, `USAGE.md`, `VERSIONING.md` and `LICENSE.md`, plus the bare
   `.exe`.
4. `publish` (ubuntu, `gh` CLI — no third-party release action) attaches both
   architectures and `SHA256SUMS.txt` with `--clobber`.

Rules:

- **The version is never hardcoded; the git tag is the version.**
  `version.go` holds `var version string` with **no initializer** and resolves in
  this order:
  1. `-X main.version` — what the release job passes;
  2. the main module version the go command derives from VCS since Go 1.24:
     `0.1.0` at a clean tagged commit, `0.1.0+dirty` with uncommitted changes,
     a pseudo-version `0.1.1-0.20261213205228-50fc2120c5d5` past the tag,
     `0.0.0-<timestamp>-<sha>` with no tag at all;
  3. `dev+<commit>` (plus `.dirty`) from the VCS stamp, for the case where no
     module version was derived, e.g. the module sits in a repository
     subdirectory;
  4. `dev` — `-buildvcs=false` and no `-X`.

  The initializer must stay empty: a function call there would run after the
  linker patch, overwrite it, and silently drop the tag. `main.version` is a
  link-time contract — keep the variable in package `main` with that name even
  if files move. **Never assert a literal version in CI:** the derived version
  moves with every commit (`v0.1.0` plus one commit is already
  `0.1.1-0.<timestamp>-<sha>`). Assert the shape, or match the tag in the
  release job only. See `VERSIONING.md`.
- Never reuse or move a published tag, and tag after the release commit. The
  release job's `-version` check is what catches a build that misreports itself.
- **The release build's runtime checks only run on the amd64 leg.** An arm64
  cross-build cannot execute on the amd64 runner (`not a valid Win32
  application`), so running it there fails the job for the wrong reason.
- **PowerShell needle literals are a trap, and it has already burned a
  release.** `"US$1,000,000"` in a double-quoted string expands `$1` to nothing,
  so the needle silently becomes `US,000,000` and `-like`/`-match` never finds
  the term — the release job failed on that, with the built binary being
  perfectly fine. Use single-quoted needles plus `.Contains()`; never build a
  pattern out of a string that contains `$` followed by a digit.
- Never hand-upload release binaries; the workflow is the only producer, so the
  published checksums correspond to what CI actually built.
- **A stale needle in the workflow is not the only way to ship an empty
  release.** The build job gates `publish`, so anything that makes `build` or
  `verify` red — including a unit test that pins text someone just edited —
  leaves the release with zero assets, and the run looks "green enough" until
  someone opens the release page. When `LICENSE.md` changes, the embedded-terms
  needles in `main_test.go` and `e2e_windows_test.go` change with it, in the same
  commit. v0.1.0 shipped with no assets twice over: first the PowerShell needle,
  then `licensing@example.com` pinned in two tests after the license moved to a
  public issue template.
- **"Re-run all jobs" cannot repair a broken release run.** It replays the
  workflow file *from that run*, YAML bugs included, so it fails identically.
  Re-attach with `gh workflow run release.yml -f tag=vX.Y.Z` (or Actions →
  Release → Run workflow) once the fixed workflow is on the default branch —
  `workflow_dispatch` always executes the default branch's copy, which is why the
  fix has to be pushed first, and why the run must check out that tag
  (`ref: ${{ github.event.release.tag_name || inputs.tag }}`) or it would build
  `main` and stamp it with the old tag's version.
- If the `e2e` job starts failing for environmental reasons on a new runner
  image, fix the environment assumption (or the test) — do not delete the job.
  An e2e suite that never runs proves nothing, and the whole tool is about what
  another process is *not* allowed to do.
- The `stable` toolchain plus `check-latest` is intentional: the newest Go is
  used, and if `go.mod` ever requires something newer than stable,
  `GOTOOLCHAIN=auto` fetches it during the build.
- The checkout is a git repository: `origin` is
  `git@github.com:SBXShell/SBXShell.git` and `main` tracks `origin/main`. The
  first release commit is tagged `v0.1.0`. GitHub blocks pushes that expose a
  private account email (`GH007`), so the repo-local `user.email` is the noreply
  address `8604063+DefinitlyEvil@users.noreply.github.com` (`user.name` stays
  `DefinitlyEvil`); do not "fix" that back to a real address — the push will be
  rejected. Never rewrite pushed history or move the tag just to tidy it up.

## Style

- Standard library plus `golang.org/x/sys/windows` only.
- Errors wrap with `%w` and name the Win32 operation they came from.
- No `panic` outside `main`; no global mutable state. `main` stays thin so the
  logic is testable.
- Windows-only: platform-specific files use the `_windows.go` suffix.
- **Documentation never contains dates.** Neither file names nor headings/body
  text in documentation include dates. Planning notes live in the gitignored
  `docs/plans/`. Release notes and design notes state behavior, evidence and
  limits, not a dated diary or filler.
- **`.gitattributes` pins `eol=lf` for the whole tree, and must stay.** The
  Windows CI runner checks out with `core.autocrlf=true` by default; without
  that rule every `.go` file arrives with CRLF and `gofmt -l .` fails the
  `verify` job on all of them. Binary assets are marked `binary` so they are
  never touched.
