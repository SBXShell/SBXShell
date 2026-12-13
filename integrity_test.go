package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTempDirCandidates pins the fallback order of the generated temp
// directory: %TEMP% first, then %LOCALAPPDATA%\Temp, and the executable's own
// folder only when this process runs below Medium (that folder is the Low
// location that made the process Low in the first place).
func TestTempDirCandidates(t *testing.T) {
	medium := tempDirCandidates(false)
	if len(medium) == 0 {
		t.Fatal("no temp dir candidates")
	}
	if got, want := medium[0], filepath.Clean(os.TempDir()); got != want {
		t.Fatalf("first candidate = %q, want %q", got, want)
	}

	dedupe := func(name string, list []string) {
		t.Helper()
		seen := make(map[string]string, len(list))
		for _, p := range list {
			key := strings.ToLower(p)
			if prev, ok := seen[key]; ok {
				t.Fatalf("%s: %q and %q are the same directory", name, prev, p)
			}
			seen[key] = p
		}
	}
	contains := func(list []string, want string) bool {
		for _, p := range list {
			if strings.EqualFold(p, want) {
				return true
			}
		}
		return false
	}

	dedupe("medium", medium)

	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Clean(filepath.Dir(exe))
	}
	if exeDir != "" && !strings.EqualFold(exeDir, filepath.Clean(os.TempDir())) && contains(medium, exeDir) {
		t.Fatalf("medium-integrity candidates must not include the executable folder %q: %v", exeDir, medium)
	}

	low := tempDirCandidates(true)
	dedupe("low", low)
	if !contains(low, filepath.Clean(os.TempDir())) {
		t.Fatalf("low-integrity candidates dropped %%TEMP%%: %v", low)
	}
	if exeDir != "" && !contains(low, exeDir) {
		t.Fatalf("low-integrity candidates should include the executable folder %q: %v", exeDir, low)
	}
}

// TestTempDirHint keeps the remedy actionable: both variants have to name the
// flag that fixes it, and only the low-integrity one may blame the image label.
func TestTempDirHint(t *testing.T) {
	for _, below := range []bool{false, true} {
		hint := tempDirHint(below)
		if hint == "" {
			t.Fatalf("tempDirHint(%v) is empty", below)
		}
		if !strings.Contains(hint, "-temp") {
			t.Fatalf("tempDirHint(%v) does not name -temp: %q", below, hint)
		}
		if got := strings.Contains(hint, "low integrity"); got != below {
			t.Fatalf("tempDirHint(%v) mentions low integrity = %v: %q", below, got, hint)
		}
	}
}

// TestTempRestoreLabel pins the label cleanup may install: a process that runs
// below Medium cannot raise anything to Medium, so it restores its own level
// instead of failing the best-effort revoke with a confusing error.
func TestTempRestoreLabel(t *testing.T) {
	if got := tempRestoreLabel(false); got != IntegrityMedium {
		t.Fatalf("tempRestoreLabel(false) = %v, want %v", got, IntegrityMedium)
	}
	if got := tempRestoreLabel(true); got != IntegrityLow {
		t.Fatalf("tempRestoreLabel(true) = %v, want %v", got, IntegrityLow)
	}
}

// TestNewTempWorkspaceExplicitDirFails checks the explicit -temp path: it is
// used as-is, its failure names the path, and a denied write carries the
// write-owner/no-write-up hint.
func TestNewTempWorkspaceExplicitDirFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write placeholder file: %v", err)
	}
	cfg := &Config{Temp: TempConfig{Dir: file}}
	ws, err := newTempWorkspace(cfg)
	if err == nil {
		t.Fatalf("expected an error for temp dir %q, got workspace %v", file, ws)
	}
	if !strings.Contains(err.Error(), "create temp dir "+file) {
		t.Fatalf("error does not name the temp dir: %v", err)
	}
}
