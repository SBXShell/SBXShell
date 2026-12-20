//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The MXC checks need a real mxc_ffi.dll and a host that supports the
// ProcessContainer backend. Point SBXSHELL_MXC_DIR at a directory holding the
// 1.3.0 DLL:
//
//	$env:SBXSHELL_MXC_DIR = "C:\path\to\mxc-1.3.0\x64"
//	go test -run TestMXCE2E -v .
//
// The DLL is copied next to the freshly built sbxshell in a throwaway
// directory. No MXC binary is stored in the repository.
func mxcE2EGuard(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("MXC end-to-end checks are skipped with -short")
	}
	dir := os.Getenv("SBXSHELL_MXC_DIR")
	if dir == "" {
		t.Skip("set SBXSHELL_MXC_DIR to the directory containing mxc_ffi.dll 1.3.0")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("resolve SBXSHELL_MXC_DIR %q: %v", dir, err)
	}
	if info, err := os.Stat(filepath.Join(abs, mxcDLLName)); err != nil || info.IsDir() {
		t.Fatalf("SBXSHELL_MXC_DIR=%q does not contain %s", abs, mxcDLLName)
	}
	return abs
}

func ensureMXCRequiredEnv(t *testing.T) {
	t.Helper()
	if os.Getenv("SystemRoot") == "" {
		t.Setenv("SYSTEMROOT", `C:\Windows`)
	}
	if os.Getenv("LOCALAPPDATA") == "" {
		t.Setenv("LOCALAPPDATA", t.TempDir())
	}
}

// mxcE2EExe builds sbxshell in a throwaway directory and puts the supplied
// mxc_ffi.dll beside it, which is the normal app-local arrangement.
func mxcE2EExe(t *testing.T) (exe, mxcDir string) {
	t.Helper()
	ensureMXCRequiredEnv(t)
	mxcDir = mxcE2EGuard(t)
	exe = buildSbxshell(t)
	copyFile(t, filepath.Join(mxcDir, mxcDLLName), filepath.Join(filepath.Dir(exe), mxcDLLName))
	return exe, mxcDir
}

func mxcE2EExeWithoutDLL(t *testing.T) string {
	t.Helper()
	ensureMXCRequiredEnv(t)
	_ = mxcE2EGuard(t)
	return buildSbxshell(t)
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func goToolForTest(t *testing.T) string {
	t.Helper()
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go.exe")
	if _, err := os.Stat(goTool); err == nil {
		return goTool
	}
	p, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("cannot find go: %v", err)
	}
	return p
}

// mxcProbeSource is a small, self-contained child used by the MXC checks. It is
// built at test time and copied into a granted folder; it is not shipped.
const mxcProbeSource = `package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: mxcprobe <args|echo|flood|sleep|tree|connect> ...")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "args":
		for _, arg := range os.Args[2:] {
			fmt.Printf("<%s>\n", arg)
		}
	case "echo":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
			os.Exit(2)
		}
		if _, err := os.Stdout.Write(data); err != nil {
			os.Exit(2)
		}
		if _, err := os.Stderr.Write(data); err != nil {
			os.Exit(2)
		}
		if _, err := io.WriteString(os.Stdout, "\nSTDIN_EOF\n"); err != nil {
			os.Exit(2)
		}
		if _, err := io.WriteString(os.Stderr, "\nSTDIN_EOF\n"); err != nil {
			os.Exit(2)
		}
		code := 0
		if len(os.Args) > 2 {
			code, _ = strconv.Atoi(os.Args[2])
		}
		os.Exit(code)
	case "flood":
		n := 1048576
		if len(os.Args) > 2 {
			n, _ = strconv.Atoi(os.Args[2])
		}
		if n < 0 {
			n = 0
		}
		out := make([]byte, n)
		for i := range out {
			out[i] = 'A'
		}
		if _, err := os.Stdout.Write(out); err != nil {
			fmt.Fprintf(os.Stderr, "stdout: %v\n", err)
			os.Exit(2)
		}
		for i := range out {
			out[i] = 'B'
		}
		if _, err := os.Stderr.Write(out); err != nil {
			fmt.Fprintf(os.Stderr, "stderr: %v\n", err)
			os.Exit(2)
		}
	case "sleep":
		seconds := 60
		if len(os.Args) > 2 {
			seconds, _ = strconv.Atoi(os.Args[2])
		}
		if len(os.Args) > 3 {
			if err := os.WriteFile(os.Args[3], []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "write pid: %v\n", err)
				os.Exit(2)
			}
		}
		time.Sleep(time.Duration(seconds) * time.Second)
	case "tree":
		seconds := 60
		if len(os.Args) > 2 {
			seconds, _ = strconv.Atoi(os.Args[2])
		}
		if len(os.Args) < 5 {
			fmt.Fprintln(os.Stderr, "tree needs <seconds> <parent-pid-file> <child-pid-file>")
			os.Exit(2)
		}
		if err := os.WriteFile(os.Args[3], []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write parent pid: %v\n", err)
			os.Exit(2)
		}
		child := exec.Command(os.Args[0], "sleep", strconv.Itoa(seconds+10))
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "start child: %v\n", err)
			os.Exit(2)
		}
		if err := os.WriteFile(os.Args[4], []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write child pid: %v\n", err)
			os.Exit(2)
		}
		_ = child.Wait()
	case "connect":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "connect needs a port")
			os.Exit(2)
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+os.Args[2], 5*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "dial loopback: %v\n", err)
			os.Exit(2)
		}
		if _, err := io.WriteString(conn, "mxc-loopback\n"); err != nil {
			fmt.Fprintf(os.Stderr, "write loopback: %v\n", err)
			_ = conn.Close()
			os.Exit(2)
		}
		_ = conn.Close()
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q\n", os.Args[1])
		os.Exit(2)
	}
}
`

func buildMXCProbeHelper(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module mxcprobe\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mxcProbeSource), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "mxcprobe.exe")
	cmd := exec.Command(goToolForTest(t), "build", "-o", exe, ".")
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build mxcprobe helper: %v\n%s", err, out)
	}
	return exe
}

func runSbxStreams(t *testing.T, exe string, stdin io.Reader, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdin = stdin
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("sbxshell %v timed out: %v\nstdout:\n%s\nstderr:\n%s", args, ctx.Err(), outBuf.String(), errBuf.String())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run sbxshell %v: %v", args, err)
		}
		code = exitErr.ExitCode()
	}
	return outBuf.String(), errBuf.String(), code
}

func labelSignature(t *testing.T, path string) string {
	t.Helper()
	info, err := readLabel(path)
	if err != nil {
		t.Fatalf("readLabel(%s): %v", path, err)
	}
	return fmt.Sprintf("%s/%d", info.SID, info.Flags)
}

func daclSignature(t *testing.T, path string) string {
	t.Helper()
	dacl, err := readDACL(path)
	if err != nil {
		t.Fatalf("readDACL(%s): %v", path, err)
	}
	if dacl == nil {
		return "<nil>"
	}
	var b strings.Builder
	err = forEachACE(dacl, func(aceType, aceFlags uint8, mask uint32, sid *windows.SID) bool {
		sidText := "<nil>"
		if sid != nil {
			sidText = sid.String()
		}
		fmt.Fprintf(&b, "%d:%d:%d:%s;", aceType, aceFlags, mask, sidText)
		return true
	})
	if err != nil {
		t.Fatalf("forEachACE(%s): %v", path, err)
	}
	return b.String()
}

func assertNoACLState(t *testing.T, work, tempBase string) {
	t.Helper()
	if entries, err := os.ReadDir(work); err != nil {
		t.Fatalf("read working directory %s: %v", work, err)
	} else if len(entries) != 0 {
		t.Fatalf("MXC mode wrote ACL/cache state into the working directory: %v", entryNames(entries))
	}
	if entries, err := os.ReadDir(tempBase); err != nil {
		t.Fatalf("read temp directory %s: %v", tempBase, err)
	} else {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "sbxshell-") {
				t.Fatalf("MXC mode created an sbxshell temp workspace %q", entry.Name())
			}
		}
	}
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestMXCE2EBasicContainment(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	ro := t.TempDir()
	outside := t.TempDir()
	work := t.TempDir()
	tempBase := t.TempDir()
	t.Setenv("TEMP", tempBase)
	t.Setenv("TMP", tempBase)

	roFile := filepath.Join(ro, "inside.txt")
	if err := os.WriteFile(roFile, []byte("RO_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}

	beforeBoxLabel := labelSignature(t, box)
	beforeBoxDACL := daclSignature(t, box)
	beforeROLabel := labelSignature(t, ro)
	beforeRODACL := daclSignature(t, ro)
	t.Chdir(work)

	run := func(args ...string) (string, string, int) {
		return runSbxStreams(t, exe, nil, args...)
	}

	// Write inside the read-write grant.
	stdout, stderr, code := run("-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c echo hi > inside.txt`)
	if code != 0 {
		t.Fatalf("write inside the MXC grant failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	data, err := os.ReadFile(filepath.Join(box, "inside.txt"))
	if err != nil {
		t.Fatalf("inside.txt was not created: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if !strings.Contains(string(data), "hi") {
		t.Fatalf("inside.txt = %q, want hi", data)
	}

	// Directory listing inside the read-write grant. MXC separates file
	// content access from directory enumeration, so the request includes the
	// volume root in processContainer.filesystem.enumeratePaths.
	stdout, stderr, code = run("-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c dir /b`)
	if code != 0 {
		t.Fatalf("directory listing inside the MXC grant failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "inside.txt") {
		t.Fatalf("directory listing did not contain inside.txt\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// A listing from a descendant directory also works with the grant root.
	nested := filepath.Join(box, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "deep.txt"), []byte("DEEP"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = run("-mxc", "-path", box, "-cwd", nested, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c dir /b`)
	if code != 0 {
		t.Fatalf("directory listing from a nested MXC cwd failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "deep.txt") {
		t.Fatalf("nested directory listing did not contain deep.txt\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// Write outside the grants.
	outsideWrite := filepath.Join(outside, "created.txt")
	stdout, stderr, code = run("-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c echo x > "`+outsideWrite+`"`)
	if code == 0 {
		t.Fatalf("write outside the MXC grant succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if _, err := os.Stat(outsideWrite); err == nil {
		t.Fatal("a write outside the MXC grant created the file")
	}

	// Read inside the read-only grant.
	stdout, stderr, code = run("-mxc", "-path", box, "-readpath", ro, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c type "`+roFile+`"`)
	if code != 0 {
		t.Fatalf("read inside the MXC read-only grant failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "RO_CONTENT") {
		t.Fatalf("read inside output did not contain RO_CONTENT\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// Directory enumeration of a read-only grant also works with the volume
	// root requested in enumeratePaths.
	stdout, stderr, code = run("-mxc", "-path", box, "-readpath", ro, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c dir /b "`+ro+`"`)
	if code != 0 {
		t.Fatalf("directory listing inside the MXC read-only grant failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "inside.txt") {
		t.Fatalf("read-only directory listing did not contain inside.txt\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// Read outside the grants.
	stdout, stderr, code = run("-mxc", "-path", box, "-readpath", ro, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c type "`+outsideFile+`"`)
	if code == 0 {
		t.Fatalf("read outside the MXC grants succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(stdout, "OUTSIDE_CONTENT") || strings.Contains(stderr, "OUTSIDE_CONTENT") {
		t.Fatalf("read outside leaked OUTSIDE_CONTENT\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// Writing into a read-only grant must be denied.
	stdout, stderr, code = run("-mxc", "-path", box, "-readpath", ro, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c echo x > "`+roFile+`"`)
	if code == 0 {
		t.Fatalf("write into the MXC read-only grant succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if data, err := os.ReadFile(roFile); err != nil || string(data) != "RO_CONTENT" {
		t.Fatalf("read-only grant contents changed: data=%q err=%v", data, err)
	}

	if got := labelSignature(t, box); got != beforeBoxLabel {
		t.Errorf("read-write grant label changed: %q -> %q", beforeBoxLabel, got)
	}
	if got := daclSignature(t, box); got != beforeBoxDACL {
		t.Errorf("read-write grant DACL changed:\nbefore: %s\nafter:  %s", beforeBoxDACL, got)
	}
	if got := labelSignature(t, ro); got != beforeROLabel {
		t.Errorf("read-only grant label changed: %q -> %q", beforeROLabel, got)
	}
	if got := daclSignature(t, ro); got != beforeRODACL {
		t.Errorf("read-only grant DACL changed:\nbefore: %s\nafter:  %s", beforeRODACL, got)
	}
	assertNoACLState(t, work, tempBase)
}

func TestMXCE2EStdinRoundTripAndExitCode(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	helperPath := filepath.Join(box, "mxcprobe.exe")
	copyFile(t, helper, helperPath)

	payload := "MXC_STDIN_PAYLOAD_42\nsecond line without newline"
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(payload),
		"-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", helperPath, "-args", "echo 7")
	if code != 7 {
		t.Fatalf("exit code = %d, want 7\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wantStdout := payload + "\nSTDIN_EOF\n"
	if stdout != wantStdout {
		t.Fatalf("stdout = %q, want %q\nstderr:\n%s", stdout, wantStdout, stderr)
	}
	if !strings.Contains(stderr, payload) {
		t.Fatalf("stderr did not receive the stdin payload\nstderr:\n%s", stderr)
	}
	if !strings.HasSuffix(stderr, "STDIN_EOF\n") {
		t.Fatalf("stderr did not end with the EOF marker\nstderr:\n%s", stderr)
	}
}

func TestMXCE2ELargeOutputAndStreaming(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	helperPath := filepath.Join(box, "mxcprobe.exe")
	copyFile(t, helper, helperPath)

	const size = 1 << 20
	stdout, stderr, code := runSbxStreams(t, exe, nil,
		"-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", helperPath, "-args", fmt.Sprintf("flood %d", size))
	if code != 0 {
		t.Fatalf("large-output run failed (exit %d)\nstderr:\n%s", code, stderr)
	}
	if want := bytes.Repeat([]byte("A"), size); !bytes.Equal([]byte(stdout), want) {
		t.Fatalf("stdout did not carry the %d-byte A payload (got %d bytes)", size, len(stdout))
	}
	if want := bytes.Repeat([]byte("B"), size); !bytes.HasSuffix([]byte(stderr), want) {
		t.Fatalf("stderr did not end with the %d-byte B payload", size)
	}
}

func TestMXCE2EContainerTempAndNoSbxshellTemp(t *testing.T) {
	if os.Getenv("LOCALAPPDATA") == "" {
		t.Skip("LOCALAPPDATA is required to verify the MXC container profile")
	}
	hostLocalAppData := os.Getenv("LOCALAPPDATA")
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	work := t.TempDir()
	tempBase := t.TempDir()
	t.Setenv("TEMP", tempBase)
	t.Setenv("TMP", tempBase)
	t.Chdir(work)

	cmdLine := `/c echo TEMP=%TEMP% & echo TMP=%TMP% & echo LOCALAPPDATA=%LOCALAPPDATA% & echo probe > "%TEMP%\probe.txt" & type "%TEMP%\probe.txt"`
	stdout, stderr, code := runSbxStreams(t, exe, nil,
		"-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", cmdLine)
	if code != 0 {
		t.Fatalf("container temp run failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	var childTEMP, childTMP, childLocalAppData string
	sawProbe := false
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "TEMP="):
			childTEMP = strings.TrimPrefix(line, "TEMP=")
		case strings.HasPrefix(line, "TMP="):
			childTMP = strings.TrimPrefix(line, "TMP=")
		case strings.HasPrefix(line, "LOCALAPPDATA="):
			childLocalAppData = strings.TrimPrefix(line, "LOCALAPPDATA=")
		case line == "probe":
			sawProbe = true
		}
	}
	if childTEMP == "" || childTMP == "" || childLocalAppData == "" || !sawProbe {
		t.Fatalf("container environment output was incomplete\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.EqualFold(childTEMP, tempBase) || strings.EqualFold(childTMP, tempBase) {
		t.Fatalf("child TEMP/TMP was the host value %q (child TEMP=%q TMP=%q)", tempBase, childTEMP, childTMP)
	}
	if strings.EqualFold(childLocalAppData, hostLocalAppData) {
		t.Fatalf("child LOCALAPPDATA was the host value %q", hostLocalAppData)
	}
	lowerLocal := strings.ToLower(childLocalAppData)
	if !strings.HasPrefix(lowerLocal, strings.ToLower(hostLocalAppData)+string(os.PathSeparator)) ||
		!strings.Contains(lowerLocal, `\packages\sandbox.`) {
		t.Fatalf("child LOCALAPPDATA %q is not the MXC container profile", childLocalAppData)
	}
	if !strings.EqualFold(filepath.Dir(childTEMP), childLocalAppData) ||
		!strings.EqualFold(filepath.Base(childTEMP), "Temp") {
		t.Fatalf("child TEMP %q is not under the MXC container profile %q", childTEMP, childLocalAppData)
	}
	assertNoACLState(t, work, tempBase)
}

func TestMXCE2EMissingOrInvalidDLLDoesNotFallBack(t *testing.T) {
	_ = mxcE2EGuard(t)
	ensureMXCRequiredEnv(t)

	runCase := func(t *testing.T, exe, want string) {
		t.Helper()
		box := t.TempDir()
		work := t.TempDir()
		tempBase := t.TempDir()
		programData := filepath.Join(t.TempDir(), "programdata-is-a-file")
		if err := os.WriteFile(programData, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TEMP", tempBase)
		t.Setenv("TMP", tempBase)
		t.Setenv("ProgramData", programData)
		beforeLabel := labelSignature(t, box)
		beforeDACL := daclSignature(t, box)
		t.Chdir(work)

		stdout, stderr, code := runSbxStreams(t, exe, nil,
			"-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
			"-exec", "cmd.exe", "-args", `/c echo should-not-run > inside.txt`)
		if code == 0 {
			t.Fatalf("MXC run without a usable DLL succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		combined := stdout + "\n" + stderr
		if !strings.Contains(combined, want) {
			t.Fatalf("error output does not contain %q\nstdout:\n%s\nstderr:\n%s", want, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(box, "inside.txt")); err == nil {
			t.Fatal("the child ran despite the MXC DLL failure")
		}
		if got := labelSignature(t, box); got != beforeLabel {
			t.Errorf("grant label changed after the DLL failure: %q -> %q", beforeLabel, got)
		}
		if got := daclSignature(t, box); got != beforeDACL {
			t.Errorf("grant DACL changed after the DLL failure:\nbefore: %s\nafter:  %s", beforeDACL, got)
		}
		assertNoACLState(t, work, tempBase)
	}

	t.Run("invalid app-local DLL", func(t *testing.T) {
		exe := mxcE2EExeWithoutDLL(t)
		if err := os.WriteFile(filepath.Join(filepath.Dir(exe), mxcDLLName), []byte("not a Windows DLL"), 0o644); err != nil {
			t.Fatal(err)
		}
		runCase(t, exe, "app-local file exists")
	})

	t.Run("missing everywhere", func(t *testing.T) {
		sysDir, err := windows.GetSystemDirectory()
		if err != nil {
			t.Fatalf("GetSystemDirectory: %v", err)
		}
		if _, err := os.Stat(filepath.Join(sysDir, mxcDLLName)); err == nil {
			t.Skip("System32 already contains mxc_ffi.dll; the missing-everywhere case cannot be isolated")
		}
		exe := mxcE2EExeWithoutDLL(t)
		runCase(t, exe, "was not found")
	})
}

func TestMXCE2EOpenStdinDoesNotHangAfterChildExit(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdin pipe: %v", err)
	}
	defer stdinW.Close()
	defer stdinR.Close()

	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(exe, "-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", "cmd.exe", "-args", `/c exit 0`)
	cmd.Stdin = stdinR
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sbxshell: %v", err)
	}
	// The child has its own duplicate of the read end. Keep the write end open
	// so the relay sees a live stdin with no EOF, as it does in a real console.
	_ = stdinR.Close()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sbxshell failed after the child exited: %v\nstdout:\n%s\nstderr:\n%s", err, outBuf.String(), errBuf.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("sbxshell hung after the MXC child exited while stdin remained open\nstdout:\n%s\nstderr:\n%s", outBuf.String(), errBuf.String())
	}
}

func TestMXCE2ESignalCancellation(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	helperPath := filepath.Join(box, "mxcprobe.exe")
	copyFile(t, helper, helperPath)
	pidFile := filepath.Join(box, "signal.pid")

	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(exe, "-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", helperPath, "-args", "sleep 60 "+pidFile)
	// CTRL_C_EVENT cannot be aimed at one process group, but CTRL_BREAK_EVENT
	// can. A new group keeps the signal away from the test runner and its
	// console siblings while still exercising sbxshell's cancellation path.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	cmd.Stdin = nil
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sbxshell: %v", err)
	}

	var pid int
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if pid != 0 {
			killPID(pid)
		}
	}()

	pid = waitForPIDFile(t, pidFile, 20*time.Second)
	// The child writes its PID as soon as spawn returns; give sbxshell a moment
	// to install its signal handler before sending the break.
	time.Sleep(500 * time.Millisecond)
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); err != nil {
		t.Skipf("cannot send CTRL_BREAK to the sbxshell process group (no console?): %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != mxcCancelledExitCode {
			t.Fatalf("sbxshell exit = %v, want %d\nstdout:\n%s\nstderr:\n%s",
				err, mxcCancelledExitCode, outBuf.String(), errBuf.String())
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("sbxshell did not exit after CTRL_BREAK\nstdout:\n%s\nstderr:\n%s", outBuf.String(), errBuf.String())
	}
	waitForProcessGone(t, pid, 10*time.Second)
}

func TestMXCE2EConsoleInheritRefused(t *testing.T) {
	_ = mxcE2EGuard(t)
	ensureMXCRequiredEnv(t)
	exe := buildSbxshell(t)
	box := t.TempDir()
	work := t.TempDir()
	tempBase := t.TempDir()
	t.Setenv("TEMP", tempBase)
	t.Setenv("TMP", tempBase)
	t.Chdir(work)

	stdout, stderr, code := runSbxStreams(t, exe, nil,
		"-mxc", "-path", box, "-cwd", box, "-stdio", "inherit",
		"-exec", "cmd.exe", "-args", `/c exit 0`)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout+stderr, "cannot inherit the console") {
		t.Fatalf("error did not explain the console refusal\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestMXCE2EExternalTerminationKillsDescendants(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	helperPath := filepath.Join(box, "mxcprobe.exe")
	copyFile(t, helper, helperPath)

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	cmd := exec.Command(exe, "-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", helperPath, "-args", "tree 60 parent.txt child.txt")
	cmd.Stdin = nil
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sbxshell: %v", err)
	}

	var parentPID, childPID int
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if parentPID != 0 {
			killPID(parentPID)
		}
		if childPID != 0 {
			killPID(childPID)
		}
	}()

	parentPID = waitForPIDFile(t, filepath.Join(box, "parent.txt"), 20*time.Second)
	childPID = waitForPIDFile(t, filepath.Join(box, "child.txt"), 20*time.Second)
	for name, pid := range map[string]int{"helper parent": parentPID, "helper child": childPID} {
		alive, err := processAlive(pid)
		if err != nil {
			t.Fatalf("query %s PID %d: %v", name, pid, err)
		}
		if !alive {
			t.Fatalf("%s PID %d exited before sbxshell was terminated", name, pid)
		}
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("terminate sbxshell: %v", err)
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			t.Fatalf("wait sbxshell: %v", waitErr)
		}
	}
	waitForProcessGone(t, parentPID, 10*time.Second)
	waitForProcessGone(t, childPID, 10*time.Second)
}

func TestMXCE2EInProcessKillFreeAndWait(t *testing.T) {
	dir := mxcE2EGuard(t)
	ensureMXCRequiredEnv(t)
	lib := loadMXCLibraryFromDir(t, dir)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	helperPath := filepath.Join(box, "mxcprobe.exe")
	copyFile(t, helper, helperPath)

	requestFor := func(t *testing.T, pidFile string) []byte {
		t.Helper()
		cfg := &Config{
			Exec:  helperPath,
			Args:  []string{"sleep", "60", pidFile},
			Cwd:   box,
			Paths: []string{box},
		}
		data, err := buildMXCRequest(cfg)
		if err != nil {
			t.Fatalf("build MXC request: %v", err)
		}
		return data
	}

	t.Run("kill while readers are blocked", func(t *testing.T) {
		child, err := lib.Spawn(requestFor(t, "kill.pid"))
		if err != nil {
			t.Fatalf("spawn: %v", err)
		}
		defer func() {
			_ = child.Kill()
			_ = child.Free()
		}()

		stdin, err := child.TakeStdin()
		if err != nil {
			t.Fatalf("take stdin: %v", err)
		}
		defer stdin.Free()
		stdout, err := child.TakeStdout()
		if err != nil {
			t.Fatalf("take stdout: %v", err)
		}
		stderr, err := child.TakeStderr()
		if err != nil {
			_ = stdout.Free()
			t.Fatalf("take stderr: %v", err)
		}

		readDone := make(chan error, 2)
		startReader := func(r mxcReadStream) {
			go func() {
				_, err := io.Copy(io.Discard, r)
				_ = r.Free()
				readDone <- err
			}()
		}
		startReader(stdout)
		startReader(stderr)

		pid := waitForPIDFile(t, filepath.Join(box, "kill.pid"), 20*time.Second)
		if alive, err := processAlive(pid); err != nil || !alive {
			t.Fatalf("helper PID %d is not alive before kill (alive=%v err=%v)", pid, alive, err)
		}
		select {
		case err := <-readDone:
			t.Fatalf("a stream reader returned before the kill (err=%v)", err)
		case <-time.After(200 * time.Millisecond):
		}

		if err := child.Kill(); err != nil {
			t.Fatalf("kill: %v", err)
		}
		exit, timedOut, err := mxcWaitTerminal(t, child, 10*time.Second)
		if err != nil {
			t.Fatalf("wait after kill: %v", err)
		}
		if exit != -1 || timedOut {
			t.Fatalf("killed child wait = exit %d, timed_out %v; want -1, false", exit, timedOut)
		}
		for i := 0; i < 2; i++ {
			select {
			case err := <-readDone:
				if err != nil {
					t.Fatalf("stream reader after kill: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("a stream reader did not reach EOF after the kill")
			}
		}
		if err := stdin.Free(); err != nil {
			t.Fatalf("free stdin: %v", err)
		}
		if err := child.Free(); err != nil {
			t.Fatalf("free child: %v", err)
		}
		waitForProcessGone(t, pid, 10*time.Second)
	})

	t.Run("free while running", func(t *testing.T) {
		child, err := lib.Spawn(requestFor(t, "free.pid"))
		if err != nil {
			t.Fatalf("spawn: %v", err)
		}
		defer func() {
			_ = child.Kill()
			_ = child.Free()
		}()

		pid := waitForPIDFile(t, filepath.Join(box, "free.pid"), 20*time.Second)
		if alive, err := processAlive(pid); err != nil || !alive {
			t.Fatalf("helper PID %d is not alive before free (alive=%v err=%v)", pid, alive, err)
		}
		if err := child.Free(); err != nil {
			t.Fatalf("free while running: %v", err)
		}
		waitForProcessGone(t, pid, 10*time.Second)
	})
}

func TestMXCE2ELoopbackPosture(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	helperPath := filepath.Join(box, "mxcprobe.exe")
	copyFile(t, helper, helperPath)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	if tcp, ok := ln.(*net.TCPListener); ok {
		_ = tcp.SetDeadline(time.Now().Add(30 * time.Second))
	}
	accepted := make(chan string, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		defer conn.Close()
		data, err := io.ReadAll(conn)
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- string(data)
	}()

	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	stdout, stderr, code := runSbxStreams(t, exe, nil,
		"-mxc", "-path", box, "-cwd", box, "-stdio", "pipe",
		"-exec", helperPath, "-args", "connect "+port)
	if code != 0 {
		t.Fatalf("loopback run failed (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	select {
	case data := <-accepted:
		if data != "mxc-loopback\n" {
			t.Fatalf("host loopback received %q, want %q", data, "mxc-loopback\n")
		}
	case err := <-acceptErr:
		t.Fatalf("host loopback accept: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("host loopback connection was not accepted")
	}
}

func loadMXCLibraryFromDir(t *testing.T, dir string) *mxcLibrary {
	t.Helper()
	deps := defaultMXCLoadDeps()
	deps.executable = func() (string, error) {
		return filepath.Join(dir, "sbxshell.exe"), nil
	}
	lib, err := loadMXCLibraryWithDeps(deps)
	if err != nil {
		t.Fatalf("load MXC library from %s: %v", dir, err)
	}
	return lib
}

func mxcWaitTerminal(t *testing.T, child mxcChild, timeout time.Duration) (int32, bool, error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		exit, running, timedOut, err := child.TryWait()
		if err != nil {
			return 0, false, err
		}
		if !running {
			return exit, timedOut, nil
		}
		if time.Now().After(deadline) {
			return 0, false, fmt.Errorf("timed out after %s waiting for the MXC child", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			last = string(data)
			pid, convErr := strconv.Atoi(strings.TrimSpace(last))
			if convErr == nil && pid > 0 {
				return pid
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read PID file %s: %v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for PID file %s (last contents %q)", path, last)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func processAlive(pid int) (bool, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false, nil
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return true, nil
		}
		return false, err
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false, err
	}
	const stillActive = 259 // STILL_ACTIVE, not exported by x/sys/windows
	return code == stillActive, nil
}

func waitForProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		alive, err := processAlive(pid)
		if err != nil {
			t.Fatalf("query PID %d: %v", pid, err)
		}
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("PID %d is still alive after %s", pid, timeout)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func killPID(pid int) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	_ = windows.TerminateProcess(h, 1)
}
