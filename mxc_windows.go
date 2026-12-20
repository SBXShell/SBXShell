package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	mxcSupportedVersion = "1.3.0"
	mxcDLLName          = "mxc_ffi.dll"

	// Cancellation is explicit: sbxshell owns it and returns a stable status
	// instead of letting the killed child's MXC exit value (-1) leak through.
	mxcCancelledExitCode = 130
	mxcPollInterval      = 10 * time.Millisecond
	mxcRelayBufferSize   = 64 * 1024

	// mxc_spawn_extended_json stdio modes.
	mxcSpawnStdioPipes   = 0
	mxcSpawnStdioInherit = 1
	mxcSpawnStdioMerged  = 2
)

// mxcRuntime is the part of the MXC FFI used by the launcher. Keeping it behind
// an interface makes the dry-run and cleanup paths testable without a DLL.
type mxcRuntime interface {
	Path() string
	Version() string
	Probe(request []byte) (string, error)
	Spawn(request []byte) (mxcChild, error)
}

// mxcExtendedSpawner is implemented by the FFI library when the extended spawn
// export is available. Capture diagnostics and the interactive shell use it.
type mxcExtendedSpawner interface {
	SpawnExtended(request []byte, stdio uint32) (mxcChild, error)
}

type mxcChild interface {
	TakeStdin() (mxcWriteStream, error)
	TakeStdout() (mxcReadStream, error)
	TakeStderr() (mxcReadStream, error)
	TryWait() (exit int32, running, timedOut bool, err error)
	Kill() error
	Free() error
}

// mxcTerminalWaiter is implemented by the real FFI child. A terminal wait
// finalizes structured output such as captureDenials metadata; the non-blocking
// TryWait poll does not.
type mxcTerminalWaiter interface {
	WaitTerminal() (exit int32, timedOut bool, err error)
}

// mxcMetadataReader is implemented by the real FFI child when the optional
// output-metadata and warnings exports are available.
type mxcMetadataReader interface {
	OutputMetadata() (string, error)
	Warnings() (string, error)
}

// mxcExitMetadata captures the post-exit metadata reads so a caller can report
// capture diagnostics after launchMXCWith has freed the sandbox.
type mxcExitMetadata struct {
	Read         bool
	OutputJSON   string
	WarningsJSON string
	OutputErr    error
	WarningsErr  error
}

type mxcReadStream interface {
	Read(p []byte) (int, error)
	Free() error
}

type mxcWriteStream interface {
	Write(p []byte) (int, error)
	Flush() error
	Free() error
}

func (c *Config) validateMXCConflicts(level, labelLevel Integrity, mode StdioMode, console bool) error {
	if labelLevel != IntegrityNone {
		return usagef("MXC mode does not apply integrity labels: pass -label none")
	}
	if level != IntegrityMedium {
		return usagef("MXC mode does not change the token integrity level: pass -integrity medium")
	}
	if len(c.Token.RestrictedSids) > 0 || len(c.Token.DenyOnlySids) > 0 ||
		c.Token.SandboxInert || !c.disableMaxPrivilege() {
		return usagef("MXC mode does not derive a restricted token: remove the token restriction settings")
	}
	if c.Capability.Enabled != nil && !*c.Capability.Enabled {
		return usagef("MXC mode does not use the ACL capability allowlist: remove capability.enabled: false")
	}
	if c.Job.KillOnExit != nil && !*c.Job.KillOnExit {
		return usagef("MXC mode always destroys the container on exit: remove job.kill_on_exit: false")
	}
	if c.Recursive {
		return usagef("MXC mode has no ACL propagation step: remove -recursive")
	}
	if c.SidCache != "" {
		return usagef("MXC mode does not use a SID cache: remove -sidcache")
	}
	if c.Temp.Dir != "" || !c.tempEnabled() {
		return usagef("MXC mode supplies its own temp workspace: remove -temp and temp.dir, and do not disable temp")
	}
	for name := range c.Env.Set {
		if mxcReservedEnv(name) {
			return usagef("MXC owns %s and replaces it: remove it from env.set", name)
		}
	}
	for _, name := range c.Env.Unset {
		if mxcReservedEnv(name) {
			return usagef("MXC owns %s and replaces it: remove it from env.unset", name)
		}
	}
	switch mode {
	case StdioInherit:
		return usagef("MXC mode cannot inherit the console: pass -stdio pipe")
	case StdioAuto:
		if console {
			return usagef("MXC -stdio auto would inherit this console: pass -stdio pipe")
		}
	}
	return nil
}

func mxcReservedEnv(name string) bool {
	return strings.EqualFold(name, "LOCALAPPDATA") ||
		strings.EqualFold(name, "TEMP") ||
		strings.EqualFold(name, "TMP")
}

func (c *Config) validateMXCPaths() error {
	for _, p := range c.Paths {
		if isVolumeRoot(p) {
			return usagef("refusing a volume-root MXC read-write grant %q: name a directory below the root", p)
		}
	}
	for _, p := range c.ReadPaths {
		if isVolumeRoot(p) {
			return usagef("refusing a volume-root MXC read-only grant %q: name a directory below the root", p)
		}
	}
	if c.Cwd == "" {
		return usagef("MXC mode needs an explicit cwd: pass -cwd <dir> (or use a directory as the first -path)")
	}
	if !mxcCwdAllowed(c.Cwd, c.Paths, c.ReadPaths) {
		return usagef("MXC cwd %q is not inside a read-write or read-only grant", c.Cwd)
	}
	if err := checkMXCRequiredEnv(buildEnv(c, "")); err != nil {
		return err
	}
	return nil
}

func mxcCwdAllowed(cwd string, rw, ro []string) bool {
	for _, p := range rw {
		if isSameOrAncestor(p, cwd) {
			return true
		}
	}
	for _, p := range ro {
		if isSameOrAncestor(p, cwd) {
			return true
		}
	}
	return false
}

// mxcEnumeratePaths returns the volume roots of the requested grants. MXC
// ProcessContainer separates file-content access from directory enumeration:
// readwritePaths/readonlyPaths allow content access but not FindFirstFile-style
// listings. cmd.exe opens the volume root for directory metadata even for a
// relative listing, so fs_enumerate at the root is the minimum that makes dir
// work. A root enumeration grant applies to descendants, so it exposes
// directory names across that volume; it does not grant file-content access.
func mxcEnumeratePaths(rw, ro []string) []string {
	roots := make([]string, 0, len(rw)+len(ro))
	for _, paths := range [][]string{rw, ro} {
		for _, p := range paths {
			vol := filepath.VolumeName(p)
			if vol == "" {
				continue
			}
			roots = append(roots, filepath.Clean(vol+string(filepath.Separator)))
		}
	}
	return dedupeFold(roots)
}

func envValue(env []string, name string) (string, bool) {
	for _, entry := range env {
		if strings.EqualFold(envKey(entry), name) {
			eq := strings.IndexByte(entry, '=')
			if eq < 0 {
				return "", true
			}
			return entry[eq+1:], true
		}
	}
	return "", false
}

func checkMXCRequiredEnv(env []string) error {
	var missing []string
	for _, name := range []string{"SYSTEMROOT", "LOCALAPPDATA"} {
		if v, ok := envValue(env, name); !ok || v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return usagef("MXC requires %s in the effective child environment", strings.Join(missing, " and "))
	}
	return nil
}

// mxcRequest is the schema 1.0.0 ProcessContainer request. Keep the JSON names
// exact: MXC's FFI consumes this object directly, with no policy file.
type mxcRequest struct {
	Version          string              `json:"version"`
	Containment      string              `json:"containment"`
	Lifecycle        mxcLifecycle        `json:"lifecycle"`
	Process          mxcProcess          `json:"process"`
	Filesystem       mxcFilesystem       `json:"filesystem"`
	Network          mxcNetwork          `json:"network"`
	UI               mxcUI               `json:"ui"`
	ProcessContainer mxcProcessContainer `json:"processContainer"`
}

type mxcLifecycle struct {
	DestroyOnExit  bool `json:"destroyOnExit"`
	PreservePolicy bool `json:"preservePolicy"`
}

type mxcProcess struct {
	CommandLine       string   `json:"commandLine"`
	Cwd               string   `json:"cwd"`
	Env               []string `json:"env"`
	InheritDefaultEnv bool     `json:"inheritDefaultEnv"`
	Timeout           int      `json:"timeout"`
}

type mxcFilesystem struct {
	ReadwritePaths []string `json:"readwritePaths,omitempty"`
	ReadonlyPaths  []string `json:"readonlyPaths,omitempty"`
}

type mxcNetwork struct {
	Egress  mxcNetworkEgress  `json:"egress"`
	Ingress mxcNetworkIngress `json:"ingress"`
}

type mxcNetworkEgress struct {
	Default string `json:"default"`
}

type mxcNetworkIngress struct {
	Default      string `json:"default"`
	HostLoopback string `json:"hostLoopback"`
}

type mxcUI struct {
	Disable   bool   `json:"disable"`
	Clipboard string `json:"clipboard"`
	Injection bool   `json:"injection"`
}

type mxcProcessContainer struct {
	Capabilities   []string                       `json:"capabilities"`
	Filesystem     *mxcProcessContainerFilesystem `json:"filesystem,omitempty"`
	CaptureDenials *mxcCaptureDenials             `json:"captureDenials,omitempty"`
}

type mxcProcessContainerFilesystem struct {
	EnumeratePaths []string `json:"enumeratePaths,omitempty"`
}

type mxcCaptureDenials struct {
	Mode       string `json:"mode"`
	OutputPath string `json:"outputPath"`
	RetainEtl  bool   `json:"retainEtl,omitempty"`
}

func buildMXCRequest(cfg *Config) ([]byte, error) {
	return buildMXCRequestWithEnv(cfg, buildEnv(cfg, ""))
}

func buildMXCRequestWithEnv(cfg *Config, env []string) ([]byte, error) {
	return buildMXCRequestInternal(cfg, env, "", mxcEnumeratePaths(cfg.Paths, cfg.ReadPaths))
}

// buildMXCRequestForShell adds the hidden worker executable as a read-only file
// grant. enumeratePaths still comes only from the user's grants: the worker
// path must not widen directory enumeration on its volume.
func buildMXCRequestForShell(cfg *Config, env []string, workerPath string) ([]byte, error) {
	return buildMXCRequestInternal(cfg, env, workerPath, mxcEnumeratePaths(cfg.Paths, cfg.ReadPaths))
}

func buildMXCRequestInternal(cfg *Config, env []string, workerPath string, enumeratePaths []string) ([]byte, error) {
	if strings.TrimSpace(cfg.Exec) == "" {
		return nil, usagef("MXC request has no program to run")
	}
	if cfg.Cwd == "" {
		return nil, usagef("MXC request has no cwd")
	}
	if err := checkMXCRequiredEnv(env); err != nil {
		return nil, err
	}
	for _, p := range append(append([]string(nil), cfg.Paths...), cfg.ReadPaths...) {
		if err := checkMXCRequestPath("grant", p); err != nil {
			return nil, err
		}
		if isVolumeRoot(p) {
			return nil, usagef("refusing a volume-root MXC grant %q", p)
		}
	}
	if workerPath != "" {
		if err := checkMXCRequestPath("worker", workerPath); err != nil {
			return nil, err
		}
		if isVolumeRoot(workerPath) {
			return nil, usagef("refusing a volume-root MXC worker path %q", workerPath)
		}
		if info, err := os.Stat(workerPath); err != nil {
			return nil, usagef("MXC worker executable %q: %v", workerPath, err)
		} else if info.IsDir() {
			return nil, usagef("MXC worker path %q is a directory", workerPath)
		}
	}
	if err := checkMXCRequestPath("cwd", cfg.Cwd); err != nil {
		return nil, err
	}
	if !mxcCwdAllowed(cfg.Cwd, cfg.Paths, cfg.ReadPaths) {
		return nil, usagef("MXC cwd %q is not inside a read-write or read-only grant", cfg.Cwd)
	}
	for _, p := range enumeratePaths {
		if err := checkMXCRequestPath("enumerate", p); err != nil {
			return nil, err
		}
	}
	readonly := append([]string(nil), cfg.ReadPaths...)
	if workerPath != "" && !containsFoldPath(readonly, workerPath) {
		readonly = append(readonly, workerPath)
	}
	var capture *mxcCaptureDenials
	if cfg.shellCaptureOutput != "" {
		if err := checkMXCRequestPath("capture output", cfg.shellCaptureOutput); err != nil {
			return nil, err
		}
		capture = &mxcCaptureDenials{
			Mode:       "block",
			OutputPath: cfg.shellCaptureOutput,
		}
	}

	req := mxcRequest{
		Version:     "1.0.0",
		Containment: "processcontainer",
		Lifecycle: mxcLifecycle{
			DestroyOnExit:  true,
			PreservePolicy: false,
		},
		Process: mxcProcess{
			CommandLine:       mxcCommandLine(cfg.Exec, cfg.Args),
			Cwd:               cfg.Cwd,
			Env:               append([]string(nil), env...),
			InheritDefaultEnv: false,
			Timeout:           0,
		},
		Filesystem: mxcFilesystem{
			ReadwritePaths: append([]string(nil), cfg.Paths...),
			ReadonlyPaths:  readonly,
		},
		Network: mxcNetwork{
			Egress:  mxcNetworkEgress{Default: "allow"},
			Ingress: mxcNetworkIngress{Default: "allow", HostLoopback: "allow"},
		},
		UI: mxcUI{
			Disable:   false,
			Clipboard: "all",
			Injection: true,
		},
		ProcessContainer: mxcProcessContainer{
			Capabilities: []string{"internetClient", "privateNetworkClientServer"},
			Filesystem: &mxcProcessContainerFilesystem{
				EnumeratePaths: enumeratePaths,
			},
			CaptureDenials: capture,
		},
	}
	data, err := json.Marshal(&req)
	if err != nil {
		return nil, fmt.Errorf("marshal MXC request: %w", err)
	}
	return data, nil
}

func containsFoldPath(paths []string, p string) bool {
	clean := filepath.Clean(p)
	for _, q := range paths {
		if strings.EqualFold(filepath.Clean(q), clean) {
			return true
		}
	}
	return false
}

func checkMXCRequestPath(kind, p string) error {
	if p == "" {
		return usagef("MXC %s is empty", kind)
	}
	if !filepath.IsAbs(p) {
		return usagef("MXC %s %q is not fully qualified", kind, p)
	}
	if filepath.Clean(p) != p {
		return usagef("MXC %s %q is not cleaned", kind, p)
	}
	return nil
}

// mxcCommandLine uses the CRT quoting rules that os/exec uses on Windows. The
// program is part of argv[0] because the request has no separate program field.
func mxcCommandLine(program string, args []string) string {
	argv := make([]string, 0, len(args)+1)
	argv = append(argv, program)
	argv = append(argv, args...)
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = syscall.EscapeArg(arg)
	}
	return strings.Join(quoted, " ")
}

type mxcProbeInfo struct {
	Tier     string   `json:"tier"`
	Warnings []string `json:"warnings"`
	Error    string   `json:"error"`
	Probes   struct {
		BaseContainerSupportsEnumeratePaths bool `json:"baseContainerSupportsEnumeratePaths"`
	} `json:"probes"`
}

func parseMXCProbe(data string) (mxcProbeInfo, error) {
	if strings.TrimSpace(data) == "" {
		return mxcProbeInfo{}, fmt.Errorf("MXC probe returned an empty result")
	}
	var info mxcProbeInfo
	if err := json.Unmarshal([]byte(data), &info); err != nil {
		return mxcProbeInfo{}, fmt.Errorf("parse MXC probe result: %w", err)
	}
	if strings.TrimSpace(info.Error) != "" {
		return mxcProbeInfo{}, fmt.Errorf("MXC host rejected the request: %s", info.Error)
	}
	return info, nil
}

type mxcSummary struct {
	dllPath  string
	version  string
	support  string
	warnings []string
}

func printMXCSummary(w io.Writer, cfg *Config, sum mxcSummary) {
	fmt.Fprintf(w, "sbxshell %s\n", versionString())
	fmt.Fprintf(w, "  exec      : %s\n", cfg.Exec)
	if len(cfg.Args) > 0 {
		fmt.Fprintf(w, "  args      : %s\n", strings.Join(cfg.Args, " "))
	}
	fmt.Fprintf(w, "  cwd       : %s\n", cfg.Cwd)
	fmt.Fprintln(w, "  backend   : MXC ProcessContainer")
	fmt.Fprintf(w, "  dll       : %s\n", sum.dllPath)
	fmt.Fprintf(w, "  version   : %s\n", sum.version)
	if sum.support != "" {
		fmt.Fprintf(w, "  support   : %s\n", sum.support)
	}
	fmt.Fprintln(w, "  stdio     : pipe")
	fmt.Fprintln(w, "  hardening : none: no restricted token, DACL, label, sbxshell temp or SID cache")
	fmt.Fprintf(w, "  rw paths  : %s\n", mxcPathList(cfg.Paths))
	fmt.Fprintf(w, "  ro paths  : %s\n", mxcPathList(cfg.ReadPaths))
	fmt.Fprintf(w, "  enumerate : %s\n", mxcPathList(mxcEnumeratePaths(cfg.Paths, cfg.ReadPaths)))
	for _, warning := range sum.warnings {
		fmt.Fprintf(w, "  warning   : %s\n", warning)
	}
}

func mxcPathList(paths []string) string {
	if len(paths) == 0 {
		return "none"
	}
	return strings.Join(paths, "; ")
}

func runMXCSandbox(cfg *Config, stderr io.Writer) (int, error) {
	lib, err := loadMXCLibrary()
	if err != nil {
		return 1, err
	}
	return runMXCSandboxWith(cfg, stderr, lib)
}

func runMXCSandboxWith(cfg *Config, stderr io.Writer, rt mxcRuntime) (int, error) {
	logf := func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }

	request, err := buildMXCRequest(cfg)
	if err != nil {
		return 1, err
	}
	probeJSON, err := rt.Probe(request)
	if err != nil {
		return 1, fmt.Errorf("MXC host support probe: %w", err)
	}
	probe, err := parseMXCProbe(probeJSON)
	if err != nil {
		return 1, err
	}
	if !probe.Probes.BaseContainerSupportsEnumeratePaths {
		return 1, fmt.Errorf("MXC host does not support ProcessContainer directory enumeration (fs_enumerate), which processContainer.filesystem.enumeratePaths requires")
	}
	printMXCSummary(stderr, cfg, mxcSummary{
		dllPath:  rt.Path(),
		version:  rt.Version(),
		support:  probe.Tier,
		warnings: probe.Warnings,
	})
	if cfg.DryRun {
		logf("sbxshell: dry run: MXC preflight and host-support probe passed; not launching %s", cfg.Exec)
		logf("sbxshell: dry run: host support is not a guarantee that MXC will accept every policy detail at spawn time")
		return 0, nil
	}

	code, err := launchMXC(rt, request)
	if cfg.Verbose {
		logf("sbxshell: child exited with code %d", code)
	}
	return code, err
}

func launchMXC(rt mxcRuntime, request []byte) (int, error) {
	return launchMXCWith(rt, request, mxcLaunchOptions{
		stdin:            os.Stdin,
		stdout:           os.Stdout,
		stderr:           os.Stderr,
		closeStdinOnStop: true,
	})
}

type mxcLaunchOptions struct {
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	closeStdinOnStop bool
	metadata         *mxcExitMetadata
}

func launchMXCWith(rt mxcRuntime, request []byte, opts mxcLaunchOptions) (int, error) {
	if opts.stdout == nil {
		opts.stdout = io.Discard
	}
	if opts.stderr == nil {
		opts.stderr = io.Discard
	}
	var child mxcChild
	var err error
	if opts.metadata != nil {
		spawner, ok := rt.(mxcExtendedSpawner)
		if !ok {
			return 1, fmt.Errorf("MXC extended spawn is unavailable, so capture diagnostics cannot be enabled")
		}
		child, err = spawner.SpawnExtended(request, mxcSpawnStdioPipes)
	} else {
		child, err = rt.Spawn(request)
	}
	if err != nil {
		return 1, err
	}

	stdin, err := child.TakeStdin()
	if err != nil {
		_ = child.Free()
		return 1, fmt.Errorf("MXC stdin stream: %w", err)
	}
	stdout, err := child.TakeStdout()
	if err != nil {
		_ = stdin.Free()
		_ = child.Free()
		return 1, fmt.Errorf("MXC stdout stream: %w", err)
	}
	stderr, err := child.TakeStderr()
	if err != nil {
		_ = stdout.Free()
		_ = stdin.Free()
		_ = child.Free()
		return 1, fmt.Errorf("MXC stderr stream: %w", err)
	}

	errCh := make(chan error, 8)
	report := func(err error) {
		if err == nil {
			return
		}
		select {
		case errCh <- err:
		default:
		}
	}

	var stdinStop atomic.Bool
	stdinDone := make(chan struct{})
	var relays sync.WaitGroup
	relays.Add(3)

	go func() {
		defer relays.Done()
		defer close(stdinDone)
		if opts.stdin == nil {
			if err := stdin.Flush(); err != nil {
				report(fmt.Errorf("MXC stdin flush: %w", err))
			}
		} else if err := relayMXCWrite(stdin, opts.stdin, &stdinStop); err != nil && !stdinStop.Load() {
			report(fmt.Errorf("MXC stdin relay: %w", err))
		}
		if err := stdin.Free(); err != nil {
			report(fmt.Errorf("MXC stdin stream free: %w", err))
		}
	}()
	go func() {
		defer relays.Done()
		if err := relayMXCRead(stdout, opts.stdout); err != nil {
			report(fmt.Errorf("MXC stdout relay: %w", err))
		}
		if err := stdout.Free(); err != nil {
			report(fmt.Errorf("MXC stdout stream free: %w", err))
		}
	}()
	go func() {
		defer relays.Done()
		if err := relayMXCRead(stderr, opts.stderr); err != nil {
			report(fmt.Errorf("MXC stderr relay: %w", err))
		}
		if err := stderr.Free(); err != nil {
			report(fmt.Errorf("MXC stderr stream free: %w", err))
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	var (
		cancelSignal bool
		relayErr     error
		killErr      error
		waitErr      error
		fatalErr     error
		terminal     bool
		timedOut     bool
		exitCode     int32
		freedEarly   bool
	)

	for {
		if !cancelSignal && relayErr == nil {
			select {
			case <-sigCh:
				cancelSignal = true
				if err := child.Kill(); err != nil {
					killErr = fmt.Errorf("MXC kill on interrupt: %w", err)
					break
				}
			case err := <-errCh:
				relayErr = err
				if killErr = child.Kill(); killErr != nil {
					killErr = fmt.Errorf("MXC kill after relay failure: %w", killErr)
					break
				}
			default:
			}
			if killErr != nil {
				break
			}
		}

		exit, running, timed, err := child.TryWait()
		if err != nil {
			waitErr = fmt.Errorf("MXC try-wait: %w", err)
			if !cancelSignal && relayErr == nil {
				if killErr = child.Kill(); killErr != nil {
					killErr = fmt.Errorf("MXC kill after wait failure: %w", killErr)
				}
			}
			break
		}
		if !running {
			if opts.metadata != nil {
				// The poll only observes termination. Run the terminal wait so
				// structured output (notably captureDenials metadata) is
				// finalized before the handle is freed.
				if waiter, ok := child.(mxcTerminalWaiter); ok {
					waitExit, waitTimedOut, err := waiter.WaitTerminal()
					if err != nil {
						waitErr = fmt.Errorf("MXC terminal wait: %w", err)
						terminal = true
						break
					}
					exit = waitExit
					timed = waitTimedOut
				}
			}
			exitCode = exit
			timedOut = timed
			terminal = true
			break
		}
		time.Sleep(mxcPollInterval)
	}

	if killErr != nil {
		// Kill failed, so the child may still own the streams. Freeing the
		// sandbox is the last available way to stop it; without that the
		// relay goroutines could wait forever on a live child.
		if err := child.Free(); err != nil {
			fatalErr = fmt.Errorf("MXC sandbox free after kill failure: %w", err)
		} else {
			freedEarly = true
		}
	}

	select {
	case <-stdinDone:
	default:
		stdinStop.Store(true)
		if opts.closeStdinOnStop {
			// Closing this process's stdin is safe only for the
			// run-to-completion launcher: the relay is the only reader left.
			_ = os.Stdin.Close()
		}
	}
	relays.Wait()

	for {
		select {
		case err := <-errCh:
			if fatalErr == nil {
				fatalErr = err
			}
		default:
			goto drained
		}
	}
drained:

	if opts.metadata != nil {
		opts.metadata.Read = true
		if reader, ok := child.(mxcMetadataReader); ok && !freedEarly {
			opts.metadata.OutputJSON, opts.metadata.OutputErr = reader.OutputMetadata()
			opts.metadata.WarningsJSON, opts.metadata.WarningsErr = reader.Warnings()
		} else {
			opts.metadata.OutputErr = fmt.Errorf("MXC output metadata is unavailable")
			opts.metadata.WarningsErr = fmt.Errorf("MXC warnings metadata is unavailable")
		}
	}

	if !freedEarly {
		if err := child.Free(); err != nil && fatalErr == nil {
			fatalErr = fmt.Errorf("MXC sandbox free: %w", err)
		}
	}

	if waitErr != nil {
		return 1, waitErr
	}
	if fatalErr != nil {
		return 1, fatalErr
	}
	if killErr != nil {
		return 1, killErr
	}
	if timestampErr := mxcTerminalError(terminal, timedOut); timestampErr != nil && !cancelSignal && relayErr == nil {
		return 1, timestampErr
	}
	if cancelSignal {
		return mxcCancelledExitCode, nil
	}
	if relayErr != nil {
		return 1, relayErr
	}
	if timedOut {
		return 1, fmt.Errorf("MXC reported a timeout even though the request timeout is 0")
	}
	return int(exitCode), nil
}

func mxcTerminalError(terminal, timedOut bool) error {
	if !terminal {
		return fmt.Errorf("MXC child did not reach a terminal state")
	}
	if timedOut {
		return fmt.Errorf("MXC child timed out even though the request timeout is 0")
	}
	return nil
}

func relayMXCRead(src mxcReadStream, dst io.Writer) error {
	buf := make([]byte, mxcRelayBufferSize)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if werr := writeAll(dst, buf[:n]); werr != nil {
				return werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
}

func relayMXCWrite(dst mxcWriteStream, src io.Reader, stop *atomic.Bool) error {
	buf := make([]byte, mxcRelayBufferSize)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if stop.Load() {
				return nil
			}
			written := 0
			for written < n {
				wn, werr := dst.Write(buf[written:n])
				if werr != nil {
					return werr
				}
				if wn == 0 {
					return io.ErrShortWrite
				}
				written += wn
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if stop.Load() {
					return nil
				}
				return dst.Flush()
			}
			if stop.Load() {
				return nil
			}
			return err
		}
	}
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
