# Inheritance-only provisioning: measured ACL improvement

Comparison: previous provisioning at `e85a097` (the same grant code as
`v0.1.2`) against this refactor at `6fccc6b`.

## Why this changed

Before this refactor, granting a directory with `-label low` did more than
write the root. Whenever the root was not already exact, `provisionTree` walked
every existing child and applied the root's edit to it. Each child directory
received its own explicit, non-inherited copies of the grant ACEs on top of the
copies Windows had already inherited from the root. Each child file received an
explicit capability allow on top of the inherited allow.

The tree worked and restore could still clean it, but the intermediate ACLs
were noisy and the first grant rewrote every object in the tree.

Now the root is the only object written. Windows' synchronous inheritance pass
carries the root's inheritable allow ACE, `Everyone` delete-child deny and
mandatory label to the children that already exist. A rerun finds the root
already exact and does nothing; `-recursive` forces one root rewrite so
propagation runs again. `-label medium` and `-restore` keep their child walk,
because trees provisioned by older sbxshell versions still carry explicit
legacy stamps that a root-only write cannot remove.

## Measurement method

- Built both commits into `%TEMP%` so the binaries ran at Medium integrity; the
  repository itself is Low-labeled and cannot provision test paths.
- Created two identical trees, each with `box\sub\file.txt`, and ran the first
  grant on each with `-label low` and an explicit cache:
  `-path <box> -sidcache <cache> -label low -exec cmd.exe -args "/c exit 0"`.
- Inspected the resulting DACLs. Every object also carried three baseline ACEs
  inherited from `%TEMP%` (SYSTEM, Administrators, the user). Those three are
  included in the totals below but are not "target" grant entries.

## ACLs after the first grant

"Target" means entries for the capability SID or the `Everyone`
`FILE_DELETE_CHILD` deny that the grant manages.

| Object | Previous version | New version |
| --- | --- | --- |
| Root directory | 6 ACEs: 3 explicit target + 3 baseline | 6 ACEs: 3 explicit target + 3 baseline — unchanged |
| Child directory `sub` | 8 ACEs: **3 explicit target** + **2 inherited target** + 3 baseline | 5 ACEs: **0 explicit** + 2 inherited target + 3 baseline |
| Child file `file.txt` | 5 ACEs: **1 explicit target** + 1 inherited target + 3 baseline | 4 ACEs: **0 explicit** + 1 inherited target + 3 baseline |

The old child directory carried explicit copies of:

- the capability allow ACE;
- the capability `DELETE`/`FILE_DELETE_CHILD` deny (the "root cannot delete its
  own grant" ACE);
- the `Everyone` `FILE_DELETE_CHILD` deny.

It also inherited allow and `Everyone` deny copies from the root, so both were
duplicated. The new child directory has only the two inherited target entries:
no explicit duplicates and no per-child capability-root deny. The old child
file had an explicit allow plus the inherited allow; the new file has only the
inherited allow.

The root itself is intentionally unchanged: three explicit target ACEs remain
part of the grant contract.

## Object changes per operation

| Operation | Previous version | New version |
| --- | --- | --- |
| First `-label low` grant | `3 object(s)` changed | `1 object(s)` changed |
| `-restore` of that tree | `3 object(s)` changed | `1 object(s)` changed |
| ACLs after restore | 3 total ACEs per object, 0 capability ACEs, 0 `Everyone` deny ACEs | Same |

The restore comparison restores each generation with its own binary. A new
binary given a legacy tree still walks and rewrites the children that carry
explicit stamps; that is the compatibility path, not the new-generation path
measured here.

## Tests that now pin this

- `TestProvisionGrantUsesInheritanceOnly`: pre-existing children get the
  inherited capability ACE with zero explicit child capability ACEs; the root
  keeps its explicit grant.
- `TestRecursiveForcesRootRewriteWithoutStampingChildren` and
  `TestRecursiveUndoForcesOnlyRoot`: only the root is rewritten, the children
  are read, and no explicit stamps reappear.
- `TestE2ELowIntegrityInheritsToExistingChildren`: real CLI run without
  `-recursive`; children inherit the ACE and Low label; a second `-recursive`
  run forces the root rewrite without stamping children.
- `TestRestoreSIDCacheCleansInheritedTree` and `TestE2ERestoreFromSIDCache`:
  new-style inherited trees are cleaned, labels return to Medium, and the cache
  entry is dropped.
- Legacy coverage stays in `TestLabelMediumCleansLegacyExplicitChildren`,
  `TestRestoreSIDCacheRemovesGrantsAndDropsEntries`, and
  `TestRevokingParentDoesNotRemoveStampedChildAce`.

## Limits

- Descendant enforcement is Windows' best effort. A child with a protected DACL
  or inheritance disabled does not receive the root's grant, and a normal grant
  no longer walks to discover that case.
- Legacy explicit child stamps remain until `-label medium` or `-restore`. New
  grants do not add more, but removing the old ones still needs the undo walk.
- The first grant still pays one synchronous Windows inheritance pass over the
  tree. The saving is sbxshell's per-child rewrites, readbacks and explicit
  copies, not the OS propagation itself.
