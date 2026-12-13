//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestDeriveCapabilitySID(t *testing.T) {
	workspace := deriveCapabilitySID(workspaceSIDSalt, `C:\Work\Box`)

	// The derivation folds case so a differently-cased path is the same path.
	if got := deriveCapabilitySID(workspaceSIDSalt, `c:\work\box`); got != workspace {
		t.Fatalf("case changed the SID: %q vs %q", got, workspace)
	}
	if !strings.HasPrefix(workspace, "S-1-4-") {
		t.Fatalf("SID %q is not in the S-1-4 shape CreateRestrictedToken accepts", workspace)
	}
	sid, err := windows.StringToSid(workspace)
	if err != nil {
		t.Fatalf("StringToSid(%q): %v", workspace, err)
	}
	if got := sid.String(); got != workspace {
		t.Fatalf("SID does not round-trip: %q became %q", workspace, got)
	}

	// Temp identities are domain-separated from workspace identities.
	temp := deriveCapabilitySID(tempSIDSalt, `C:\Work\Box`)
	if temp == workspace {
		t.Fatalf("temp and workspace identities collide on %q", workspace)
	}
	if !strings.HasSuffix(temp, "-1") {
		t.Fatalf("temp identity %q lacks its domain-separating sub-authority", temp)
	}

	// Different paths get different identities.
	if other := deriveCapabilitySID(workspaceSIDSalt, `C:\Work\Box2`); other == workspace {
		t.Fatalf("two paths share the identity %q", workspace)
	}
}

func TestCanonicalPathConverges(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "Some Folder", "inner")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := canonicalPath(sub)
	if err != nil {
		t.Fatalf("canonicalPath: %v", err)
	}
	for _, spelling := range []string{
		sub,
		sub + `\`,
		sub + `\\`,
		strings.ReplaceAll(sub, `\`, `\\`),
		strings.ToUpper(sub),
		strings.ToLower(sub),
		filepath.Join(sub, ".", "..", filepath.Base(sub)),
		`\\?\` + sub,
	} {
		got, err := canonicalPath(spelling)
		if err != nil {
			t.Errorf("canonicalPath(%q): %v", spelling, err)
			continue
		}
		if got != want {
			t.Errorf("canonicalPath(%q) = %q, want %q", spelling, got, want)
		}
	}
}

func TestSIDCacheReusesOneEntryPerPath(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "SIDCache.json")
	box := filepath.Join(dir, "box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalPath(box)
	if err != nil {
		t.Fatal(err)
	}

	cache, err := openSIDCache(cachePath)
	if err != nil {
		t.Fatalf("openSIDCache on a missing file: %v", err)
	}
	first, err := cache.sidFor(canonical)
	if err != nil {
		t.Fatal(err)
	}
	// Every spelling of the same directory must land on the same entry.
	for _, spelling := range []string{
		strings.ToUpper(canonical),
		strings.ReplaceAll(canonical, `\`, `\\`),
		canonical + `\`,
	} {
		got, err := cache.sidFor(spelling)
		if err != nil {
			t.Fatal(err)
		}
		if got != first {
			t.Fatalf("spelling %q got SID %q, want %q", spelling, got, first)
		}
	}
	if err := cache.save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	// The file must hold exactly one entry, and reloading must return the value.
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var file sidCacheFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("cache is not valid JSON: %v\n%s", err, raw)
	}
	if len(file.SIDs) != 1 {
		t.Fatalf("cache holds %d entries, want 1:\n%s", len(file.SIDs), raw)
	}
	again, err := openSIDCache(cachePath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got, err := again.sidFor(canonical); err != nil || got != first {
		t.Fatalf("reloaded SID = %q (%v), want %q", got, err, first)
	}

	// The cache is itself an allowlist worth protecting: it must sit at Medium
	// so no low-integrity child can rewrite its own identity.
	info, err := readLabel(cachePath)
	if err != nil {
		t.Fatalf("readLabel(cache): %v", err)
	}
	if info.SID != IntegrityMedium.sid() {
		t.Fatalf("cache label = %q, want %q", orNone(info.SID), IntegrityMedium.sid())
	}
}

func TestSIDCacheRejectsBadFile(t *testing.T) {
	for name, body := range map[string]string{
		"not json":       `{not json`,
		"invalid sid":    `{"version":1,"sids":{"c:\\x":"not-a-sid"}}`,
		"future version": `{"version":99,"sids":{}}`,
	} {
		path := filepath.Join(t.TempDir(), "SIDCache.json")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := openSIDCache(path); err == nil {
			t.Errorf("%s: openSIDCache accepted a broken cache", name)
		}
	}
}

func TestApplyObjectEditGrantAndRevoke(t *testing.T) {
	dir := t.TempDir()
	sidStr := deriveCapabilitySID(workspaceSIDSalt, `C:\probe\granted`)
	sid, err := windows.StringToSid(sidStr)
	if err != nil {
		t.Fatal(err)
	}
	edit := objectEdit{Path: dir, IsDir: true, Label: IntegrityLow, Grant: sid}

	res, err := applyObjectEdit(edit)
	if err != nil {
		t.Fatalf("applyObjectEdit: %v", err)
	}
	if !res.Changed || res.Satisfied {
		t.Fatalf("first apply: changed=%v satisfied=%v, want changed", res.Changed, res.Satisfied)
	}

	info, err := readLabel(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.SID != IntegrityLow.sid() {
		t.Fatalf("label = %q, want %q", orNone(info.SID), IntegrityLow.sid())
	}
	if info.Flags&(objectInheritAce|containerInheritAce) != objectInheritAce|containerInheritAce {
		t.Fatalf("label flags = 0x%x, want inheritable", info.Flags)
	}

	dacl, err := readDACL(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !grantSatisfied(dacl, sid, true) {
		t.Fatal("allowlist does not read back: allow ACE, root deny or world deny is missing")
	}

	// A second identical pass must be a no-op, and must not accumulate ACEs.
	before := aceCount(dacl)
	res, err = applyObjectEdit(edit)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if !res.Satisfied || res.Changed {
		t.Fatalf("second apply: changed=%v satisfied=%v, want satisfied", res.Changed, res.Satisfied)
	}
	if dacl, err = readDACL(dir); err != nil {
		t.Fatal(err)
	}
	if got := aceCount(dacl); got != before {
		t.Fatalf("ACE count went from %d to %d on an idempotent rerun", before, got)
	}

	// Revoking drops our ACEs byte-precisely and restores the Medium label.
	res, err = applyObjectEdit(objectEdit{
		Path: dir, IsDir: true, Label: IntegrityMedium, Revoke: sid,
	})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if !res.Changed {
		t.Fatalf("revoke reported no change")
	}
	if dacl, err = readDACL(dir); err != nil {
		t.Fatal(err)
	}
	if grantPresent(dacl, sid) {
		t.Fatal("allow ACE survived the revoke")
	}
	if worldDenyPresent(dacl) {
		t.Fatal("world FILE_DELETE_CHILD deny survived the revoke")
	}
	if info, err = readLabel(dir); err != nil {
		t.Fatal(err)
	}
	if info.SID != IntegrityMedium.sid() {
		t.Fatalf("label after revoke = %q, want %q", orNone(info.SID), IntegrityMedium.sid())
	}
}

func TestWriteGrantMask(t *testing.T) {
	// The grant must allow writing, appending, deleting and deleting children,
	// while withholding the two rights that would let the child edit its own
	// security descriptor and walk out of the sandbox.
	for _, right := range []struct {
		name string
		bit  uint32
	}{
		{"FILE_WRITE_DATA", windows.FILE_WRITE_DATA},
		{"FILE_APPEND_DATA", windows.FILE_APPEND_DATA},
		{"FILE_WRITE_EA", windows.FILE_WRITE_EA},
		{"FILE_WRITE_ATTRIBUTES", windows.FILE_WRITE_ATTRIBUTES},
		{"DELETE", windows.DELETE},
		{"FILE_DELETE_CHILD", fileDeleteChildRight},
	} {
		if writeGrantMask&right.bit == 0 {
			t.Errorf("writeGrantMask 0x%08x lacks %s", writeGrantMask, right.name)
		}
	}
	for _, right := range []struct {
		name string
		bit  uint32
	}{
		{"WRITE_DAC", windows.WRITE_DAC},
		{"WRITE_OWNER", windows.WRITE_OWNER},
		{"READ_CONTROL", windows.READ_CONTROL},
	} {
		if writeGrantMask&right.bit != 0 {
			t.Errorf("writeGrantMask 0x%08x must not include %s", writeGrantMask, right.name)
		}
	}
}

// aceCount reads the ACE count out of an ACL without copying it.
func aceCount(acl *windows.ACL) int {
	if acl == nil {
		return 0
	}
	return int((*aclHeader)(unsafe.Pointer(acl)).AceCount)
}

// fileAsDir returns a path whose parent is a regular file, so any attempt to
// create a directory beneath it fails.
func fileAsDir(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(file, "SIDCache.json")
}

func TestSIDCacheFallsBackToWorkdir(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	// Point ProgramData somewhere unusable: a directory cannot be created there.
	t.Setenv("ProgramData", fileAsDir(t))

	cfg := &Config{}
	cache, err := openSIDCacheFor(cfg, func(string, ...any) {})
	if err != nil {
		t.Fatalf("openSIDCacheFor did not fall back: %v", err)
	}
	if filepath.Base(cache.path) != fallbackSIDCacheName {
		t.Fatalf("cache path = %q, want the working-directory fallback", cache.path)
	}
	if dir := filepath.Dir(cache.path); !strings.EqualFold(dir, work) {
		t.Fatalf("fallback cache sits in %q, want the working directory %q", dir, work)
	}
	// The fallback must actually work: write it and read it back.
	if _, err := cache.sidFor(`c:\work\box`); err != nil {
		t.Fatal(err)
	}
	if err := cache.save(); err != nil {
		t.Fatalf("saving the fallback cache: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, fallbackSIDCacheName)); err != nil {
		t.Fatalf("fallback cache was not written: %v", err)
	}
	// The working directory must not be relabeled as a side effect.
	if info, err := readLabel(work); err != nil {
		t.Fatalf("readLabel(workdir): %v", err)
	} else if info.SID == IntegrityLow.sid() {
		t.Fatalf("the working directory was demoted to Low")
	}
}

func TestSIDCacheExplicitPathNeverFallsBack(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	cfg := &Config{SidCache: fileAsDir(t)}
	if _, err := openSIDCacheFor(cfg, func(string, ...any) {}); err == nil {
		t.Fatalf("an explicit unusable -sidcache path was accepted")
	}
	if _, err := os.Stat(filepath.Join(work, fallbackSIDCacheName)); err == nil {
		t.Fatalf("an explicit path still created the working-directory fallback")
	}

	// Same rule at save time: a write failure is an error, not a relocation.
	cache, err := openSIDCache(filepath.Join(work, "ok.json"))
	if err != nil {
		t.Fatal(err)
	}
	cache.path = fileAsDir(t)
	cache.explicit = true
	if _, err := cache.sidFor(`c:\work\box`); err != nil {
		t.Fatal(err)
	}
	if err := cache.save(); err == nil {
		t.Fatalf("saving to an unwritable explicit path succeeded")
	}
}

func TestSIDCacheDefaultFallsBackOnSaveFailure(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	cache, err := openSIDCache(filepath.Join(work, "first.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the primary location becoming unwritable after it was opened.
	cache.path = fileAsDir(t)
	cache.fallbacks = []string{filepath.Join(work, "second.json")}
	cache.logf = func(string, ...any) {}
	cache.protectDir = false
	if _, err := cache.sidFor(`c:\work\box`); err != nil {
		t.Fatal(err)
	}
	if err := cache.save(); err != nil {
		t.Fatalf("save did not use the fallback: %v", err)
	}
	if cache.path != filepath.Join(work, "second.json") {
		t.Fatalf("cache path = %q, want the fallback", cache.path)
	}
	if _, err := os.Stat(filepath.Join(work, "second.json")); err != nil {
		t.Fatalf("fallback cache was not written: %v", err)
	}
}

func TestSIDCacheAllLocationsFailLoudly(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	cache, err := openSIDCache(filepath.Join(work, "first.json"))
	if err != nil {
		t.Fatal(err)
	}
	cache.path = fileAsDir(t)
	cache.fallbacks = []string{fileAsDir(t)}
	cache.logf = func(string, ...any) {}
	if _, err := cache.sidFor(`c:\work\box`); err != nil {
		t.Fatal(err)
	}
	err = cache.save()
	if err == nil {
		t.Fatal("save reported success when every location was unwritable")
	}
	if !strings.Contains(err.Error(), "cannot write the SID cache anywhere") {
		t.Fatalf("error should name the failure: %v", err)
	}
}
