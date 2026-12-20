package shell

import (
	"os"
	"strconv"
)

// RunWorker is the hidden worker entry point. args is os.Args[1:]:
//
//	[WorkerFlag, version, initialErrorLevel, rawCommandLine]
//
// The worker inherits the session working directory and environment from the
// host container, executes the one command line, and writes the final state as
// a STATE frame on stderr. Stdout carries command output unframed.
func RunWorker(args []string) int {
	if len(args) != 4 || args[0] != WorkerFlag {
		return 2
	}
	errorLevel, err := strconv.Atoi(args[2])
	if err != nil || errorLevel < -2147483648 || errorLevel > 2147483647 {
		return 2
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 2
	}
	fw := NewFramedWriter(os.Stderr)
	sess := newWorkerSession(args[1], cwd, os.Environ(), errorLevel)
	sess.stdin = os.Stdin
	sess.stdout = os.Stdout
	sess.stderr = fw
	sess.runLine(args[3])

	changed, unset := sess.env.changes(sess.baseEnv)
	u := StateUpdate{
		Cwd:           sess.state.Cwd,
		EnvChanges:    changed,
		EnvUnset:      unset,
		ErrorLevel:    sess.state.ErrorLevel,
		ExitRequested: sess.exitRequested,
		ExitCode:      sess.exitCode,
	}
	if sess.exitRequested {
		u.ErrorLevel = sess.exitCode
	}
	if err := fw.SendState(u); err != nil {
		return 2
	}
	return 0
}
