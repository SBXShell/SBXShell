package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sbxshell/shell"
)

// maxShellLine keeps the raw line inside the Windows command-line limit after
// the worker arguments are quoted. The worker receives the line as one argument.
const maxShellLine = 16000

type shellPathPolicy struct {
	cfg *Config
}

func (p *shellPathPolicy) AllowsDir(path string) bool {
	if path == "" {
		return false
	}
	for _, g := range p.cfg.Paths {
		if isSameOrAncestor(g, path) {
			return true
		}
	}
	for _, g := range p.cfg.ReadPaths {
		if isSameOrAncestor(g, path) {
			return true
		}
	}
	return false
}

type mxcShellRunner struct {
	cfg    *Config
	rt     mxcRuntime
	worker string
	stdout io.Writer
	stderr io.Writer
	input  *shellInputPump
}

const shellStderrTail = 64 * 1024

type shellTail struct {
	buf []byte
	max int
}

func (t *shellTail) Write(p []byte) (int, error) {
	if t.max <= 0 {
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *shellTail) String() string {
	return string(t.buf)
}

type shellTeeWriter struct {
	dst  io.Writer
	tail *shellTail
}

func (w shellTeeWriter) Write(p []byte) (int, error) {
	_, _ = w.tail.Write(p)
	return w.dst.Write(p)
}

func shellNeedsHint(errorLevel int, stderr string) bool {
	switch errorLevel {
	case -1073741502, // STATUS_DLL_INIT_FAILED (0xC0000142)
		-1073741790: // STATUS_ACCESS_DENIED (0xC0000022)
		return true
	}
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "access is denied") {
		return true
	}
	if strings.Contains(lower, "0xc0000022") {
		return true
	}
	return false
}

func (r *mxcShellRunner) Run(ctx context.Context, req shell.Request) (shell.Result, error) {
	if err := ctx.Err(); err != nil {
		return shell.Result{}, err
	}
	if strings.IndexByte(req.Line, 0) >= 0 {
		return shell.Result{}, fmt.Errorf("command line contains a NUL byte")
	}
	if len(req.Line) > maxShellLine {
		return shell.Result{}, fmt.Errorf("command line is too long (max %d characters)", maxShellLine)
	}
	req.Env = shell.NormalizeEnv(req.Env)

	var capture *shellCaptureRun
	if r.cfg.ShellDenials == "capture" {
		var err error
		capture, err = newShellCaptureRun()
		if err != nil {
			return shell.Result{}, err
		}
	}

	request, err := r.buildRequest(req, capture.OutputPath())
	if err != nil {
		capture.Finish(r.stderr, nil, 0, true)
		return shell.Result{}, err
	}

	var tail *shellTail
	stderrDst := r.stderr
	if capture == nil {
		// Hint mode keeps a bounded in-memory stderr tail. Capture mode gets
		// its evidence from MXC and does not need the tail.
		tail = &shellTail{max: shellStderrTail}
		stderrDst = shellTeeWriter{dst: r.stderr, tail: tail}
	}
	dec := shell.NewDecoder(stderrDst)

	var meta *mxcExitMetadata
	if capture != nil {
		meta = &mxcExitMetadata{}
	}
	run, err := r.runWorkerContainer(ctx, request, dec, meta)
	if err != nil {
		capture.Finish(r.stderr, meta, 0, true)
		return shell.Result{}, fmt.Errorf("shell worker: %w", err)
	}
	if run.interrupted {
		capture.Finish(r.stderr, meta, 0, true)
		return shell.Result{Interrupted: true}, nil
	}
	update, ok, decErr := dec.Result()
	if decErr != nil || !ok {
		if decErr == nil {
			decErr = fmt.Errorf("no STATE frame")
		}
		capture.Finish(r.stderr, meta, 0, true)
		return shell.Result{}, fmt.Errorf("shell worker exited with code %d without a valid state: %w", run.exitCode, decErr)
	}
	state, err := shell.ApplyStateUpdate(req.Env, update)
	if err != nil {
		capture.Finish(r.stderr, meta, 0, true)
		return shell.Result{}, fmt.Errorf("shell worker reported invalid state: %w", err)
	}
	if capture != nil {
		capture.Finish(r.stderr, meta, state.ErrorLevel, state.ErrorLevel != 0)
	}
	if capture == nil && !update.ExitRequested && shellNeedsHint(state.ErrorLevel, tail.String()) {
		fmt.Fprintln(r.stderr, "sbxshell: sandbox hint: access denied or a process-initialization failure was reported. Check that the path or object is inside the read/write and read-only grants; MXC can deny names and objects that file grants do not cover. No capture file was written. Use -shell-denials capture (or shell_denials in the config) for a transient recorded-denial report.")
	}
	// A valid state is authoritative even if the worker's exit code is nonzero;
	// the worker normally exits 0 after sending it.
	return shell.Result{
		State:         state,
		StateValid:    true,
		ExitRequested: update.ExitRequested,
		ExitCode:      update.ExitCode,
	}, nil
}

func (r *mxcShellRunner) buildRequest(req shell.Request, captureOutput string) ([]byte, error) {
	cfg := *r.cfg
	cfg.Exec = r.worker
	cfg.Args = []string{shell.WorkerFlag, versionString(), strconv.Itoa(req.ErrorLevel), req.Line}
	cfg.Cwd = req.Cwd
	cfg.Stdio = string(StdioPipe)
	cfg.MXC = true
	cfg.DryRun = false
	cfg.shellCaptureOutput = captureOutput
	return buildMXCRequestForShell(&cfg, req.Env, r.worker)
}

func runShellSandbox(cfg *Config, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	lib, err := loadMXCLibrary()
	if err != nil {
		return 1, err
	}
	if cfg.ShellDenials == "capture" && !lib.SupportsCaptureMetadata() {
		return 1, fmt.Errorf("shell_denials \"capture\" needs the MXC extended-spawn, terminal-wait, output-metadata, and warnings exports; this runtime does not expose all of them. Use shell_denials \"hints\" or a compatible MXC runtime")
	}
	if !lib.SupportsExtendedSpawn() {
		return 1, fmt.Errorf("the :shell: mode needs mxc_spawn_extended_json to hand the worker inherited pipes; this MXC runtime does not expose it")
	}
	worker, err := os.Executable()
	if err != nil {
		return 1, fmt.Errorf("locate shell worker executable: %w", err)
	}
	worker, err = filepath.Abs(worker)
	if err != nil {
		return 1, fmt.Errorf("resolve shell worker executable: %w", err)
	}
	worker = filepath.Clean(worker)

	initialEnv := shell.NormalizeEnv(buildEnv(cfg, ""))

	probeCfg := *cfg
	probeCfg.Exec = worker
	probeCfg.Args = []string{shell.WorkerFlag, versionString(), "0", "rem"}
	probeCfg.Stdio = string(StdioPipe)
	probeReq, err := buildMXCRequestForShell(&probeCfg, initialEnv, worker)
	if err != nil {
		return 1, fmt.Errorf("build shell MXC probe request: %w", err)
	}
	probeJSON, err := lib.Probe(probeReq)
	if err != nil {
		return 1, fmt.Errorf("MXC host support probe: %w", err)
	}
	probe, err := parseMXCProbe(probeJSON)
	if err != nil {
		return 1, err
	}
	if !probe.Probes.BaseContainerSupportsEnumeratePaths {
		return 1, fmt.Errorf("this MXC runtime does not support processContainer.filesystem.enumeratePaths, which the shell needs for directory listings")
	}

	logf := func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }
	denialsMode := cfg.ShellDenials
	if denialsMode == "" {
		denialsMode = "hints"
	}
	if cfg.DryRun {
		printMXCSummary(stderr, cfg, mxcSummary{
			dllPath:  lib.Path(),
			version:  lib.Version(),
			support:  probe.Tier,
			warnings: probe.Warnings,
		})
		logf("sbxshell: shell denial diagnostics: %s", denialsMode)
		logf("sbxshell: dry run: MXC preflight and host-support probe passed; the shell was not started")
		return 0, nil
	}
	if cfg.Verbose {
		logf("sbxshell: shell worker: %s", worker)
		logf("sbxshell: shell MXC support: %s", probe.Tier)
		logf("sbxshell: shell denial diagnostics: %s", denialsMode)
	}

	if stdin == nil {
		stdin = os.Stdin
	}
	input := newShellInputPump(stdin)
	runner := &mxcShellRunner{
		cfg:    cfg,
		rt:     lib,
		worker: worker,
		stdout: stdout,
		stderr: stderr,
		input:  input,
	}
	interactive := hasConsole() && hasConsoleOutput()
	code, err := shell.RunREPL(context.Background(), runner, shell.ReplOptions{
		In:          input,
		Out:         stdout,
		Err:         stderr,
		Policy:      &shellPathPolicy{cfg: cfg},
		Interactive: interactive,
		Banner:      cfg.shellBannerEnabled(),
		Startup: shell.StartupOptions{
			Version:  versionString(),
			Backend:  "MXC ProcessContainer",
			Cwd:      cfg.Cwd,
			Grants:   append([]string(nil), cfg.Paths...),
			ReadOnly: append([]string(nil), cfg.ReadPaths...),
			Denials:  shell.DenialsSummary(denialsMode),
			Warnings: append([]string(nil), probe.Warnings...),
		},
		Initial: shell.State{Cwd: cfg.Cwd, Env: initialEnv, ErrorLevel: 0},
	})
	return code, err
}
