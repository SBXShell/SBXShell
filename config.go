package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"sbxshell/shell"
)

// Integrity is a Windows mandatory integrity level for the child process and
// for the sandbox paths.
type Integrity string

const (
	// IntegrityNone means "leave this alone": no token change, no relabeling.
	// It is only meaningful for the label level.
	IntegrityNone Integrity = "none"
	// IntegrityMedium is the default: for the child it means "keep the caller's
	// level", for a label it means "restore the normal label".
	IntegrityMedium Integrity = "medium"
	// IntegrityLow is Low (S-1-16-4096).
	IntegrityLow Integrity = "low"
	// IntegrityHigh is High (S-1-16-12288). Raising a token needs
	// SeTcbPrivilege, raising a label needs SeRelabelPrivilege, so this normally
	// only works for SYSTEM.
	IntegrityHigh Integrity = "high"
)

// sid returns the well-known SID of the level, or "" when there is none.
func (i Integrity) sid() string {
	switch i {
	case IntegrityMedium:
		return "S-1-16-8192"
	case IntegrityLow:
		return "S-1-16-4096"
	case IntegrityHigh:
		return "S-1-16-12288"
	}
	return ""
}

// valid reports whether the level names a real integrity level, so "none" is
// not valid here.
func (i Integrity) valid() bool { return i.sid() != "" }

// touchesToken reports whether the child token's integrity level must be
// written. Medium keeps whatever level the caller already has.
func (i Integrity) touchesToken() bool {
	return i == IntegrityLow || i == IntegrityHigh
}

// labelsObjects reports whether applying this level writes a label. Medium
// counts, because relabeling an object to Medium is how a Low label is undone.
func (i Integrity) labelsObjects() bool { return i.valid() }

// guarded reports whether changing objects to this level is destructive enough
// to need the safety checks. Medium only restores the default.
func (i Integrity) guarded() bool {
	return i == IntegrityLow || i == IntegrityHigh
}

// StdioMode selects how the child's standard streams are wired to ours.
type StdioMode string

const (
	// StdioAuto inherits the console handles when we have a console, and falls
	// back to pipes otherwise.
	StdioAuto StdioMode = "auto"
	// StdioInherit passes our own handles straight through. Full console
	// behaviour (line editing, Ctrl+C to the child), no output buffering.
	StdioInherit StdioMode = "inherit"
	// StdioPipe relays through pipes owned by this process. Works without a
	// console, but the child sees a pipe instead of a console.
	StdioPipe StdioMode = "pipe"
)

func (m StdioMode) valid() bool {
	return m == StdioAuto || m == StdioInherit || m == StdioPipe
}

// Config is the JSON configuration file. All fields are optional; the CLI
// overrides the file, and the defaults below apply last.
type Config struct {
	Exec  string   `json:"exec"`
	Args  []string `json:"args"`
	Cwd   string   `json:"cwd"`
	Paths []string `json:"paths"`

	// MXC selects the Microsoft Execution Containers ProcessContainer backend.
	// The boolean form is intentional: there is no path value.
	MXC bool `json:"mxc"`
	// ReadPaths are read-only grants in MXC mode. They are rejected when MXC is
	// not selected.
	ReadPaths []string `json:"read_paths"`

	// Integrity is the integrity level of the child process: "medium" (default),
	// "low" or "high". It never changes the integrity label of the paths; that
	// is Label.Level.
	Integrity string `json:"integrity"`
	// Recursive forces a rewrite of each directory root's label/ACL so Windows
	// re-propagates inheritance to the existing children. It does not walk them.
	Recursive bool `json:"recursive"`
	// Stdio is "auto" (default), "inherit" or "pipe".
	Stdio string `json:"stdio"`

	// SidCache is the JSON file that records the capability SID chosen for each
	// path. Empty means %ProgramData%\sbxshell\SIDCache.json.
	SidCache string `json:"sidcache"`

	Env        EnvConfig        `json:"env"`
	Temp       TempConfig       `json:"temp"`
	Token      TokenConfig      `json:"token"`
	Job        JobConfig        `json:"job"`
	Label      LabelConfig      `json:"label"`
	Capability CapabilityConfig `json:"capability"`

	Verbose bool `json:"verbose"`
	DryRun  bool `json:"dry_run"`

	// ShellBanner controls the :shell: startup help block (default true).
	ShellBanner *bool `json:"shell_banner"`
	// ShellDenials selects the :shell: denial diagnostics mode: "hints"
	// (default) or "capture" (per-command transient capture files).
	ShellDenials string `json:"shell_denials"`

	// Targets and Warnings are derived by finalize; they are never read from
	// or written to the JSON file.
	Targets  []Target `json:"-"`
	Warnings []string `json:"-"`

	// argsGiven records that args was supplied, even if it expanded to nothing.
	argsGiven bool
	// shellCaptureOutput is the per-command capture document path for the
	// shell runner. It is internal and never read from the JSON file.
	shellCaptureOutput string
}

// EnvConfig controls the child's environment block.
type EnvConfig struct {
	// Inherit starts from this process's environment (default true).
	Inherit *bool `json:"inherit"`
	// Set adds or overrides variables.
	Set map[string]string `json:"set"`
	// Unset removes variables (case-insensitive).
	Unset []string `json:"unset"`
}

// TempConfig controls the private temp directory handed to the child.
type TempConfig struct {
	// Enabled creates a temp directory and points TEMP/TMP at it (default true).
	Enabled *bool `json:"enabled"`
	// Dir overrides the generated location.
	Dir string `json:"dir"`
}

// TokenConfig controls how the restricted token is derived.
type TokenConfig struct {
	// DisableMaxPrivilege strips all privileges but SeChangeNotifyPrivilege
	// (default true).
	DisableMaxPrivilege *bool `json:"disable_max_privilege"`
	// RestrictedSids additionally require these SIDs to grant access (a
	// second access check). Empty by default.
	RestrictedSids []string `json:"restricted_sids"`
	// DenyOnlySids keep these SIDs as deny-only groups.
	DenyOnlySids []string `json:"deny_only_sids"`
	// SandboxInert marks the token inert for Software Restriction Policies.
	SandboxInert bool `json:"sandbox_inert"`
}

// JobConfig controls the job object that owns the child tree.
type JobConfig struct {
	// KillOnExit terminates every process in the job when sbxshell exits
	// (default true).
	KillOnExit *bool `json:"kill_on_exit"`
}

// LabelConfig controls the integrity labels written onto the sandbox paths.
type LabelConfig struct {
	// Level is the label applied to the paths: "none" (default, leave them
	// alone), "medium" (restore the normal label), "low" or "high".
	Level string `json:"level"`
}

// CapabilityConfig controls the per-path write allowlist.
//
// With a "low" label the child token becomes write-restricted: every write must
// also be allowed by a capability SID that appears only on the granted paths.
// The label alone only stops a Low process from writing *up*; the allowlist is
// what stops it writing across to another Low directory it does not own.
type CapabilityConfig struct {
	// Enabled installs the allowlist whenever the label level is low or medium
	// (default true). Set false to get a plain integrity label.
	Enabled *bool `json:"enabled"`
}

// usageError marks a problem with the invocation rather than the environment.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error {
	return &usageError{msg: fmt.Sprintf(format, a...)}
}

// loadConfig reads and strictly decodes a JSON config file.
func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, usagef("parse config %s: %v", path, err)
	}
	if dec.More() {
		return nil, usagef("parse config %s: unexpected data after the JSON object", path)
	}
	return &c, nil
}

// overrides carries CLI flag values on top of a (possibly absent) config file.
type overrides struct {
	paths          []string
	readPaths      []string
	exec           string
	args           string
	argsSet        bool
	cwd            string
	stdio          string
	integrity      string
	label          string
	sidCache       string
	temp           string
	mxc            bool
	mxcSet         bool
	recursive      bool
	verbose        bool
	dryRun         bool
	shellBanner    bool
	shellBannerSet bool
	shellDenials   string
	extraArgs      []string
}

// buildConfig merges the config file with CLI overrides, applies defaults and
// validates the result.
func buildConfig(cfgPath string, ov overrides) (*Config, error) {
	cfg := &Config{}
	if cfgPath != "" {
		loaded, err := loadConfig(cfgPath)
		if err != nil {
			return nil, err
		}
		cfg = loaded
	}

	if ov.exec != "" {
		cfg.Exec = ov.exec
	}
	if ov.argsSet {
		cfg.Args = SplitArgs(ov.args)
	}
	if ov.cwd != "" {
		cfg.Cwd = ov.cwd
	}
	if len(ov.paths) > 0 {
		cfg.Paths = append(cfg.Paths, ov.paths...)
	}
	if len(ov.readPaths) > 0 {
		cfg.ReadPaths = append(cfg.ReadPaths, ov.readPaths...)
	}
	if ov.mxcSet {
		cfg.MXC = ov.mxc
	}
	if ov.integrity != "" {
		cfg.Integrity = ov.integrity
	}
	if ov.label != "" {
		cfg.Label.Level = ov.label
	}
	if ov.sidCache != "" {
		cfg.SidCache = ov.sidCache
	}
	if ov.stdio != "" {
		cfg.Stdio = ov.stdio
	}
	if ov.temp != "" {
		cfg.Temp.Dir = ov.temp
	}
	if ov.recursive {
		cfg.Recursive = true
	}
	if ov.verbose {
		cfg.Verbose = true
	}
	if ov.dryRun {
		cfg.DryRun = true
	}
	if ov.shellBannerSet {
		value := ov.shellBanner
		cfg.ShellBanner = &value
	}
	if ov.shellDenials != "" {
		cfg.ShellDenials = ov.shellDenials
	}
	cfg.argsGiven = ov.argsSet || len(cfg.Args) > 0
	cfg.Args = append(cfg.Args, ov.extraArgs...)

	if err := cfg.finalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) finalize() error {
	c.Exec = strings.TrimSpace(c.Exec)
	if c.Exec == "" {
		return usagef(`no command to run: pass -exec <program> or set "exec" in the config file`)
	}

	if c.Integrity == "" {
		c.Integrity = string(IntegrityMedium)
	}
	level := Integrity(strings.ToLower(c.Integrity))
	if !level.valid() {
		return usagef("invalid integrity %q: want medium, low or high", c.Integrity)
	}
	c.Integrity = string(level)

	if c.Label.Level == "" {
		c.Label.Level = string(IntegrityNone)
	}
	labelLevel := Integrity(strings.ToLower(c.Label.Level))
	if labelLevel != IntegrityNone && !labelLevel.valid() {
		return usagef("invalid label level %q: want none, medium, low or high", c.Label.Level)
	}
	c.Label.Level = string(labelLevel)

	if c.Stdio == "" {
		c.Stdio = string(StdioAuto)
	}
	mode := StdioMode(strings.ToLower(c.Stdio))
	if !mode.valid() {
		return usagef("invalid stdio %q: want auto, inherit or pipe", c.Stdio)
	}
	c.Stdio = string(mode)

	if c.Exec == shell.ExecName {
		if !c.MXC {
			return usagef("-exec %s requires -mxc", shell.ExecName)
		}
		if c.argsGiven || len(c.Args) > 0 {
			return usagef("-exec %s does not accept -args; type command lines at the shell prompt", shell.ExecName)
		}
		if mode == StdioInherit {
			return usagef("-exec %s cannot inherit the console: pass -stdio pipe or auto", shell.ExecName)
		}
		c.Stdio = string(StdioPipe)
		mode = StdioPipe
	}

	if c.ShellDenials == "" {
		c.ShellDenials = "hints"
	}
	denials := strings.ToLower(strings.TrimSpace(c.ShellDenials))
	switch denials {
	case "hints", "capture":
		c.ShellDenials = denials
	default:
		return usagef("invalid shell_denials %q: want hints or capture", c.ShellDenials)
	}
	if c.ShellDenials == "capture" && c.Exec != shell.ExecName {
		return usagef(`shell_denials "capture" requires -exec %s`, shell.ExecName)
	}

	if c.SidCache != "" {
		abs, err := filepath.Abs(c.SidCache)
		if err != nil {
			return usagef("sidcache %q: %v", c.SidCache, err)
		}
		c.SidCache = filepath.Clean(abs)
	}

	// Environment variable names must be usable.
	for name := range c.Env.Set {
		if name == "" || strings.ContainsRune(name, '=') {
			return usagef("invalid environment variable name %q", name)
		}
	}
	for _, name := range c.Env.Unset {
		if name == "" || strings.ContainsRune(name, '=') {
			return usagef("invalid environment variable name %q to unset", name)
		}
	}

	if c.MXC {
		if err := c.validateMXCConflicts(level, labelLevel, mode, hasConsole()); err != nil {
			return err
		}
	} else if len(c.ReadPaths) > 0 {
		return usagef(`read paths require -mxc: pass -mxc or remove -readpath / "read_paths"`)
	}

	if len(c.Paths) == 0 {
		if !c.MXC || len(c.ReadPaths) == 0 {
			if c.MXC {
				return usagef(`no sandbox path: pass -path <dir|file> or -readpath <dir|file> (repeatable)`)
			}
			return usagef(`no sandbox path: pass -path <dir|file> (repeatable) or set "paths" in the config file`)
		}
	}
	paths, err := normalizePaths(c.Paths)
	if err != nil {
		return err
	}
	c.Paths = paths
	readPaths, err := normalizePaths(c.ReadPaths)
	if err != nil {
		return err
	}
	c.ReadPaths = readPaths

	c.Targets = nil
	c.Warnings = nil
	for _, p := range c.Paths {
		info, err := os.Stat(p)
		if err != nil {
			return usagef("sandbox path %q: %v", p, err)
		}
		target := Target{Path: p, IsDir: info.IsDir()}
		c.Targets = append(c.Targets, target)

		if c.MXC {
			continue
		}
		warn, err := checkTargetSafety(target, labelLevel)
		if err != nil {
			return err
		}
		if warn != "" {
			c.Warnings = append(c.Warnings, warn)
		}
	}
	for _, p := range c.ReadPaths {
		if _, err := os.Stat(p); err != nil {
			return usagef("read path %q: %v", p, err)
		}
	}

	// Land in the first directory path by default: that is what a user asking
	// for a sandboxed shell in a folder expects. MXC must not fall back to the
	// system drive: its default cwd is not sbxshell's.
	if c.Cwd == "" && len(c.Targets) > 0 && c.Targets[0].IsDir {
		c.Cwd = c.Targets[0].Path
	}
	if c.Cwd != "" {
		abs, err := filepath.Abs(c.Cwd)
		if err != nil {
			return usagef("cwd %q: %v", c.Cwd, err)
		}
		abs = filepath.Clean(abs)
		info, err := os.Stat(abs)
		if err != nil {
			return usagef("cwd %q: %v", abs, err)
		}
		if !info.IsDir() {
			return usagef("cwd %q is not a directory", abs)
		}
		c.Cwd = abs
	}

	if c.Temp.Dir != "" {
		abs, err := filepath.Abs(c.Temp.Dir)
		if err != nil {
			return usagef("temp dir %q: %v", c.Temp.Dir, err)
		}
		c.Temp.Dir = filepath.Clean(abs)
	}

	if c.MXC {
		if err := c.validateMXCPaths(); err != nil {
			return err
		}
	}

	return nil
}

// normalizePaths makes every path absolute, cleans it, and drops duplicates
// (Windows paths compare case-insensitively).
func normalizePaths(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, usagef("empty sandbox path")
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, usagef("sandbox path %q: %v", raw, err)
		}
		abs = filepath.Clean(abs)
		key := strings.ToLower(abs)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, abs)
	}
	return out, nil
}

// Level returns the parsed integrity level of the child process.
func (c *Config) Level() Integrity { return Integrity(c.Integrity) }

// LabelLevel returns the parsed integrity label applied to the sandbox paths.
func (c *Config) LabelLevel() Integrity { return Integrity(c.Label.Level) }

func (c *Config) disableMaxPrivilege() bool {
	return c.Token.DisableMaxPrivilege == nil || *c.Token.DisableMaxPrivilege
}

func (c *Config) inheritEnv() bool { return c.Env.Inherit == nil || *c.Env.Inherit }

func (c *Config) shellBannerEnabled() bool {
	return c.ShellBanner == nil || *c.ShellBanner
}

func (c *Config) tempEnabled() bool { return c.Temp.Enabled == nil || *c.Temp.Enabled }

func (c *Config) killOnExit() bool { return c.Job.KillOnExit == nil || *c.Job.KillOnExit }

// capabilityEnabled reports whether the allowlist feature is switched on. It is
// on by default: the allowlist is what turns "a Low process" into "a Low process
// that may write only these paths".
func (c *Config) capabilityEnabled() bool {
	return c.Capability.Enabled == nil || *c.Capability.Enabled
}

// capabilityActive reports whether a capability identity is involved at all.
// Only "low" (install the allowlist) and "medium" (remove it again) need one;
// "none" and "high" never do.
func (c *Config) capabilityActive() bool {
	if !c.capabilityEnabled() {
		return false
	}
	switch c.LabelLevel() {
	case IntegrityLow, IntegrityMedium:
		return true
	}
	return false
}

// writeRestricted reports whether the child token must carry the capability SIDs
// as restricting SIDs. That is what confines writes: with WRITE_RESTRICTED the
// kernel runs the write access check twice, and the second pass only succeeds
// where an allow ACE names one of these SIDs.
func (c *Config) writeRestricted() bool {
	return c.capabilityActive() && c.LabelLevel() == IntegrityLow
}

// checkTargetSafety refuses paths whose relabeling would be catastrophic and
// warns about the merely risky ones. Relabeling an object to Low lets *any*
// Low-integrity process write to it, so a typo must not be able to demote a
// system tree. Medium only restores the default label, so it is never guarded.
func checkTargetSafety(t Target, level Integrity) (warning string, err error) {
	if !level.guarded() {
		return "", nil
	}
	if isVolumeRoot(t.Path) {
		return "", usagef("refusing to relabel filesystem root %q: pass a specific directory", t.Path)
	}
	for _, root := range protectedRoots() {
		if isSameOrAncestor(t.Path, root) {
			return "", usagef("refusing to relabel %q: it contains the system location %q", t.Path, root)
		}
	}
	for _, root := range userRoots() {
		if isSameOrAncestor(t.Path, root) {
			return fmt.Sprintf("%q is (or contains) %q: relabeling it to %s lets every %s-integrity process write there", t.Path, root, level, level), nil
		}
	}
	return "", nil
}

// isVolumeRoot reports whether p is a drive root (C:\) or a UNC share root.
func isVolumeRoot(p string) bool {
	vol := filepath.VolumeName(p)
	if vol == "" {
		return false
	}
	rest := strings.Trim(strings.TrimPrefix(p, vol), `\/`)
	return rest == ""
}

// isSameOrAncestor reports whether ancestor is p itself or contains p.
func isSameOrAncestor(ancestor, p string) bool {
	a := strings.TrimRight(ancestor, `\/`)
	q := strings.TrimRight(p, `\/`)
	if strings.EqualFold(a, q) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(q), strings.ToLower(a)+`\`)
}

// protectedRoots are locations that must never be demoted to a lower integrity
// level (and neither must their ancestors).
func protectedRoots() []string {
	var roots []string
	for _, name := range []string{"SystemRoot", "windir", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "ProgramData"} {
		if v := os.Getenv(name); v != "" {
			roots = append(roots, v)
		}
	}
	roots = append(roots, `C:\Windows`, `C:\Users`)
	return dedupeFold(roots)
}

// userRoots are locations that are legal to relabel but expose the user's data
// to every low-integrity process, so they produce a warning.
func userRoots() []string {
	var roots []string
	for _, name := range []string{"USERPROFILE", "LOCALAPPDATA", "APPDATA", "TEMP", "TMP"} {
		if v := os.Getenv(name); v != "" {
			roots = append(roots, v)
		}
	}
	return dedupeFold(roots)
}

func dedupeFold(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		k := strings.ToLower(filepath.Clean(s))
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, filepath.Clean(s))
	}
	sort.Strings(out)
	return out
}
