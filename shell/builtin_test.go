package shell

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newBuiltinTestSession(t *testing.T) (*session, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	env := []string{
		`PATH=` + os.Getenv("PATH"),
		`TEMP=` + t.TempDir(),
		`TMP=` + t.TempDir(),
		`LOCALAPPDATA=` + t.TempDir(),
		`FOO=bar`,
	}
	s := newWorkerSession("test-version", dir, env, 0)
	var out, errOut bytes.Buffer
	s.stdout = &out
	s.stderr = &errOut
	return s, &out, &errOut
}

func runTestLine(s *session, line string) {
	s.runLine(line)
}

func TestBuiltinSetPathAndEcho(t *testing.T) {
	s, out, errOut := newBuiltinTestSession(t)

	runTestLine(s, `set Q=hello`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("set errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if value, ok := s.env.get("Q"); !ok || value != "hello" {
		t.Fatalf("Q = %q, %v", value, ok)
	}

	out.Reset()
	runTestLine(s, `set Q`)
	if !strings.Contains(out.String(), "Q=hello") {
		t.Fatalf("set Q output = %q", out.String())
	}

	runTestLine(s, `set Q=`)
	if _, ok := s.env.get("Q"); ok {
		t.Fatalf("set Q= did not clear Q")
	}

	runTestLine(s, `set TEMP=C:\elsewhere`)
	if s.state.ErrorLevel != 1 || !strings.Contains(errOut.String(), "owned by MXC") {
		t.Fatalf("set TEMP errorlevel=%d stderr=%q", s.state.ErrorLevel, errOut.String())
	}

	runTestLine(s, `path C:\a;C:\b`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("path errorlevel = %d", s.state.ErrorLevel)
	}
	out.Reset()
	runTestLine(s, `path`)
	if !strings.Contains(out.String(), `PATH=C:\a;C:\b`) {
		t.Fatalf("path output = %q", out.String())
	}

	out.Reset()
	runTestLine(s, `echo hello world`)
	if out.String() != "hello world\r\n" {
		t.Fatalf("echo output = %q", out.String())
	}
	out.Reset()
	runTestLine(s, `echo.`)
	if out.String() != "\r\n" {
		t.Fatalf("echo. output = %q", out.String())
	}
	runTestLine(s, `echo off`)
	out.Reset()
	runTestLine(s, `echo`)
	if out.String() != "ECHO is off.\r\n" {
		t.Fatalf("echo off output = %q", out.String())
	}
	runTestLine(s, `echo on`)
	out.Reset()
	runTestLine(s, `echo`)
	if out.String() != "ECHO is on.\r\n" {
		t.Fatalf("echo on output = %q", out.String())
	}
}

func TestBuiltinHelpAndVer(t *testing.T) {
	s, out, errOut := newBuiltinTestSession(t)

	runTestLine(s, `help`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("help errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if !strings.Contains(out.String(), "Command reference:") || !strings.Contains(out.String(), "usage: cd [/d] [PATH]") {
		t.Fatalf("help output missing expected content:\n%s", out.String())
	}

	out.Reset()
	runTestLine(s, `help cd`)
	if !strings.Contains(out.String(), "cd [/d] [PATH]") || !strings.Contains(out.String(), "Print or change the current directory.") {
		t.Fatalf("help cd output = %q", out.String())
	}

	runTestLine(s, `help does-not-exist`)
	if s.state.ErrorLevel != 1 {
		t.Fatalf("help unknown errorlevel = %d", s.state.ErrorLevel)
	}

	runTestLine(s, `help cd /?`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("cd /? errorlevel = %d", s.state.ErrorLevel)
	}

	out.Reset()
	runTestLine(s, `ver`)
	if !strings.Contains(out.String(), "Microsoft Windows [Version") || !strings.Contains(out.String(), "sbxshell test-version") {
		t.Fatalf("ver output = %q", out.String())
	}
}

func TestBuiltinExit(t *testing.T) {
	s, _, errOut := newBuiltinTestSession(t)

	runTestLine(s, `exit /b 7`)
	if !s.exitRequested || s.exitCode != 7 || s.state.ErrorLevel != 7 {
		t.Fatalf("exit state = requested %v code %d errorlevel %d", s.exitRequested, s.exitCode, s.state.ErrorLevel)
	}

	s, _, errOut = newBuiltinTestSession(t)
	runTestLine(s, `exit nope`)
	if s.exitRequested {
		t.Fatalf("invalid exit set exitRequested")
	}
	if s.state.ErrorLevel != 1 || !strings.Contains(errOut.String(), "invalid exit code") {
		t.Fatalf("invalid exit errorlevel=%d stderr=%q", s.state.ErrorLevel, errOut.String())
	}
}

func TestBuiltinFilesystemFlow(t *testing.T) {
	s, out, errOut := newBuiltinTestSession(t)
	root := s.state.Cwd

	runTestLine(s, `mkdir sub`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("mkdir errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if info, err := os.Stat(filepath.Join(root, "sub")); err != nil || !info.IsDir() {
		t.Fatalf("sub directory not created: %v", err)
	}

	runTestLine(s, `cd sub`)
	if s.state.ErrorLevel != 0 || s.state.Cwd != filepath.Join(root, "sub") {
		t.Fatalf("cd state = %d %q", s.state.ErrorLevel, s.state.Cwd)
	}
	runTestLine(s, `cd ..`)
	if s.state.ErrorLevel != 0 || s.state.Cwd != root {
		t.Fatalf("cd .. state = %d %q", s.state.ErrorLevel, s.state.Cwd)
	}
	out.Reset()
	runTestLine(s, `cd`)
	if strings.TrimSpace(out.String()) != root {
		t.Fatalf("cd output = %q, want %q", out.String(), root)
	}

	runTestLine(s, `echo hello > file.txt`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("echo redirection errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "file.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "hello" {
		t.Fatalf("file.txt = %q, %v", data, err)
	}

	out.Reset()
	runTestLine(s, `type file.txt`)
	if s.state.ErrorLevel != 0 || !strings.Contains(out.String(), "hello") {
		t.Fatalf("type errorlevel=%d output=%q stderr=%q", s.state.ErrorLevel, out.String(), errOut.String())
	}

	runTestLine(s, `copy file.txt copy.txt`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("copy errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "copy.txt")); err != nil {
		t.Fatalf("copy.txt not created: %v", err)
	}

	runTestLine(s, `move copy.txt moved.txt`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("move errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "copy.txt")); err == nil {
		t.Fatalf("copy.txt still exists after move")
	}
	if _, err := os.Stat(filepath.Join(root, "moved.txt")); err != nil {
		t.Fatalf("moved.txt not created: %v", err)
	}

	out.Reset()
	runTestLine(s, `dir /b`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("dir /b errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	for _, name := range []string{"file.txt", "moved.txt", "sub"} {
		if !strings.Contains(out.String(), name) {
			t.Fatalf("dir /b output missing %q:\n%s", name, out.String())
		}
	}

	runTestLine(s, `del moved.txt`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("del errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "moved.txt")); err == nil {
		t.Fatalf("moved.txt still exists after del")
	}

	runTestLine(s, `del file*`)
	if s.state.ErrorLevel != 1 || !strings.Contains(errOut.String(), "wildcard deletion requires /q") {
		t.Fatalf("wildcard del errorlevel=%d stderr=%q", s.state.ErrorLevel, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "file.txt")); err != nil {
		t.Fatalf("file.txt disappeared after refused wildcard del: %v", err)
	}

	runTestLine(s, `del /q file*`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("del /q errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "file.txt")); err == nil {
		t.Fatalf("file.txt still exists after del /q")
	}

	runTestLine(s, `rmdir /q sub`)
	if s.state.ErrorLevel != 0 {
		t.Fatalf("rmdir errorlevel = %d, stderr = %q", s.state.ErrorLevel, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "sub")); err == nil {
		t.Fatalf("sub still exists after rmdir")
	}
}

func TestBuiltinUnsupportedSwitchesFail(t *testing.T) {
	s, _, errOut := newBuiltinTestSession(t)

	runTestLine(s, `dir /p`)
	if s.state.ErrorLevel != 1 || !strings.Contains(errOut.String(), "unsupported switch /p") {
		t.Fatalf("dir /p errorlevel=%d stderr=%q", s.state.ErrorLevel, errOut.String())
	}
	runTestLine(s, `set /a X=1`)
	if s.state.ErrorLevel != 1 || !strings.Contains(errOut.String(), "not supported") {
		t.Fatalf("set /a errorlevel=%d stderr=%q", s.state.ErrorLevel, errOut.String())
	}
}
