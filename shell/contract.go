// Package shell implements the cmd-compatible, self-contained shell used by
// sbxshell -exec :shell:.
//
// The package contains both sides of the split: the outer REPL (repl.go) and
// the hidden worker (worker.go). It knows nothing about MXC; the host module
// implements Runner and launches the worker inside its sandbox.
package shell

import (
	"context"
	"io"
)

// ExecName is the sbxshell -exec value that selects this shell.
const ExecName = ":shell:"

// WorkerFlag is the hidden first argument that selects worker mode. It is
// deliberately not documented by help.
const WorkerFlag = "--sbxshell-worker"

// State is the session state carried between command lines. Env entries are
// NAME=VALUE strings in the session environment.
type State struct {
	Cwd        string
	Env        []string
	ErrorLevel int
}

// Request is one command line handed to a Runner.
type Request struct {
	Line       string
	Cwd        string
	Env        []string
	ErrorLevel int
}

// Result is what the worker reported for one line. State is valid only when
// StateValid is true; the outer REPL validates it again before applying it.
type Result struct {
	State         State
	StateValid    bool
	ExitRequested bool
	ExitCode      int
	Interrupted   bool
}

// Runner executes one command line in a fresh sandbox and returns the final
// session state reported by the worker.
type Runner interface {
	Run(ctx context.Context, req Request) (Result, error)
}

// Policy is the host's writable-path policy. The outer REPL checks a reported
// working directory against it before applying state.
type Policy interface {
	AllowsDir(path string) bool
}

// StartupOptions are the facts the startup help block and per-command help
// need from the host.
type StartupOptions struct {
	Version  string
	Backend  string
	Cwd      string
	Grants   []string
	ReadOnly []string
	Denials  string
	Warnings []string
	Command  string
}

// ReplOptions configures RunREPL.
type ReplOptions struct {
	In          io.Reader
	Out         io.Writer
	Err         io.Writer
	Policy      Policy
	Interactive bool
	Banner      bool
	Startup     StartupOptions
	Initial     State
}
