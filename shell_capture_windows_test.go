package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func newCaptureRunForTest(t *testing.T) *shellCaptureRun {
	t.Helper()
	dir := t.TempDir()
	return &shellCaptureRun{
		dir:           dir,
		requestedPath: filepath.Join(dir, "capture.json"),
	}
}

func TestShellCaptureReportFiltersAndSorts(t *testing.T) {
	run := newCaptureRunForTest(t)
	verbosePath := shellCaptureVerboseSibling(run.requestedPath)
	etlPath := filepath.Join(run.dir, "capture.etl")
	if err := os.WriteFile(etlPath, []byte("etl"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, run.requestedPath, map[string]any{
		"denials": []map[string]any{
			{"resource": `C:\box\a.txt`, "resourceType": "file", "accessType": "write"},
			{"resource": `C:\box\a.txt`, "resourceType": "file", "accessType": "write"},
			{"resource": "example.com:443", "resourceType": "network", "accessType": "connect"},
			{"resource": "capability:net", "resourceType": "capability", "accessType": "execute"},
			{"resource": "Handles", "resourceType": "ui", "accessType": "read"},
			{"resource": `\REGISTRY\...\Console`, "resourceType": "other", "accessType": "read"},
		},
		"summary": map[string]any{"exitCode": 1, "totalDenials": 6, "deniedResourcesTruncated": false},
	})
	writeJSON(t, verbosePath, map[string]any{
		"version": 6,
		"signatures": []map[string]any{
			{
				"signature": map[string]any{
					"reason":       "unsupportedObjectType",
					"resourceType": "other",
					"accessType":   "unknown",
					"properties":   [][]string{{"ObjectName", `\BaseNamedObjects\foo`}, {"ObjectType", "Directory"}},
				},
				"count": 2,
			},
			{
				"signature": map[string]any{
					"reason":       "notActionable",
					"resourceType": "network",
					"accessType":   "connect",
					"properties":   [][]string{{"resource", "ignored"}},
				},
				"count": 9,
			},
		},
		"summary": map[string]any{"totalOccurrences": 3},
	})
	meta := &mxcExitMetadata{
		Read:         true,
		OutputJSON:   mustJSON(t, map[string]any{"captureDenials": map[string]any{"outputPath": run.requestedPath, "exitCode": 1, "totalDenials": 6, "etlPath": etlPath}}),
		WarningsJSON: `["warn1","warn1","warn2"]`,
	}
	var stderr bytes.Buffer
	run.Finish(&stderr, meta, 1, true)
	report := stderr.String()

	for _, want := range []string{
		"recorded denials (MXC captureDenials block mode; recorded access checks, not proof that they caused exit code 1):",
		`[file write] C:\box\a.txt`,
		`[network connect] example.com:443`,
		`[capability execute] capability:net`,
		`[unsupported object Directory] \BaseNamedObjects\foo (recorded 2 times)`,
		`sbxshell: MXC warning: warn1`,
		`sbxshell: MXC warning: warn2`,
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
	for _, unwanted := range []string{"[ui ", "[other ", "Handles", `\REGISTRY\`, "notActionable", "ignored"} {
		if strings.Contains(report, unwanted) {
			t.Errorf("report contains noise %q:\n%s", unwanted, report)
		}
	}
	if strings.Count(report, "MXC warning: warn1") != 1 {
		t.Errorf("warnings were not deduplicated:\n%s", report)
	}
	fileAt := strings.Index(report, `[file write]`)
	networkAt := strings.Index(report, `[network connect]`)
	capAt := strings.Index(report, `[capability execute]`)
	unsupportedAt := strings.Index(report, `[unsupported object`)
	if !(fileAt >= 0 && fileAt < networkAt && networkAt < capAt && capAt < unsupportedAt) {
		t.Errorf("entries are not ordered actionable first then unsupported:\n%s", report)
	}
	for _, path := range []string{run.requestedPath, verbosePath, etlPath, run.dir} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("capture path %s still exists (err=%v)", path, err)
		}
	}
}

func TestShellCaptureReportSuccessSuppressesNoise(t *testing.T) {
	run := newCaptureRunForTest(t)
	writeJSON(t, run.requestedPath, map[string]any{
		"denials": []map[string]any{
			{"resource": "Handles", "resourceType": "ui", "accessType": "read"},
			{"resource": `\REGISTRY\...\Console`, "resourceType": "other", "accessType": "read"},
		},
		"summary": map[string]any{"exitCode": 0, "totalDenials": 2, "deniedResourcesTruncated": false},
	})
	writeJSON(t, shellCaptureVerboseSibling(run.requestedPath), map[string]any{
		"version": 6,
		"signatures": []map[string]any{{
			"signature": map[string]any{
				"reason":       "unsupportedObjectType",
				"resourceType": "other",
				"properties":   [][]string{{"ObjectName", `\BaseNamedObjects\foo`}, {"ObjectType", "Directory"}},
			},
			"count": 1,
		}},
	})
	meta := &mxcExitMetadata{
		Read:       true,
		OutputJSON: mustJSON(t, map[string]any{"captureDenials": map[string]any{"outputPath": run.requestedPath, "exitCode": 0, "totalDenials": 2}}),
	}
	var stderr bytes.Buffer
	run.Finish(&stderr, meta, 0, false)
	if strings.Contains(stderr.String(), "recorded denials") || strings.Contains(stderr.String(), "unsupported object") {
		t.Fatalf("success produced a noise report:\n%s", stderr.String())
	}
}

func TestShellCaptureReportShowsFileOnSuccessButNotVerbose(t *testing.T) {
	run := newCaptureRunForTest(t)
	writeJSON(t, run.requestedPath, map[string]any{
		"denials": []map[string]any{{"resource": `C:\box\a.txt`, "resourceType": "file", "accessType": "write"}},
		"summary": map[string]any{"exitCode": 0, "totalDenials": 1, "deniedResourcesTruncated": false},
	})
	writeJSON(t, shellCaptureVerboseSibling(run.requestedPath), map[string]any{
		"version": 6,
		"signatures": []map[string]any{{
			"signature": map[string]any{
				"reason":       "unsupportedObjectType",
				"resourceType": "other",
				"properties":   [][]string{{"ObjectName", `\BaseNamedObjects\foo`}, {"ObjectType", "Directory"}},
			},
			"count": 1,
		}},
	})
	meta := &mxcExitMetadata{
		Read:       true,
		OutputJSON: mustJSON(t, map[string]any{"captureDenials": map[string]any{"outputPath": run.requestedPath, "exitCode": 0, "totalDenials": 1}}),
	}
	var stderr bytes.Buffer
	run.Finish(&stderr, meta, 0, false)
	if !strings.Contains(stderr.String(), `[file write] C:\box\a.txt`) {
		t.Fatalf("file denial missing on success:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "unsupported object") {
		t.Fatalf("verbose unsupported object appeared on success:\n%s", stderr.String())
	}
}

func TestShellCaptureReportCapsAndMentionsTruncation(t *testing.T) {
	run := newCaptureRunForTest(t)
	denials := make([]map[string]any, 0, 25)
	for i := 0; i < 25; i++ {
		denials = append(denials, map[string]any{
			"resource":     fmt.Sprintf(`C:\box\file-%02d.txt`, i),
			"resourceType": "file",
			"accessType":   "write",
		})
	}
	writeJSON(t, run.requestedPath, map[string]any{
		"denials": denials,
		"summary": map[string]any{"exitCode": 1, "totalDenials": 25, "deniedResourcesTruncated": true},
	})
	meta := &mxcExitMetadata{
		Read:       true,
		OutputJSON: mustJSON(t, map[string]any{"captureDenials": map[string]any{"outputPath": run.requestedPath, "exitCode": 1, "totalDenials": 25, "deniedResourcesTruncated": true}}),
	}
	var stderr bytes.Buffer
	run.Finish(&stderr, meta, 1, true)
	report := stderr.String()
	if got := strings.Count(report, "  [file write]"); got != shellCaptureReportLimit {
		t.Fatalf("reported %d entries, want %d:\n%s", got, shellCaptureReportLimit, report)
	}
	if !strings.Contains(report, "  ... and 5 more recorded denials") {
		t.Fatalf("missing capped-count line:\n%s", report)
	}
	if !strings.Contains(report, "MXC reported that the recorded denial set was truncated.") {
		t.Fatalf("missing truncation notice:\n%s", report)
	}
}

func TestShellCaptureReportHandlesCaptureErrorAndMetadataFailure(t *testing.T) {
	run := newCaptureRunForTest(t)
	etlPath := filepath.Join(run.dir, "capture.etl")
	if err := os.WriteFile(etlPath, []byte("etl"), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := &mxcExitMetadata{
		Read:       true,
		OutputJSON: mustJSON(t, map[string]any{"captureDenialsError": map[string]any{"message": "capture failed", "etlPath": etlPath}}),
	}
	var stderr bytes.Buffer
	run.Finish(&stderr, meta, 1, true)
	if !strings.Contains(stderr.String(), "capture diagnostics failed: capture failed") {
		t.Fatalf("capture error missing:\n%s", stderr.String())
	}
	if _, err := os.Stat(etlPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("etl file was not removed: %v", err)
	}

	run2 := newCaptureRunForTest(t)
	var stderr2 bytes.Buffer
	run2.Finish(&stderr2, &mxcExitMetadata{
		Read:        true,
		OutputErr:   errors.New("no output metadata"),
		WarningsErr: errors.New("no warnings"),
	}, 1, true)
	if !strings.Contains(stderr2.String(), "MXC output metadata unavailable") || !strings.Contains(stderr2.String(), "MXC warnings unavailable") {
		t.Fatalf("metadata errors missing:\n%s", stderr2.String())
	}
	if _, err := os.Stat(run2.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("capture temp dir was not removed: %v", err)
	}
}

func TestShellCapturePaths(t *testing.T) {
	if got := shellCaptureVerboseSibling(`C:\a\capture.json`); got != `C:\a\capture.verbose.json` {
		t.Fatalf("verbose sibling = %q", got)
	}
	if got := shellCaptureVerboseSibling(`C:\a\CAPTURE.JSON`); got != `C:\a\CAPTURE.verbose.json` {
		t.Fatalf("verbose sibling uppercase = %q", got)
	}
	if got := shellCaptureVerboseSibling(`C:\a\capture`); got != `C:\a\capture.verbose.json` {
		t.Fatalf("verbose sibling non-json = %q", got)
	}
	for _, path := range []string{"", "relative", `C:\a\..\b`} {
		if shellCapturePathOK(path) {
			t.Errorf("shellCapturePathOK(%q) = true", path)
		}
	}
	for _, path := range []string{`C:\a\capture.json`, `\\server\share\a`} {
		if !shellCapturePathOK(path) {
			t.Errorf("shellCapturePathOK(%q) = false", path)
		}
	}
}

func TestSupportsCaptureMetadata(t *testing.T) {
	all := map[string]uintptr{}
	for _, name := range mxcOptionalExports {
		all[name] = 1
	}
	if !(&mxcLibrary{procs: all}).SupportsCaptureMetadata() {
		t.Fatal("all capture exports should be supported")
	}
	for _, name := range mxcOptionalExports {
		partial := make(map[string]uintptr, len(all))
		for key, value := range all {
			partial[key] = value
		}
		delete(partial, name)
		if (&mxcLibrary{procs: partial}).SupportsCaptureMetadata() {
			t.Errorf("missing %s was accepted", name)
		}
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(data)
}
