//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// capabilityACEKinds counts how the capability SID appears in a DACL. An
// explicit ACE has no INHERITED_ACE flag; an inherited one does.
type capabilityACEKinds struct {
	explicitAllow  int
	inheritedAllow int
	explicitDeny   int
	inheritedDeny  int
}

func capabilityACEs(t *testing.T, path string, sid *windows.SID) capabilityACEKinds {
	t.Helper()
	dacl, err := readDACL(path)
	if err != nil {
		t.Fatalf("readDACL(%s): %v", path, err)
	}
	var kinds capabilityACEKinds
	if err := forEachACE(dacl, func(aceType, aceFlags uint8, _ uint32, aceSID *windows.SID) bool {
		if !windows.EqualSid(aceSID, sid) {
			return true
		}
		inherited := aceFlags&inheritedAce != 0
		if aceType == aceTypeAllowed {
			if inherited {
				kinds.inheritedAllow++
			} else {
				kinds.explicitAllow++
			}
		} else if aceType == aceTypeDenied {
			if inherited {
				kinds.inheritedDeny++
			} else {
				kinds.explicitDeny++
			}
		}
		return true
	}); err != nil {
		t.Fatalf("forEachACE(%s): %v", path, err)
	}
	return kinds
}

func newTestProvisioner(t *testing.T, cachePath string, level Integrity, recursive bool) (*provisioner, *sidCache) {
	t.Helper()
	cache, err := openSIDCache(cachePath)
	if err != nil {
		t.Fatalf("openSIDCache: %v", err)
	}
	cfg := &Config{
		Label:     LabelConfig{Level: string(level)},
		Recursive: recursive,
	}
	return newProvisioner(cfg, &capabilitySet{cache: cache}, nil), cache
}

func testCapabilitySID(t *testing.T, path string) (*windows.SID, string) {
	t.Helper()
	canonical, err := canonicalPath(path)
	if err != nil {
		t.Fatalf("canonicalPath(%s): %v", path, err)
	}
	sddl := deriveCapabilitySID(workspaceSIDSalt, canonical)
	sid, err := windows.StringToSid(sddl)
	if err != nil {
		t.Fatalf("StringToSid(%s): %v", sddl, err)
	}
	return sid, sddl
}

// TestProvisionGrantUsesInheritanceOnly pins the DSH-style grant: the root has
// the explicit allowlist and the pre-existing children receive it only through
// Windows' automatic inheritance. The children must not be stamped with their
// own explicit copies, and a rerun must not add any.
func TestProvisionGrantUsesInheritanceOnly(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "box")
	sub := filepath.Join(box, "sub")
	file := filepath.Join(sub, "file.txt")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p, _ := newTestProvisioner(t, filepath.Join(t.TempDir(), "SIDCache.json"), IntegrityLow, false)
	if err := p.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("provisionAll: %v", err)
	}
	if p.changed != 1 || p.satisfied != 0 {
		t.Fatalf("first run changed=%d satisfied=%d, want 1 changed at the root only", p.changed, p.satisfied)
	}

	sid, _ := testCapabilitySID(t, box)
	rootACEs := capabilityACEs(t, box, sid)
	if rootACEs.explicitAllow != 1 || rootACEs.explicitDeny != 1 {
		t.Fatalf("root ACEs = %+v, want one explicit allow and one explicit root deny", rootACEs)
	}
	for _, target := range []struct {
		path  string
		isDir bool
	}{
		{sub, true},
		{file, false},
	} {
		info, err := readLabel(target.path)
		if err != nil {
			t.Fatalf("readLabel(%s): %v", target.path, err)
		}
		if info.SID != IntegrityLow.sid() {
			t.Fatalf("%s label = %q, want %q", target.path, orNone(info.SID), IntegrityLow.sid())
		}
		kinds := capabilityACEs(t, target.path, sid)
		if kinds.explicitAllow != 0 || kinds.explicitDeny != 0 {
			t.Fatalf("%s was stamped explicitly: %+v", target.path, kinds)
		}
		if kinds.inheritedAllow == 0 {
			t.Fatalf("%s did not inherit the capability allow ACE: %+v", target.path, kinds)
		}
	}

	// The root is now exact; the next run must do nothing and the children
	// must keep their inherited-only descriptor.
	if err := p.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("second provisionAll: %v", err)
	}
	if p.changed != 1 || p.satisfied != 1 {
		t.Fatalf("second run changed=%d satisfied=%d, want unchanged with one satisfied", p.changed, p.satisfied)
	}
	for _, path := range []string{sub, file} {
		kinds := capabilityACEs(t, path, sid)
		if kinds.explicitAllow != 0 || kinds.explicitDeny != 0 {
			t.Fatalf("%s gained an explicit ACE on rerun: %+v", path, kinds)
		}
	}
}

// TestRecursiveForcesRootRewriteWithoutStampingChildren pins the new meaning of
// -recursive: it rewrites the root so Windows re-propagates inheritance, but it
// does not turn the children into explicit copies.
func TestRecursiveForcesRootRewriteWithoutStampingChildren(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "box")
	sub := filepath.Join(box, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	first, _ := newTestProvisioner(t, cachePath, IntegrityLow, false)
	if err := first.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("initial provisionAll: %v", err)
	}
	dacl, err := readDACL(box)
	if err != nil {
		t.Fatal(err)
	}
	acesBefore := aceCount(dacl)

	sid, _ := testCapabilitySID(t, box)
	second, _ := newTestProvisioner(t, cachePath, IntegrityLow, true)
	if err := second.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("recursive provisionAll: %v", err)
	}
	if second.changed != 1 {
		t.Fatalf("-recursive changed=%d roots, want 1 forced root rewrite", second.changed)
	}

	dacl, err = readDACL(box)
	if err != nil {
		t.Fatal(err)
	}
	if got := aceCount(dacl); got != acesBefore {
		t.Fatalf("forced rewrite grew the root from %d to %d ACEs", acesBefore, got)
	}
	kinds := capabilityACEs(t, sub, sid)
	if kinds.explicitAllow != 0 || kinds.explicitDeny != 0 {
		t.Fatalf("-recursive stamped the child explicitly: %+v", kinds)
	}
	if kinds.inheritedAllow == 0 {
		t.Fatalf("child lost its inherited allow ACE after the forced rewrite: %+v", kinds)
	}
}

// TestLabelMediumCleansLegacyExplicitChildren covers the cleanup promise for
// older trees: a child stamped explicitly by a previous sbxshell version must
// still be cleaned by -label medium even though grants no longer walk.
func TestLabelMediumCleansLegacyExplicitChildren(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "box")
	sub := filepath.Join(box, "sub")
	file := filepath.Join(sub, "file.txt")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sid, _ := testCapabilitySID(t, box)
	grantCapability(t, box, true, sid)
	grantCapability(t, sub, true, sid)
	grantCapability(t, file, false, sid)
	for _, path := range []string{sub, file} {
		if kinds := capabilityACEs(t, path, sid); kinds.explicitAllow == 0 {
			t.Fatalf("legacy setup for %s did not stamp an explicit ACE: %+v", path, kinds)
		}
	}

	p, _ := newTestProvisioner(t, filepath.Join(t.TempDir(), "SIDCache.json"), IntegrityMedium, false)
	if err := p.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("-label medium provisionAll: %v", err)
	}
	for _, path := range []string{box, sub, file} {
		info, err := readLabel(path)
		if err != nil {
			t.Fatalf("readLabel(%s): %v", path, err)
		}
		if info.SID != IntegrityMedium.sid() {
			t.Fatalf("%s label = %q, want %q", path, orNone(info.SID), IntegrityMedium.sid())
		}
		dacl, err := readDACL(path)
		if err != nil {
			t.Fatalf("readDACL(%s): %v", path, err)
		}
		if grantPresent(dacl, sid) {
			t.Fatalf("%s still carries a capability ACE", path)
		}
		if worldDenyPresent(dacl) {
			t.Fatalf("%s still carries the Everyone delete-child deny", path)
		}
	}
}

// TestRecursiveUndoForcesOnlyRoot checks that -recursive on the undo path does
// not leak Force into the legacy cleanup walk: only the root is rewritten, the
// children are just read.
func TestRecursiveUndoForcesOnlyRoot(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "box")
	sub := filepath.Join(box, "sub")
	file := filepath.Join(sub, "file.txt")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	grant, _ := newTestProvisioner(t, cachePath, IntegrityLow, false)
	if err := grant.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("grant provisionAll: %v", err)
	}
	clean, _ := newTestProvisioner(t, cachePath, IntegrityMedium, false)
	if err := clean.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("undo provisionAll: %v", err)
	}

	recursive, _ := newTestProvisioner(t, cachePath, IntegrityMedium, true)
	if err := recursive.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("recursive undo provisionAll: %v", err)
	}
	if recursive.changed != 1 || recursive.satisfied != 2 {
		t.Fatalf("recursive undo changed=%d satisfied=%d, want only the root changed and 2 children satisfied",
			recursive.changed, recursive.satisfied)
	}
}

// TestRestoreSIDCacheCleansInheritedTree is the new-generation restore case:
// provisioning wrote only the root, the children inherited, and -restore must
// leave every object clean (and drop the cache entry).
func TestRestoreSIDCacheCleansInheritedTree(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "box")
	sub := filepath.Join(box, "sub")
	file := filepath.Join(sub, "file.txt")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	p, _ := newTestProvisioner(t, cachePath, IntegrityLow, false)
	if err := p.provisionAll([]Target{{Path: box, IsDir: true}}); err != nil {
		t.Fatalf("provisionAll: %v", err)
	}
	sid, sidStr := testCapabilitySID(t, box)
	if kinds := capabilityACEs(t, file, sid); kinds.inheritedAllow == 0 {
		t.Fatalf("new-style provisioning did not reach the child by inheritance: %+v", kinds)
	}

	canonical, err := canonicalPath(box)
	if err != nil {
		t.Fatal(err)
	}
	restoreCache := filepath.Join(t.TempDir(), "restore.json")
	writeRestoreCache(t, restoreCache, map[string]string{cacheKey(canonical): sidStr})
	stats, err := restoreSIDCache(restoreCache, nil)
	if err != nil {
		t.Fatalf("restoreSIDCache: %v", err)
	}
	if stats.entries != 1 || stats.cleaned != 1 || stats.remaining != 0 {
		t.Fatalf("stats = %+v, want 1 entry cleaned and dropped", stats)
	}
	for _, path := range []string{box, sub, file} {
		info, err := readLabel(path)
		if err != nil {
			t.Fatalf("readLabel(%s): %v", path, err)
		}
		if info.SID != IntegrityMedium.sid() {
			t.Fatalf("%s label = %q, want %q", path, orNone(info.SID), IntegrityMedium.sid())
		}
		kinds := capabilityACEs(t, path, sid)
		if kinds.explicitAllow != 0 || kinds.inheritedAllow != 0 || kinds.explicitDeny != 0 || kinds.inheritedDeny != 0 {
			t.Fatalf("%s still carries capability ACEs: %+v", path, kinds)
		}
		dacl, err := readDACL(path)
		if err != nil {
			t.Fatalf("readDACL(%s): %v", path, err)
		}
		if worldDenyPresent(dacl) {
			t.Fatalf("%s still carries the Everyone delete-child deny", path)
		}
	}
}
