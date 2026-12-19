//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// writeRestoreCache writes a SID cache file directly, the way a previous run
// would have left it.
func writeRestoreCache(t *testing.T, path string, sids map[string]string) {
	t.Helper()
	data, err := json.MarshalIndent(sidCacheFile{Version: sidCacheVersion, SIDs: sids}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// grantCapability installs the same Low label + allowlist the provisioner
// installs, so the restore tests start from a real grant.
func grantCapability(t *testing.T, path string, isDir bool, sid *windows.SID) {
	t.Helper()
	if _, err := applyObjectEdit(objectEdit{
		Path: path, IsDir: isDir, Label: IntegrityLow, Grant: sid,
	}); err != nil {
		t.Fatalf("grant %s: %v", path, err)
	}
}

func TestRestoreSIDCacheRemovesGrantsAndDropsEntries(t *testing.T) {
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

	canonical, err := canonicalPath(box)
	if err != nil {
		t.Fatal(err)
	}
	sidStr := deriveCapabilitySID(workspaceSIDSalt, canonical)
	sid, err := windows.StringToSid(sidStr)
	if err != nil {
		t.Fatal(err)
	}
	targets := []Target{
		{Path: box, IsDir: true},
		{Path: sub, IsDir: true},
		{Path: file, IsDir: false},
	}
	for _, target := range targets {
		grantCapability(t, target.Path, target.IsDir, sid)
	}

	// One live entry and one whose path is long gone: a partially restored
	// cache can contain both.
	missing := filepath.Join(root, "gone")
	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	writeRestoreCache(t, cachePath, map[string]string{
		cacheKey(canonical): sidStr,
		cacheKey(missing):   deriveCapabilitySID(workspaceSIDSalt, missing),
	})

	var logs []string
	stats, err := restoreSIDCache(cachePath, func(format string, a ...any) {
		logs = append(logs, fmt.Sprintf(format, a...))
	})
	if err != nil {
		t.Fatalf("restoreSIDCache: %v\n%s", err, strings.Join(logs, "\n"))
	}
	if stats.entries != 2 || stats.cleaned != 1 || stats.dropped != 1 || stats.remaining != 0 {
		t.Fatalf("stats = %+v, want 2 entries, 1 cleaned, 1 dropped, 0 remaining", stats)
	}

	// Every object that carried the grant is back to Medium and clean.
	for _, target := range targets {
		info, err := readLabel(target.Path)
		if err != nil {
			t.Fatalf("readLabel(%s): %v", target.Path, err)
		}
		if info.SID != IntegrityMedium.sid() {
			t.Fatalf("%s label = %q, want %q", target.Path, orNone(info.SID), IntegrityMedium.sid())
		}
		dacl, err := readDACL(target.Path)
		if err != nil {
			t.Fatalf("readDACL(%s): %v", target.Path, err)
		}
		if grantPresent(dacl, sid) {
			t.Fatalf("%s still carries the capability ACE", target.Path)
		}
		if worldDenyPresent(dacl) {
			t.Fatalf("%s still carries the Everyone delete-child deny", target.Path)
		}
	}

	// Both the cleaned entry and the missing path are gone from the cache.
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var fileContents sidCacheFile
	if err := json.Unmarshal(raw, &fileContents); err != nil {
		t.Fatalf("cache is not valid JSON after restore: %v\n%s", err, raw)
	}
	if len(fileContents.SIDs) != 0 {
		t.Fatalf("cache still holds %d entries after restore:\n%s", len(fileContents.SIDs), raw)
	}
}

// TestRestoreSIDCacheDropsStaleEntry covers the state a partial restore leaves
// behind: the cache still names the path, but its ACEs are already gone.
func TestRestoreSIDCacheDropsStaleEntry(t *testing.T) {
	dir := t.TempDir()
	canonical, err := canonicalPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	sidStr := deriveCapabilitySID(workspaceSIDSalt, canonical)
	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	writeRestoreCache(t, cachePath, map[string]string{cacheKey(canonical): sidStr})

	stats, err := restoreSIDCache(cachePath, nil)
	if err != nil {
		t.Fatalf("restoreSIDCache: %v", err)
	}
	if stats.cleaned != 1 || stats.remaining != 0 {
		t.Fatalf("stats = %+v, want the stale entry cleaned and dropped", stats)
	}
	cache, err := openSIDCache(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("stale entry survived: %#v", cache.entries)
	}
}

// TestRevokingParentDoesNotRemoveStampedChildAce documents why -restore walks
// descendants: older sbxshell versions stamped children that already existed
// with explicit (non-inherited) ACEs, and a parent-only DACL change does not
// touch those. Current provisioning relies on inheritance, but those legacy
// trees are still on disk and their caches still name the root SID.
func TestRevokingParentDoesNotRemoveStampedChildAce(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalPath(root)
	if err != nil {
		t.Fatal(err)
	}
	sidStr := deriveCapabilitySID(workspaceSIDSalt, canonical)
	sid, err := windows.StringToSid(sidStr)
	if err != nil {
		t.Fatal(err)
	}

	// Reproduce the previous version's on-disk state: grant the parent, then
	// stamp the child with its own explicit ACE the way the old provisioning
	// tree sweep did.
	grantCapability(t, root, true, sid)
	grantCapability(t, child, true, sid)

	// Revoke the parent only, as a non-walking restore would.
	if _, err := applyObjectEdit(objectEdit{
		Path: root, IsDir: true, Label: IntegrityMedium, Revoke: sid,
	}); err != nil {
		t.Fatalf("revoke parent: %v", err)
	}
	dacl, err := readDACL(child)
	if err != nil {
		t.Fatal(err)
	}
	if !grantPresent(dacl, sid) {
		t.Fatal("the child's explicit ACE disappeared with the parent's; the restore walk may no longer be needed")
	}
}

// TestRestoreSubactionNeedsNoExecOrPath pins -restore as its own action: it
// cleans the cache without loading a config, resolving a sandbox path or
// launching anything.
func TestRestoreSubactionNeedsNoExecOrPath(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalPath(box)
	if err != nil {
		t.Fatal(err)
	}
	sidStr := deriveCapabilitySID(workspaceSIDSalt, canonical)
	sid, err := windows.StringToSid(sidStr)
	if err != nil {
		t.Fatal(err)
	}
	grantCapability(t, box, true, sid)

	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	writeRestoreCache(t, cachePath, map[string]string{cacheKey(canonical): sidStr})

	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-restore", cachePath}, &stdout, &stderr); code != 0 {
		t.Fatalf("-restore exit = %d, want 0\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "sbxshell: restore:") {
		t.Fatalf("-restore did not report what it did:\n%s", stderr.String())
	}
	dacl, err := readDACL(box)
	if err != nil {
		t.Fatal(err)
	}
	if grantPresent(dacl, sid) {
		t.Fatal("the capability ACE survived -restore")
	}
	if info, err := readLabel(box); err != nil || info.SID != IntegrityMedium.sid() {
		t.Fatalf("label after -restore = %q (%v), want %q", orNone(info.SID), err, IntegrityMedium.sid())
	}
}

func TestRestoreSubactionErrors(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{
			name:     "missing JSON file",
			args:     []string{"-restore", filepath.Join(t.TempDir(), "nope.json")},
			wantCode: 1,
			wantErr:  "restore SID cache",
		},
		{
			name:     "empty value",
			args:     []string{"-restore", ""},
			wantCode: 2,
			wantErr:  "needs a JSON file path",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := realMain(tc.args, &stdout, &stderr); code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d\n%s", code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr does not mention %q:\n%s", tc.wantErr, stderr.String())
			}
		})
	}

	// A malformed cache is fatal and is not rewritten.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-restore", bad}, &stdout, &stderr); code != 1 {
		t.Fatalf("malformed cache exit = %d, want 1\n%s", code, stderr.String())
	}
	if raw, err := os.ReadFile(bad); err != nil || string(raw) != "{not json" {
		t.Fatalf("malformed cache was modified: %q (%v)", raw, err)
	}
}
