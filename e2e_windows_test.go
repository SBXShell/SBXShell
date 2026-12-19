//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The end-to-end checks need to write integrity labels, which a Low-integrity
// token cannot do. Run them from a normal (unconfined) shell:
//
//	$env:SBXSHELL_E2E = "1"; go test -run TestE2E -v .
func e2eGuard(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("end-to-end checks are skipped with -short")
	}
	if os.Getenv("SBXSHELL_E2E") == "" {
		t.Skip("set SBXSHELL_E2E=1 and run unconfined: labeling needs a medium-integrity token")
	}
}

func buildSbxshell(t *testing.T) string {
	t.Helper()
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go.exe")
	if _, err := os.Stat(goTool); err != nil {
		p, lookErr := exec.LookPath("go")
		if lookErr != nil {
			t.Fatalf("cannot find go: %v", err)
		}
		goTool = p
	}
	exe := filepath.Join(t.TempDir(), "sbxshell.exe")
	cmd := exec.Command(goTool, "build", "-o", exe, ".")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sbxshell: %v\n%s", err, out)
	}
	return exe
}

type runResult struct {
	output string
	code   int
}

func runSbx(t *testing.T, exe string, args ...string) runResult {
	t.Helper()
	cmd := exec.Command(exe, args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return runResult{output: string(out)}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return runResult{output: string(out), code: exitErr.ExitCode()}
	}
	t.Fatalf("run sbxshell %v: %v", args, err)
	return runResult{}
}

// lastNonEmptyLine returns the child's final line of output. Assertions use it
// because the summary echoes the command line, marker words included.
func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}

func TestE2ELowIntegrityConfinesWrites(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := filepath.Join(t.TempDir(), "box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")

	// 1. A write inside the sandbox path must succeed.
	res := runSbx(t, exe, "-path", box, "-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c echo hi > inside.txt`)
	if res.code != 0 {
		t.Fatalf("write inside the sandbox failed (exit %d):\n%s", res.code, res.output)
	}
	data, err := os.ReadFile(filepath.Join(box, "inside.txt"))
	if err != nil {
		t.Fatalf("inside.txt was not created: %v\n%s", err, res.output)
	}
	if !strings.Contains(string(data), "hi") {
		t.Fatalf("inside.txt = %q", data)
	}

	// 2. The label must really be Low, verified through the same API the tool uses.
	info, err := readLabel(box)
	if err != nil {
		t.Fatalf("readLabel: %v", err)
	}
	if info.SID != IntegrityLow.sid() {
		t.Fatalf("box label = %q, want %q", orNone(info.SID), IntegrityLow.sid())
	}
	if info.Flags&(objectInheritAce|containerInheritAce) != objectInheritAce|containerInheritAce {
		t.Fatalf("box label flags = 0x%x, want inheritable", info.Flags)
	}

	// 3. A write outside must be denied by no-write-up.
	res = runSbx(t, exe, "-path", box, "-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c echo x > "`+outside+`"`)
	if _, statErr := os.Stat(outside); statErr == nil {
		t.Fatalf("a write outside the sandbox succeeded:\n%s", res.output)
	}

	// 4. Reading outside must still work: only writes are confined.
	res = runSbx(t, exe, "-path", box, "-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c type C:\Windows\win.ini`)
	if res.code != 0 {
		t.Fatalf("reading outside the sandbox failed (exit %d):\n%s", res.code, res.output)
	}
	if !strings.Contains(strings.ToLower(res.output), "[fonts]") {
		t.Fatalf("unexpected output reading win.ini:\n%s", res.output)
	}
}

func TestE2ELowIntegrityFileTarget(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	file := filepath.Join(t.TempDir(), "target.txt")
	if err := os.WriteFile(file, []byte("start\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := runSbx(t, exe, "-path", file, "-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c echo more >> "`+file+`"`)
	if res.code != 0 {
		t.Fatalf("appending to a sandboxed file failed (exit %d):\n%s", res.code, res.output)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "more") {
		t.Fatalf("file = %q", data)
	}
	if info, err := readLabel(file); err != nil || info.SID != IntegrityLow.sid() {
		t.Fatalf("file label = %q (err %v), want %q", info.SID, err, IntegrityLow.sid())
	}
}

func TestE2ELowIntegrityInheritsToExistingChildren(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := filepath.Join(t.TempDir(), "box")
	sub := filepath.Join(box, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(sub, "existing.txt")
	if err := os.WriteFile(existing, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")

	// No -recursive: the root write alone must reach the pre-existing tree
	// through Windows' automatic inheritance.
	res := runSbx(t, exe, "-path", box, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low",
		"-exec", "cmd.exe", "-args", `/c echo new > sub\created.txt`)
	if res.code != 0 {
		t.Fatalf("run failed (exit %d):\n%s", res.code, res.output)
	}
	if _, err := os.Stat(filepath.Join(sub, "created.txt")); err != nil {
		t.Fatalf("the child could not write into the pre-existing subdirectory: %v\n%s", err, res.output)
	}
	sid, _ := testCapabilitySID(t, box)
	for _, p := range []string{sub, existing} {
		info, err := readLabel(p)
		if err != nil {
			t.Fatalf("readLabel(%s): %v", p, err)
		}
		if info.SID != IntegrityLow.sid() {
			t.Fatalf("%s label = %q, want %q", p, orNone(info.SID), IntegrityLow.sid())
		}
		kinds := capabilityACEs(t, p, sid)
		if kinds.explicitAllow != 0 || kinds.explicitDeny != 0 {
			t.Fatalf("%s was stamped explicitly instead of inheriting: %+v", p, kinds)
		}
		if kinds.inheritedAllow == 0 {
			t.Fatalf("%s did not inherit the capability allow ACE: %+v", p, kinds)
		}
	}

	// -recursive is a repair rewrite of the root now. It must force a write
	// without turning the children into explicit copies.
	res = runSbx(t, exe, "-path", box, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-recursive",
		"-exec", "cmd.exe", "-args", "/c exit 0")
	if res.code != 0 {
		t.Fatalf("recursive run failed (exit %d):\n%s", res.code, res.output)
	}
	if !strings.Contains(res.output, "relabeled low via native API") {
		t.Fatalf("-recursive did not rewrite the root:\n%s", res.output)
	}
	for _, p := range []string{sub, existing} {
		kinds := capabilityACEs(t, p, sid)
		if kinds.explicitAllow != 0 || kinds.explicitDeny != 0 {
			t.Fatalf("-recursive stamped %s explicitly: %+v", p, kinds)
		}
	}
}

func TestE2EPrivateTempDir(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := t.TempDir()

	res := runSbx(t, exe, "-path", box, "-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c echo %TEMP% > temp.txt & echo probe > "%TEMP%\probe.txt"`)
	if res.code != 0 {
		t.Fatalf("temp run failed (exit %d):\n%s", res.code, res.output)
	}
	data, err := os.ReadFile(filepath.Join(box, "temp.txt"))
	if err != nil {
		t.Fatalf("temp.txt: %v\n%s", err, res.output)
	}
	childTemp := strings.TrimSpace(string(data))
	if !strings.Contains(childTemp, "sbxshell-") {
		t.Fatalf("the child did not get a private temp dir: %q", childTemp)
	}
	// The child could write there, and the generated directory is removed once
	// sbxshell exits.
	if _, err := os.Stat(childTemp); !os.IsNotExist(err) {
		t.Fatalf("generated temp dir %q still exists after exit (err=%v)", childTemp, err)
	}
}

func TestE2EDefaultMediumHasNoBarrier(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")

	// Medium is the default: the token is restricted, but there is no MIC
	// barrier, so a write outside the given path still succeeds.
	res := runSbx(t, exe, "-path", box, "-exec", "cmd.exe",
		"-args", `/c echo x > "`+outside+`"`)
	if res.code != 0 {
		t.Fatalf("medium child could not write outside (exit %d):\n%s", res.code, res.output)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside.txt was not created: %v", err)
	}
	if info, err := readLabel(box); err != nil {
		t.Fatalf("readLabel: %v", err)
	} else if info.SID != "" {
		t.Fatalf("medium must not relabel the box, but it is %q", info.SID)
	}
}

// TestE2EIntegrityIsOnlyTheProcess pins the division of labour: -integrity
// changes the child's level and nothing else. The child really is Low (checked
// through whoami, which reports the SID and is locale independent) and cannot
// write to the untouched box, whose label is still Medium.
func TestE2EIntegrityIsOnlyTheProcess(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := t.TempDir()

	res := runSbx(t, exe, "-path", box, "-integrity", "low", "-exec", "cmd.exe",
		"-args", `/c whoami /groups | findstr /c:"S-1-16-4096"`)
	if res.code != 0 {
		t.Fatalf("the child is not running at low integrity (exit %d):\n%s", res.code, res.output)
	}
	if !strings.Contains(res.output, IntegrityLow.sid()) {
		t.Fatalf("whoami did not report a low mandatory label:\n%s", res.output)
	}

	if info, err := readLabel(box); err != nil {
		t.Fatalf("readLabel: %v", err)
	} else if info.SID != "" {
		t.Fatalf("-integrity must not relabel the path, but the box is %q", info.SID)
	}

	// And because the box is untouched and Medium, the low child cannot write
	// there: that is what -label is for.
	res = runSbx(t, exe, "-path", box, "-integrity", "low", "-exec", "cmd.exe",
		"-args", `/c echo x > nope.txt`)
	if _, err := os.Stat(filepath.Join(box, "nope.txt")); err == nil {
		t.Fatalf("a low child wrote into an unlabeled (medium) directory:\n%s", res.output)
	}
}

func TestE2ERelabelMediumUndoesLow(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := filepath.Join(t.TempDir(), "box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}

	if res := runSbx(t, exe, "-path", box, "-label", "low", "-exec", "cmd.exe",
		"-args", "/c exit 0"); res.code != 0 {
		t.Fatalf("labeling failed (exit %d):\n%s", res.code, res.output)
	}
	if info, _ := readLabel(box); info.SID != IntegrityLow.sid() {
		t.Fatalf("box label = %q, want low", orNone(info.SID))
	}

	// -label medium restores the default label, which is how a low label is undone.
	if res := runSbx(t, exe, "-path", box, "-label", "medium", "-exec", "cmd.exe",
		"-args", "/c exit 0"); res.code != 0 {
		t.Fatalf("unlabeling failed (exit %d):\n%s", res.code, res.output)
	}
	if info, err := readLabel(box); err != nil {
		t.Fatalf("readLabel: %v", err)
	} else if info.SID != IntegrityMedium.sid() {
		t.Fatalf("box label = %q, want %q", orNone(info.SID), IntegrityMedium.sid())
	}
	// A medium-integrity child can write there again.
	if res := runSbx(t, exe, "-path", box, "-exec", "cmd.exe",
		"-args", `/c echo back > again.txt`); res.code != 0 {
		t.Fatalf("write after unlabeling failed (exit %d):\n%s", res.code, res.output)
	}
}

func TestE2EExitCodePropagates(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := t.TempDir()

	res := runSbx(t, exe, "-path", box, "-exec", "cmd.exe", "-args", "/c exit 42")
	if res.code != 42 {
		t.Fatalf("exit code = %d, want 42\n%s", res.code, res.output)
	}
}

func TestE2EConfigFile(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	body := fmt.Sprintf(
		`{"exec":"cmd.exe","args":["/c","echo","from config"],"paths":[%q],"integrity":"low","label":{"level":"low"}}`,
		box,
	)
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	res := runSbx(t, exe, "-config", cfgPath)
	if res.code != 0 {
		t.Fatalf("config run failed (exit %d):\n%s", res.code, res.output)
	}
	if !strings.Contains(res.output, "from config") {
		t.Fatalf("child stdout was not relayed:\n%s", res.output)
	}
	if !strings.Contains(res.output, "relabeled low") {
		t.Fatalf("the config file's label level was not applied:\n%s", res.output)
	}
}

func TestE2ESiblingSandboxesCannotWriteEachOther(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	parent := t.TempDir()
	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")
	a := filepath.Join(parent, "a")
	b := filepath.Join(parent, "b")
	for _, dir := range []string{a, b} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Provision b so it is Low and carries b's own capability allowlist.
	if res := runSbx(t, exe, "-path", b, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe", "-args", "/c exit 0"); res.code != 0 {
		t.Fatalf("provisioning b failed (exit %d):\n%s", res.code, res.output)
	}

	// A sandbox holding only a's identity must not be able to create in b, even
	// though both are Low. This is the whole point of the allowlist: the label
	// alone would happily let a Low process write to another Low directory.
	target := filepath.Join(b, "pwn.txt")
	res := runSbx(t, exe, "-path", a, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c (echo x > "`+target+`") & (if exist "`+target+`" (echo WRITTEN) else (echo BLOCKED))`)
	if lastNonEmptyLine(res.output) == "WRITTEN" {
		t.Fatalf("a sibling sandbox wrote into another sandbox:\n%s", res.output)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatalf("pwn.txt exists: a sibling sandbox wrote into another sandbox")
	}

	// Deleting through the parent's FILE_DELETE_CHILD must be denied as well.
	victim := filepath.Join(b, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	res = runSbx(t, exe, "-path", b, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe", "-args", "/c exit 0")
	if res.code != 0 {
		t.Fatalf("provisioning b again failed:\n%s", res.output)
	}
	res = runSbx(t, exe, "-path", a, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c (del /f /q "`+victim+`") & (if exist "`+victim+`" (echo KEPT) else (echo REMOVED))`)
	if lastNonEmptyLine(res.output) == "REMOVED" {
		t.Fatalf("a sibling sandbox deleted a file in another sandbox:\n%s", res.output)
	}

	// b's own sandbox must still be able to write in b.
	res = runSbx(t, exe, "-path", b, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe", "-args", `/c echo own > own.txt`)
	if res.code != 0 {
		t.Fatalf("owning sandbox could not write in its own path (exit %d):\n%s", res.code, res.output)
	}
	if _, err := os.Stat(filepath.Join(b, "own.txt")); err != nil {
		t.Fatalf("own.txt was not created: %v", err)
	}
}

func TestE2EWorkspaceRootCannotBeDeleted(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := filepath.Join(t.TempDir(), "box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(box, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The capability ACE grants FILE_DELETE_CHILD on the root's children, so a
	// recursive delete gets everything inside; the root itself is protected by a
	// non-inheritable DENY, which keeps the sandbox from deleting its own grant.
	res := runSbx(t, exe, "-path", box, "-sidcache", filepath.Join(t.TempDir(), "c.json"),
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe",
		"-args", `/c (rmdir /s /q "`+box+`") & (if exist "`+box+`" (echo KEPT) else (echo GONE))`)
	if lastNonEmptyLine(res.output) == "GONE" {
		t.Fatalf("the sandbox deleted its own root:\n%s", res.output)
	}
	if _, err := os.Stat(box); err != nil {
		t.Fatalf("workspace root disappeared: %v", err)
	}
}

func TestE2ECapabilityIdentityIsStable(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := filepath.Join(t.TempDir(), "box")
	if err := os.MkdirAll(box, 0o755); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")

	run := func(path string) {
		t.Helper()
		if res := runSbx(t, exe, "-path", path, "-sidcache", cachePath,
			"-integrity", "low", "-label", "low", "-exec", "cmd.exe", "-args", "/c exit 0"); res.code != 0 {
			t.Fatalf("run with -path %q failed (exit %d):\n%s", path, res.code, res.output)
		}
	}

	run(box)
	dacl, err := readDACL(box)
	if err != nil {
		t.Fatal(err)
	}
	aces := aceCount(dacl)

	// Different spellings of the same directory must reuse the cached identity
	// instead of minting a new one and stacking a second allow ACE.
	run(strings.ToUpper(box) + `\`)
	run(strings.ReplaceAll(box, `\`, `\\`))

	dacl, err = readDACL(box)
	if err != nil {
		t.Fatal(err)
	}
	if got := aceCount(dacl); got != aces {
		t.Fatalf("ACE count grew from %d to %d across reruns", aces, got)
	}

	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("cache file: %v", err)
	}
	var file sidCacheFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("cache is not valid JSON: %v", err)
	}
	if len(file.SIDs) != 1 {
		t.Fatalf("cache holds %d entries after three spells of one path, want 1:\n%s", len(file.SIDs), raw)
	}

	// Undo must remove the allowlist again, not just relabel.
	if res := runSbx(t, exe, "-path", box, "-sidcache", cachePath,
		"-label", "medium", "-exec", "cmd.exe", "-args", "/c exit 0"); res.code != 0 {
		t.Fatalf("-label medium failed:\n%s", res.output)
	}
	dacl, err = readDACL(box)
	if err != nil {
		t.Fatal(err)
	}
	if worldDenyPresent(dacl) {
		t.Fatal("the world FILE_DELETE_CHILD deny survived -label medium")
	}
	caps := 0
	if err := forEachACE(dacl, func(aceType, _ uint8, _ uint32, sid *windows.SID) bool {
		if sid != nil && strings.HasPrefix(sid.String(), "S-1-4-") {
			caps++
		}
		return false
	}); err != nil {
		t.Fatal(err)
	}
	if caps != 0 {
		t.Fatalf("%d capability ACE(s) survived -label medium", caps)
	}
	if info, err := readLabel(box); err != nil || info.SID != IntegrityMedium.sid() {
		t.Fatalf("label after undo = %q (%v), want %q", orNone(info.SID), err, IntegrityMedium.sid())
	}
}

// TestE2ERestoreFromSIDCache is the bulk undo: one -restore call cleans every
// grant recorded in a cache file, children included, and empties the cache.
func TestE2ERestoreFromSIDCache(t *testing.T) {
	e2eGuard(t)
	exe := buildSbxshell(t)
	box := filepath.Join(t.TempDir(), "box")
	sub := filepath.Join(box, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(sub, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "SIDCache.json")

	if res := runSbx(t, exe, "-path", box, "-sidcache", cachePath,
		"-integrity", "low", "-label", "low", "-exec", "cmd.exe", "-args", "/c exit 0"); res.code != 0 {
		t.Fatalf("provisioning failed (exit %d):\n%s", res.code, res.output)
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("cache file: %v", err)
	}
	var cacheFile sidCacheFile
	if err := json.Unmarshal(raw, &cacheFile); err != nil {
		t.Fatalf("cache is not valid JSON: %v", err)
	}
	if len(cacheFile.SIDs) != 1 {
		t.Fatalf("cache holds %d entries, want 1:\n%s", len(cacheFile.SIDs), raw)
	}
	var sidStr string
	for _, sddl := range cacheFile.SIDs {
		sidStr = sddl
	}
	sid, err := windows.StringToSid(sidStr)
	if err != nil {
		t.Fatal(err)
	}

	// The current provisioning path writes only the root; the children must
	// already carry the inherited capability ACE and Low label before restore.
	for _, p := range []string{sub, keep} {
		info, err := readLabel(p)
		if err != nil {
			t.Fatalf("readLabel(%s) before restore: %v", p, err)
		}
		if info.SID != IntegrityLow.sid() {
			t.Fatalf("%s label before restore = %q, want %q", p, orNone(info.SID), IntegrityLow.sid())
		}
		kinds := capabilityACEs(t, p, sid)
		if kinds.inheritedAllow == 0 || kinds.explicitAllow != 0 {
			t.Fatalf("%s did not remain inheritance-only before restore: %+v", p, kinds)
		}
	}

	// -restore is a standalone action: no -path, -exec or config file.
	res := runSbx(t, exe, "-restore", cachePath)
	if res.code != 0 {
		t.Fatalf("-restore failed (exit %d):\n%s", res.code, res.output)
	}

	for _, target := range []Target{
		{Path: box, IsDir: true},
		{Path: sub, IsDir: true},
		{Path: keep, IsDir: false},
	} {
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

	raw, err = os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("cache file after restore: %v", err)
	}
	cacheFile = sidCacheFile{}
	if err := json.Unmarshal(raw, &cacheFile); err != nil {
		t.Fatalf("cache is not valid JSON after restore: %v", err)
	}
	if len(cacheFile.SIDs) != 0 {
		t.Fatalf("cache still holds %d entries after restore:\n%s", len(cacheFile.SIDs), raw)
	}

	// Running it again on the now-empty cache is a harmless no-op.
	if res := runSbx(t, exe, "-restore", cachePath); res.code != 0 {
		t.Fatalf("second -restore failed (exit %d):\n%s", res.code, res.output)
	}
}

// TestE2EInfoFlagsLeaveNoTrace runs the printing flags on the real binary and
// then checks the working directory: exit 0, the expected text, and not one file
// created. That last part is the contract — "print and quit without executing
// all the other stuff" — so it is asserted instead of assumed.
func TestE2EInfoFlagsLeaveNoTrace(t *testing.T) {
	exe := buildSbxshell(t)
	dir := t.TempDir()

	run := func(args ...string) (string, int) {
		cmd := exec.Command(exe, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), exitErr.ExitCode()
		}
		t.Fatalf("run %v: %v", args, err)
		return "", -1
	}

	out, code := run("-license")
	if code != 0 {
		t.Fatalf("-license exit = %d, want 0\n%s", code, out)
	}
	for _, want := range []string{"sbxshell ", "Permission is hereby granted", "US$1,000,000", "open a GitHub issue"} {
		if !strings.Contains(out, want) {
			t.Errorf("-license output is missing %q", want)
		}
	}

	out, code = run("-help")
	if code != 0 {
		t.Fatalf("-help exit = %d, want 0\n%s", code, out)
	}
	for _, want := range []string{"usage: sbxshell", "-integrity", "-sidcache", "-license"} {
		if !strings.Contains(out, want) {
			t.Errorf("-help output is missing %q", want)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("an info flag created %s; it must touch nothing", e.Name())
	}
}
