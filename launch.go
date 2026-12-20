package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

var procSetConsoleCtrlHandler = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")

// ignoreCtrlC makes the launcher ignore Ctrl+C so that the console signal
// reaches only the child. That is how a real shell behaves: Ctrl+C interrupts
// the running command, not the shell around it.
func ignoreCtrlC() {
	// SetConsoleCtrlHandler(NULL, TRUE)
	procSetConsoleCtrlHandler.Call(0, 1)
}

// hasConsole reports whether standard input is a console.
func hasConsole() bool {
	return stdHandleIsConsole(windows.STD_INPUT_HANDLE)
}

// hasConsoleOutput reports whether standard output is a console.
func hasConsoleOutput() bool {
	return stdHandleIsConsole(windows.STD_OUTPUT_HANDLE)
}

func stdHandleIsConsole(id uint32) bool {
	h, err := windows.GetStdHandle(id)
	if err != nil {
		return false
	}
	var mode uint32
	return windows.GetConsoleMode(h, &mode) == nil
}

// writeOnlyCloser makes os/exec treat a stream as a non-file so it relays the
// data through a pipe owned by this process.
type writeOnlyCloser struct{ io.Writer }

func (writeOnlyCloser) Close() error { return nil }

type launchSpec struct {
	program    string
	args       []string
	dir        string
	env        []string
	stdio      StdioMode
	token      *sandboxToken
	killOnExit bool
}

// launch starts the child under the sandbox token, tracks it in a job object
// and waits for it. The returned int is the child's exit code.
func launch(req launchSpec) (int, error) {
	cmd := exec.Command(req.program, req.args...)
	cmd.Dir = req.dir
	cmd.Env = req.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(req.token.token)}

	mode := req.stdio
	if mode == StdioAuto {
		if hasConsole() {
			mode = StdioInherit
		} else {
			mode = StdioPipe
		}
	}
	if mode == StdioPipe {
		cmd.Stdin = struct{ io.Reader }{os.Stdin}
		cmd.Stdout = writeOnlyCloser{os.Stdout}
		cmd.Stderr = writeOnlyCloser{os.Stderr}
	} else {
		ignoreCtrlC()
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}

	var job *jobObject
	if req.killOnExit {
		j, err := newJobObject()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sbxshell: warning: %v (the child tree will not be auto-killed)\n", err)
		} else {
			job = j
			defer job.Close()
		}
	}

	if err := cmd.Start(); err != nil {
		return 1, fmt.Errorf("start %s: %w", req.program, err)
	}
	if job != nil {
		if err := job.assign(cmd.Process.Pid); err != nil {
			fmt.Fprintf(os.Stderr, "sbxshell: warning: %v\n", err)
		}
	}

	err := cmd.Wait()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code, nil
		}
		return 1, nil
	}
	return 1, err
}
