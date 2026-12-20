package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitArgs(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"empty", "", nil},
		{"blanks", "   \t ", nil},
		{"simple", "xxx --some -args 123", []string{"xxx", "--some", "-args", "123"}},
		{"quoted", `-user "a b"`, []string{"-user", "a b"}},
		{"escaped quote", `-msg "he said \"hi\""`, []string{"-msg", `he said "hi"`}},
		{"backslash path", `-p C:\a\b.txt`, []string{"-p", `C:\a\b.txt`}},
		{"escaped closing quote", `-p "C:\a\b\"`, []string{"-p", `C:\a\b"`}}, // trailing \" is a literal quote
		{"empty arg", `a "" b`, []string{"a", "", "b"}},
		{"trailing spaces", "a b   ", []string{"a", "b"}},
		{"quoted whole", `"C:\Program Files\x\y.exe"`, []string{`C:\Program Files\x\y.exe`}},
		{"double backslash quote", `a "b\\" c`, []string{"a", `b\`, "c"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitArgs(tc.in)
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("SplitArgs(%q) = %#v, want empty", tc.in, got)
				}
				return
			}
			if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
				t.Fatalf("SplitArgs(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSplitArgsUnbalancedQuoteKeepsContent(t *testing.T) {
	got := SplitArgs(`a "b c`)
	if strings.Join(got, "|") != "a|b c" {
		t.Fatalf("got %#v", got)
	}
}

func TestNormalizePaths(t *testing.T) {
	dir := t.TempDir()
	withDot := filepath.Join(dir, ".", "sub")
	os.MkdirAll(withDot, 0o755)

	got, err := normalizePaths([]string{dir, withDot, dir, "  " + dir + "  "})
	if err != nil {
		t.Fatalf("normalizePaths: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %#v, want 2 unique paths", got)
	}
	for _, p := range got {
		if !filepath.IsAbs(p) {
			t.Fatalf("%q is not absolute", p)
		}
	}
}

func TestNormalizePathsEmpty(t *testing.T) {
	if _, err := normalizePaths([]string{"  "}); err == nil {
		t.Fatal("expected an error for a blank path")
	}
}

func TestBuildConfigDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := buildConfig("", overrides{paths: []string{dir}, exec: "cmd.exe"})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if cfg.Integrity != string(IntegrityMedium) {
		t.Fatalf("integrity = %q, want medium", cfg.Integrity)
	}
	if cfg.Label.Level != string(IntegrityNone) {
		t.Fatalf("label level = %q, want none: -integrity must not label paths", cfg.Label.Level)
	}
	if cfg.Stdio != string(StdioAuto) {
		t.Fatalf("stdio = %q, want auto", cfg.Stdio)
	}
	if !cfg.inheritEnv() || !cfg.tempEnabled() || !cfg.killOnExit() || !cfg.disableMaxPrivilege() {
		t.Fatal("boolean defaults should all be true")
	}
	if cfg.Cwd != dir {
		t.Fatalf("cwd = %q, want the first directory path %q", cfg.Cwd, dir)
	}
	if len(cfg.Targets) != 1 || !cfg.Targets[0].IsDir {
		t.Fatalf("targets = %#v", cfg.Targets)
	}
}

func TestBuildConfigOverrides(t *testing.T) {
	dir := t.TempDir()
	cfg, err := buildConfig("", overrides{
		paths:     []string{dir},
		exec:      "cmd.exe",
		args:      "/k echo hi",
		argsSet:   true,
		integrity: "LOW",
		stdio:     "pipe",
		extraArgs: []string{"tail"},
	})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if cfg.Integrity != string(IntegrityLow) {
		t.Fatalf("integrity = %q, want low (case-insensitive)", cfg.Integrity)
	}
	// -integrity is about the process only; it must never imply relabeling.
	if cfg.Label.Level != string(IntegrityNone) {
		t.Fatalf("label level = %q, want none", cfg.Label.Level)
	}
	if cfg.Stdio != string(StdioPipe) {
		t.Fatalf("stdio = %q", cfg.Stdio)
	}
	want := []string{"/k", "echo", "hi", "tail"}
	if strings.Join(cfg.Args, "|") != strings.Join(want, "|") {
		t.Fatalf("args = %#v, want %#v", cfg.Args, want)
	}
}

func TestBuildConfigLabelIsIndependent(t *testing.T) {
	dir := t.TempDir()
	cfg, err := buildConfig("", overrides{
		paths:     []string{dir},
		exec:      "cmd.exe",
		integrity: "low",
		label:     "low",
	})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if cfg.Level() != IntegrityLow || cfg.LabelLevel() != IntegrityLow {
		t.Fatalf("process=%q label=%q, want both low", cfg.Integrity, cfg.Label.Level)
	}

	// A process level without a label level, and the other way round, are both
	// legal and stay separate.
	cfg, err = buildConfig("", overrides{paths: []string{dir}, exec: "cmd.exe", label: "low"})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if cfg.Level() != IntegrityMedium || cfg.LabelLevel() != IntegrityLow {
		t.Fatalf("process=%q label=%q, want medium process and low label", cfg.Integrity, cfg.Label.Level)
	}

	cfg, err = buildConfig("", overrides{paths: []string{dir}, exec: "cmd.exe", label: "MEDIUM"})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if cfg.LabelLevel() != IntegrityMedium {
		t.Fatalf("label = %q, want medium (case-insensitive)", cfg.Label.Level)
	}
}

func TestBuildConfigArgsAppendWithoutDashArgs(t *testing.T) {
	dir := t.TempDir()
	cfg, err := buildConfig("", overrides{paths: []string{dir}, exec: "cmd.exe", extraArgs: []string{"/c", "dir"}})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if strings.Join(cfg.Args, "|") != "/c|dir" {
		t.Fatalf("args = %#v", cfg.Args)
	}
}

func TestBuildConfigShellOptions(t *testing.T) {
	dir := t.TempDir()
	cfg, err := buildConfig("", overrides{
		paths:  []string{dir},
		exec:   ":shell:",
		mxc:    true,
		mxcSet: true,
	})
	if err != nil {
		t.Fatalf("buildConfig shell defaults: %v", err)
	}
	if cfg.ShellDenials != "hints" {
		t.Fatalf("shell_denials default = %q, want hints", cfg.ShellDenials)
	}
	if !cfg.shellBannerEnabled() {
		t.Fatal("shell banner should default to on")
	}
	if cfg.Stdio != string(StdioPipe) {
		t.Fatalf("shell stdio = %q, want pipe", cfg.Stdio)
	}

	cfg, err = buildConfig("", overrides{
		paths:          []string{dir},
		exec:           ":shell:",
		mxc:            true,
		mxcSet:         true,
		shellBanner:    false,
		shellBannerSet: true,
		shellDenials:   "CAPTURE",
	})
	if err != nil {
		t.Fatalf("buildConfig shell capture: %v", err)
	}
	if cfg.shellBannerEnabled() || cfg.ShellDenials != "capture" {
		t.Fatalf("shell banner=%v denials=%q", cfg.shellBannerEnabled(), cfg.ShellDenials)
	}
}

func TestConfigFileShellOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
	  "exec": ":shell:",
	  "mxc": true,
	  "paths": [` + quoteJSON(dir) + `],
	  "shell_banner": false,
	  "shell_denials": "capture"
	}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := buildConfig(path, overrides{})
	if err != nil {
		t.Fatalf("buildConfig shell config file: %v", err)
	}
	if cfg.shellBannerEnabled() || cfg.ShellDenials != "capture" {
		t.Fatalf("config shell options = banner %v denials %q", cfg.shellBannerEnabled(), cfg.ShellDenials)
	}
}

func TestBuildConfigShellErrors(t *testing.T) {
	dir := t.TempDir()
	base := overrides{paths: []string{dir}, exec: ":shell:", mxc: true, mxcSet: true}
	with := func(change func(*overrides)) overrides {
		value := base
		change(&value)
		return value
	}
	tests := []struct {
		name string
		ov   overrides
	}{
		{"shell without mxc", with(func(o *overrides) { o.mxc = false })},
		{"shell with args", with(func(o *overrides) { o.args = "dir"; o.argsSet = true })},
		{"shell with inherit", with(func(o *overrides) { o.stdio = "inherit" })},
		{"capture with cmd", overrides{paths: []string{dir}, exec: "cmd.exe", shellDenials: "capture"}},
		{"bad denials mode", with(func(o *overrides) { o.shellDenials = "bogus" })},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := buildConfig("", tc.ov); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestBuildConfigErrors(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		ov   overrides
	}{
		{"no exec", overrides{paths: []string{dir}}},
		{"no paths", overrides{exec: "cmd.exe"}},
		{"bad integrity", overrides{exec: "cmd.exe", paths: []string{dir}, integrity: "untrusted"}},
		{"integrity none", overrides{exec: "cmd.exe", paths: []string{dir}, integrity: "none"}},
		{"bad label", overrides{exec: "cmd.exe", paths: []string{dir}, label: "untrusted"}},
		{"bad stdio", overrides{exec: "cmd.exe", paths: []string{dir}, stdio: "tty"}},
		{"missing path", overrides{exec: "cmd.exe", paths: []string{filepath.Join(dir, "nope")}}},
		{"root path", overrides{exec: "cmd.exe", paths: []string{`C:\`}, label: "low"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildConfig("", tc.ov)
			if err == nil {
				t.Fatal("expected an error")
			}
			var ue *usageError
			if !asUsage(err, &ue) {
				t.Fatalf("error %v should be a usage error", err)
			}
		})
	}
}

func asUsage(err error, target **usageError) bool {
	ue, ok := err.(*usageError)
	if ok {
		*target = ue
	}
	return ok
}

func TestConfigFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
	  "exec": "cmd.exe",
	  "args": ["/k"],
	  "paths": [` + quoteJSON(dir) + `],
	  "integrity": "low",
	  "env": {"inherit": false, "set": {"FOO": "bar"}, "unset": ["BAZ"]},
	  "temp": {"enabled": false},
	  "job": {"kill_on_exit": false}
	}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := buildConfig(path, overrides{})
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	if cfg.Exec != "cmd.exe" || cfg.Integrity != "low" {
		t.Fatalf("unexpected config: %#v", cfg)
	}
	if cfg.inheritEnv() || cfg.tempEnabled() || cfg.killOnExit() {
		t.Fatal("explicit false values were not applied")
	}
	if cfg.Env.Set["FOO"] != "bar" || len(cfg.Env.Unset) != 1 {
		t.Fatalf("env = %#v", cfg.Env)
	}
}

func TestConfigFileRejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"exec":"cmd.exe","paths":[` + quoteJSON(dir) + `],"typo":true}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildConfig(path, overrides{}); err == nil {
		t.Fatal("expected an error for an unknown field")
	}
}

func quoteJSON(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestCheckTargetSafety(t *testing.T) {
	if _, err := checkTargetSafety(Target{Path: `C:\`, IsDir: true}, IntegrityLow); err == nil {
		t.Fatal("volume root must be refused when labeling low")
	}
	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		if _, err := checkTargetSafety(Target{Path: sysRoot, IsDir: true}, IntegrityLow); err == nil {
			t.Fatalf("%s must be refused", sysRoot)
		}
	}
	// Medium restores the default label and none does nothing, so neither is
	// guarded: the destructive direction is what needs the checks.
	for _, level := range []Integrity{IntegrityNone, IntegrityMedium} {
		if _, err := checkTargetSafety(Target{Path: `C:\`, IsDir: true}, level); err != nil {
			t.Fatalf("%s should not guard: %v", level, err)
		}
	}
	// the user profile is allowed but warns.
	if profile := os.Getenv("USERPROFILE"); profile != "" {
		warn, err := checkTargetSafety(Target{Path: profile, IsDir: true}, IntegrityLow)
		if err != nil {
			t.Fatalf("profile should be allowed: %v", err)
		}
		if warn == "" {
			t.Fatal("expected a warning for relabeling the user profile")
		}
	}
}

func TestLabelSDDL(t *testing.T) {
	if got := labelSDDL(IntegrityLow, true); got != "S:(ML;OICI;NW;;;S-1-16-4096)" {
		t.Fatalf("dir SDDL = %q", got)
	}
	if got := labelSDDL(IntegrityLow, false); got != "S:(ML;;NW;;;S-1-16-4096)" {
		t.Fatalf("file SDDL = %q", got)
	}
	if got := labelSDDL(IntegrityHigh, true); !strings.Contains(got, "S-1-16-12288") {
		t.Fatalf("high SDDL = %q", got)
	}
}

func TestIntegrityProperties(t *testing.T) {
	// Medium keeps the caller's token level but is a real label value: it is how
	// a Low label gets restored.
	if IntegrityMedium.touchesToken() || IntegrityMedium.guarded() {
		t.Fatal("medium must not touch the token and must not be guarded")
	}
	if !IntegrityMedium.labelsObjects() {
		t.Fatal("medium is a valid label value")
	}
	if IntegrityNone.labelsObjects() || IntegrityNone.touchesToken() || IntegrityNone.valid() {
		t.Fatal("none must mean no change at all")
	}
	for _, lvl := range []Integrity{IntegrityLow, IntegrityHigh} {
		if !lvl.touchesToken() || !lvl.labelsObjects() || !lvl.guarded() {
			t.Fatalf("%s must touch token, label objects and be guarded", lvl)
		}
		if !lvl.valid() {
			t.Fatalf("%s should be valid", lvl)
		}
	}
	if Integrity("untrusted").valid() {
		t.Fatal("untrusted is not a supported level")
	}
}

func TestBuildEnv(t *testing.T) {
	cfg := &Config{}
	cfg.Env.Inherit = boolPtr(false)
	cfg.Env.Set = map[string]string{"FOO": "bar", "Path": `C:\x`}
	cfg.Env.Unset = []string{"systemroot"}

	env := buildEnv(cfg, `C:\tmp\box`)
	joined := strings.Join(env, "\n")

	if !strings.Contains(joined, "FOO=bar") {
		t.Fatal("set variable missing")
	}
	if !strings.Contains(joined, `Path=C:\x`) {
		t.Fatal("case-insensitive override missing")
	}
	if strings.Contains(strings.ToLower(joined), "systemroot=") {
		t.Fatal("unset variable still present")
	}
	if !strings.Contains(joined, `TEMP=C:\tmp\box`) || !strings.Contains(joined, `TMP=C:\tmp\box`) {
		t.Fatalf("temp not redirected:\n%s", joined)
	}
}

func TestBuildEnvInheritsByDefault(t *testing.T) {
	t.Setenv("SBXSHELL_TEST_MARKER", "present")
	env := buildEnv(&Config{}, "")
	if !strings.Contains(strings.Join(env, "\n"), "SBXSHELL_TEST_MARKER=present") {
		t.Fatal("inherited environment is missing")
	}
}

func boolPtr(b bool) *bool { return &b }

// TestRealMainInfoFlagsShortCircuit pins the contract of -help, -license and
// -version: each prints and exits 0 without loading a config, resolving a path,
// building a token or launching anything. The junk arguments in the -license
// case are deliberate — they would be fatal if the flag did not stop first.
func TestRealMainInfoFlagsShortCircuit(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"help", []string{"-help"}, 0, "usage: sbxshell", ""},
		{"h alias", []string{"-h"}, 0, "usage: sbxshell", ""},
		{"help with two dashes", []string{"--help"}, 0, "usage: sbxshell", ""},
		{"license", []string{"-license"}, 0, "Permission is hereby granted", ""},
		{"version", []string{"-version"}, 0, "sbxshell " + versionString(), ""},
		{
			name:       "license ignores the rest of the command line",
			args:       []string{"-license", "-config", `Z:\no such dir\missing.json`, "-exec", "no-such-program.exe", "-path", `Z:\no such dir`, "-integrity", "high"},
			wantCode:   0,
			wantStdout: "Permission is hereby granted",
		},
		{"help wins over license", []string{"-help", "-license"}, 0, "usage: sbxshell", ""},
		{"unknown flag is still a usage error", []string{"-nope"}, 2, "", "not defined"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := realMain(tc.args, &stdout, &stderr); code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr: %s)", code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout does not contain %q:\n%s", tc.wantStdout, stdout.String())
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr does not contain %q:\n%s", tc.wantStderr, stderr.String())
			}
		})
	}
}

// TestLicenseTextIsEmbedded guards the //go:embed: the binary must carry the
// terms it is distributed under, not look them up at run time.
//
// The needles are the substance of the terms, not incidental wording: the MIT
// grant, the warranty disclaimer, the revenue threshold, and the route by which
// an Excluded Entity asks for a commercial license. That route has already moved
// once (an email address became a public issue template), so assert on the
// intake it describes rather than on an address that will drift again.
func TestLicenseTextIsEmbedded(t *testing.T) {
	for _, want := range []string{
		"MIT License",
		"Permission is hereby granted, free of charge",
		"THE SOFTWARE IS PROVIDED \"AS IS\"",
		"US$1,000,000",
		"open a GitHub issue",
		"issues/new?template=commercial-licensing.yml",
	} {
		if !strings.Contains(licenseText, want) {
			t.Errorf("embedded license is missing %q", want)
		}
	}
}
