# Inheritance-only provisioning (the DSH way)

Date: 2026-12-19

## Goal

Stop sbxshell from re-writing the security descriptor of every existing child
when it grants a directory. The root gets one `SetNamedSecurityInfo` call; the
Windows automatic-inheritance pass propagates the inheritable ACEs and the
mandatory label to the existing tree. Normal grants do no Go-side tree walk and
no per-child readback. Repeated runs see the root already exact and do nothing.

The first grant on a large tree still pays one synchronous Windows propagation
pass, exactly as DSH does. What disappears is sbxshell's extra per-child work:
no explicit non-inherited ACE copies, no child rewrites that trigger a fresh
subtree propagation, and no per-child `GetNamedSecurityInfo`/`readDACL`
round-trips.

## Non-goals

- Do not change the three-ACE grant shape, the token restrictions, SID
  derivation, or the SID cache file format.
- Do not adopt DSH's standing workspace grant. sbxshell keeps its explicit
  `-label medium` / `-restore` undo.
- Do not change policy for file targets. Files still get one explicit write.
- Do not add a shell-out fallback; every read/write stays on the Win32 APIs.

## Provisioning semantics

- **`-label low` / `-label high`** (grant): root only. For a directory the
  inheritable allow ACE, `Everyone` deny and label are written at the root and
  Windows propagates them. `-recursive` no longer walks: it forces one rewrite
  of the root so Windows re-runs propagation (repair after an interrupted run).
- **`-label medium`** (undo): keep the child walk. It is the cleanup path for
  trees provisioned by older sbxshell versions, which stamped every existing
  child with explicit non-inherited ACEs and labels. Root removal handles the
  inherited copies first; the walk then removes the legacy explicit ones and
  converges a stale, partially restored tree. `-recursive` forces the root
  rewrite as above.
- **`-label none`**: unchanged, no walk.
- **`-recursive`**: keep the CLI flag and the config field, but its meaning is
  "force the root write so automatic inheritance runs again", not "walk the
  children from Go". Normal runs stay idempotent.
- The root label and allowlist are still read back. Descendant propagation is
  performed and verified by Windows; sbxshell no longer verifies every child.

## `-restore` compatibility

`-restore` must clean both generations of on-disk state from one SID cache:

1. **Previous sbxshell versions**: root and every existing child carry explicit
   (non-inherited) copies of the root's capability ACE and Low label. A
   root-only revoke leaves those behind, so the existing descendant walk in
   `restoreCapability` remains mandatory.
2. **This version**: children carry only inherited ACEs/labels. A root revoke
   lets Windows remove the inherited copies; the walk still visits every child
   and removes anything left (including a protected child that did not inherit,
   or a partial-restore remnant).

The restore walk runs regardless of whether the root looked clean, keeps
per-object failures joined so the cache entry is retained for a retry, and drops
the entry only after all objects it visited succeeded. Tests cover both an
old-style tree (explicit child stamps) and a new-style tree (root-only grant,
inherited children), and the e2e test provisions with the new code and restores
from its cache.

## Code changes

- `acl.go`
  - Add `objectEdit.Force`: bypass the "already satisfied" short-circuit and
    call `SetNamedSecurityInfo` again. For a grant, write the merged DACL and
    label; for a revoke with nothing to drop, re-write the current non-nil DACL
    (never turn a missing DACL into a NULL one) and the label so inheritance is
    re-imposed.
  - Keep readback verification. Consider verifying revocation as well, but do
    not introduce a false failure when another ancestor still grants another
    SID; the restore walk and its tests are the guarantee for each cache entry.
- `integrity.go`
  - `provisionAll`: apply the root edit once; no automatic walk for `low`/`high`.
    Set `edit.Force` when `-recursive` and the target is a directory.
  - Keep the child walk only for `-label medium` (undo/legacy cleanup). Rename
    the helper to reflect that it is now the undo sweep, not first-provisioning
    stamping.
  - Remove the now-unused `io/fs` import if the helper no longer uses it; keep
    the rollback helper's walking imports as needed.
  - Update comments that say inheritance covers only new children.
  - `tempWorkspace.provision` is already root-only; verify no change is needed.
- `restore.go`
  - No semantic change required: the walk is retained for legacy explicit ACEs
    and for verifying/repairing the new inherited state. Update the comment to
    describe both generations.
- `main.go` / `config.go`
  - Update `-recursive` help and the `Config.Recursive` comment.
- Docs
  - `AGENTS.md` invariant 12 and layout table.
  - `README.md` steps 3-7 and the "What this is not" limits.
  - `USAGE.md` `-recursive`, "Children that already existed", Undo, and
    "Restoring from a SID cache" sections.

## Tests

- New unit test: root-only provision with pre-existing child dirs/files leaves
  the children with inherited capability ACEs and Low labels and **zero**
  explicit capability ACEs. Assert the root still has its explicit ACEs.
- New unit test: `-recursive` forces a root rewrite (summary/count shows a
  change) but still does not add explicit child ACEs.
- New unit test: restore a new-style tree (root provisioned, children
  inherited) and assert every object has no capability ACE, no `Everyone`
  delete-child deny, and Medium labels.
- Existing restore test with explicit root/sub/file grants is kept as the
  previous-version (legacy explicit child stamp) case.
- Existing `TestRevokingParentDoesNotRemoveStampedChildAce` stays, with comments
  clarified that the explicit child grant is the legacy form that justifies the
  restore walk.
- E2E `TestE2ELowIntegrityInheritsToExistingChildren` (renamed from
  `TestE2ELowIntegrityRecursive`): provision a pre-existing tree without
  `-recursive` and prove the child is writable and inherits the Low label. Add
  a separate `-recursive` run asserting a forced root rewrite and no explicit
  child ACEs.
- E2E `TestE2ERestoreFromSIDCache`: assert the existing child showed the
  inherited capability ACE/Low label after the new provisioning, then restore
  and assert everything is clean, labels Medium, and the cache is empty. Keep
  the second restore no-op check.

## Verification sequence

1. Before relying on it, run the root-only grant unit test with a throwaway tree
   and confirm the label and ACE propagate to existing children (the test uses
   the real Win32 API).
2. Implement the provisioning/force changes.
3. Add and run the restore/inheritance tests.
4. Update docs and `go vet`/test.
5. Run e2e (`SBXSHELL_E2E=1`) with a Medium-integrity token, building into
   `t.TempDir()` as the test helpers do. Do not run a binary from the repo root.
6. Review the working tree; leave all new changes uncommitted.

## Risks and limitations

- Descendant enforcement is now Windows' best effort: children with protected
  DACLs or disabled inheritance do not receive the inherited grant, and
  sbxshell no longer detects them. Document this as a limitation.
- The first grant on a huge tree still blocks for the Windows propagation pass;
  do not promise zero-cost provisioning.
- A legacy tree retains explicit child copies until an undo/restore. New grants
  do not add more; `-restore` and `-label medium` clean them because both keep
  the walk.
- Verify whether Windows propagation traverses junctions/reparse points; if it
  does, decide on a read-only preflight guard before removing any safety claim.
