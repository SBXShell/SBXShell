//go:build windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"sbxshell/shell"
)

func shellMXCArgs(box, stdio string, extra ...string) []string {
	args := []string{"-mxc", "-path", box, "-cwd", box, "-stdio", stdio, "-exec", shell.ExecName}
	return append(args, extra...)
}

// shellMXCWorkdirs changes the test's working directory and TEMP to throwaway
// directories so an accidental host-side write or leftover capture directory is
// caught. Call it after every t.TempDir() the test needs outside the temp base.
func shellMXCWorkdirs(t *testing.T) (work, tempBase string) {
	t.Helper()
	work = t.TempDir()
	tempBase = t.TempDir()
	t.Setenv("TEMP", tempBase)
	t.Setenv("TMP", tempBase)
	t.Chdir(work)
	return work, tempBase
}

func TestShellMXCE2EBannerStateAndExit(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	sub := filepath.Join(box, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	work, tempBase := shellMXCWorkdirs(t)

	input := strings.Join([]string{
		"echo before",
		"set FOO=bar",
		"cd sub",
		"echo %FOO%:%CD%",
		"cd",
		"set FOO=",
		"exit 7",
	}, "\n") + "\n"
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input), shellMXCArgs(box, "auto")...)
	if code != 7 {
		t.Fatalf("exit code = %d, want 7\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"self-contained cmd-compatible shell (MXC", "commands:", "denials: hints only; no capture files"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr banner missing %q:\n%s", want, stderr)
		}
	}
	if !strings.Contains(stdout, "before") {
		t.Fatalf("stdout missing first command output:\n%s", stdout)
	}
	if !strings.Contains(stdout, "bar:") {
		t.Fatalf("env/cwd state did not persist across command lines:\n%s", stdout)
	}
	if got := lastNonEmptyLine(stdout); !strings.EqualFold(got, sub) {
		t.Fatalf("cd output = %q, want %q\nstdout:\n%s", got, sub, stdout)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EBannerOff(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	work, tempBase := shellMXCWorkdirs(t)

	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader("echo visible\nexit 0\n"),
		shellMXCArgs(box, "pipe", "-shell-banner=false")...)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if strings.TrimSpace(stderr) != "" {
		t.Fatalf("stderr should be empty with the banner off:\n%s", stderr)
	}
	if strings.TrimSpace(stdout) != "visible" {
		t.Fatalf("stdout = %q, want visible", stdout)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EExternalArgsAndPipeline(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	copyFile(t, helper, filepath.Join(box, "mxcprobe.exe"))
	work, tempBase := shellMXCWorkdirs(t)

	input := strings.Join([]string{
		`mxcprobe.exe args "hello world" a^&b "a|b" plain`,
		`cmd.exe /c echo piped | cmd.exe /c findstr piped`,
		`exit 0`,
	}, "\n") + "\n"
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false")...)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"<hello world>", "<a&b>", "<a|b>", "<plain>"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stdout, "piped") {
		t.Fatalf("pipeline output missing:\n%s", stdout)
	}
	if strings.Contains(stderr, "sbxshell:") {
		t.Fatalf("unexpected shell error:\n%s", stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EChildReadsShellStdin(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	copyFile(t, helper, filepath.Join(box, "mxcprobe.exe"))
	work, tempBase := shellMXCWorkdirs(t)

	// The child reads the shell's remaining stdin until EOF. A later line that
	// would change the shell's exit code proves the line went to the child, not
	// to the shell.
	input := "mxcprobe.exe echo\nhello-from-stdin\nexit 42\n"
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false")...)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"hello-from-stdin", "exit 42", "STDIN_EOF"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "STDIN_EOF") {
		t.Fatalf("child stderr was not forwarded:\n%s", stderr)
	}
	if strings.Contains(stderr, "sbxshell:") {
		t.Fatalf("unexpected shell error:\n%s", stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EBareCmdUsesShellStdin(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	work, tempBase := shellMXCWorkdirs(t)

	input := "cmd.exe\r\necho CMD_CHILD_OK\r\nexit 7\r\n"
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false")...)
	if code != 7 {
		t.Fatalf("exit code = %d, want 7\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "CMD_CHILD_OK") {
		t.Fatalf("bare cmd.exe did not read the shell's stdin:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(stderr, "sbxshell:") {
		t.Fatalf("unexpected shell error:\n%s", stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EBatchAndExplicitCmd(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	batch := "@echo off\r\necho from-batch\r\n"
	if err := os.WriteFile(filepath.Join(box, "hello.bat"), []byte(batch), 0o644); err != nil {
		t.Fatal(err)
	}
	work, tempBase := shellMXCWorkdirs(t)

	input := "hello.bat\ncmd /c hello.bat\nexit 0\n"
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false")...)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "from-batch") {
		t.Fatalf("explicit cmd did not run the batch file:\n%s", stdout)
	}
	if !strings.Contains(stderr, "batch files are not run directly; use: cmd /c hello.bat") {
		t.Fatalf("direct batch rejection message missing:\n%s", stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EHintModeLeavesNoCaptureFiles(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.txt")
	work, tempBase := shellMXCWorkdirs(t)

	input := fmt.Sprintf("echo x > \"%s\"\nexit\n", outside)
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false", "-shell-denials", "hints")...)
	if code == 0 {
		t.Fatalf("write outside the grant unexpectedly succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("outside file exists (err=%v)", err)
	}
	if !strings.Contains(stderr, "sbxshell: sandbox hint: access denied") {
		t.Fatalf("hint missing:\n%s", stderr)
	}
	if !strings.Contains(stderr, "No capture file was written.") || !strings.Contains(stderr, "Use -shell-denials capture") {
		t.Fatalf("hint capture guidance missing:\n%s", stderr)
	}
	if strings.Contains(stderr, "recorded denials") {
		t.Fatalf("hint mode printed a capture report:\n%s", stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2ECaptureModeReportsAndCleans(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.txt")
	work, tempBase := shellMXCWorkdirs(t)

	input := fmt.Sprintf("echo x > \"%s\"\nexit\n", outside)
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false", "-shell-denials", "capture")...)
	if code == 0 {
		t.Fatalf("write outside the grant unexpectedly succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("outside file exists (err=%v)", err)
	}
	if got := strings.Count(stderr, "sbxshell: recorded denials"); got != 1 {
		t.Fatalf("capture report count = %d, want 1\nstderr:\n%s", got, stderr)
	}
	for _, want := range []string{
		"sbxshell: recorded denials (MXC captureDenials block mode; recorded access checks, not proof that they caused exit code 1):",
		"[file write]",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("capture report missing %q:\n%s", want, stderr)
		}
	}
	if !strings.Contains(strings.ToLower(stderr), strings.ToLower(outside)) {
		t.Fatalf("capture report did not name the denied path %q:\n%s", outside, stderr)
	}
	if strings.Contains(stderr, "sandbox hint") {
		t.Fatalf("capture mode also printed the hint:\n%s", stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2EUnsupportedObjectCapture(t *testing.T) {
	bash := `C:\Program Files\Git\usr\bin\bash.exe`
	if _, err := os.Stat(bash); err != nil {
		t.Skipf("MSYS2 bash is not available at %s: %v", bash, err)
	}
	exe, _ := mxcE2EExe(t)
	box := t.TempDir()
	work, tempBase := shellMXCWorkdirs(t)

	input := fmt.Sprintf("\"%s\" -c \"echo hi\"\nexit\n", bash)
	stdout, stderr, code := runSbxStreams(t, exe, strings.NewReader(input),
		shellMXCArgs(box, "pipe", "-shell-banner=false", "-shell-denials", "capture")...)
	if code == 0 {
		t.Skipf("MSYS2 bash succeeded, so no unsupported-object denial was exercised\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, "BaseNamedObjects") && !strings.Contains(stderr, "0xC0000022") {
		t.Skipf("MSYS2 bash failed without the known named-object denial (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "[unsupported object Directory]") {
		t.Fatalf("named-object denial was not reported as an unsupported object:\n%s", stderr)
	}
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "[unsupported object Directory]") {
			if !strings.Contains(line, "BaseNamedObjects") {
				t.Fatalf("unsupported-object line did not name the object: %s", line)
			}
			break
		}
	}
	if got := strings.Count(stderr, "sbxshell: recorded denials"); got != 1 {
		t.Fatalf("capture report count = %d, want 1\nstderr:\n%s", got, stderr)
	}
	assertNoACLState(t, work, tempBase)
}

func TestShellMXCE2ESignalCancellationKeepsErrorLevel(t *testing.T) {
	exe, _ := mxcE2EExe(t)
	helper := buildMXCProbeHelper(t)
	box := t.TempDir()
	copyFile(t, helper, filepath.Join(box, "mxcprobe.exe"))
	_, _ = shellMXCWorkdirs(t)
	pidFile := filepath.Join(box, "signal.pid")

	inR, inW := io.Pipe()
	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(exe, shellMXCArgs(box, "pipe", "-shell-banner=false")...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	cmd.Stdin = inR
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sbxshell: %v", err)
	}
	var pid int
	defer func() {
		_ = inW.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if pid != 0 {
			killPID(pid)
		}
	}()

	if _, err := fmt.Fprintf(inW, "mxcprobe.exe sleep 60 %s\n", pidFile); err != nil {
		t.Fatalf("write first shell line: %v", err)
	}
	pid = waitForPIDFile(t, pidFile, 20*time.Second)
	time.Sleep(500 * time.Millisecond)
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); err != nil {
		_ = inW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Skipf("cannot send CTRL_BREAK to the sbxshell process group (no console?): %v", err)
	}

	// The shell must continue after the interrupted line with errorlevel 130.
	_, _ = io.WriteString(inW, "echo after=%ERRORLEVEL% & exit %ERRORLEVEL%\n")
	_ = inW.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 130 {
			t.Fatalf("sbxshell exit = %v, want 130\nstdout:\n%s\nstderr:\n%s", err, outBuf.String(), errBuf.String())
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("sbxshell did not exit after the interrupted line\nstdout:\n%s\nstderr:\n%s", outBuf.String(), errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "after=130") {
		t.Fatalf("interrupted errorlevel was not preserved:\nstdout:\n%s\nstderr:\n%s", outBuf.String(), errBuf.String())
	}
	waitForProcessGone(t, pid, 10*time.Second)
}
