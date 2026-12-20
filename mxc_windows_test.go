package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

func writeTestConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMXCConfigAndCLI(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\Windows`)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	rw := t.TempDir()
	ro := t.TempDir()

	t.Run("bare -mxc takes no path value", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := realMain([]string{"-mxc", rw, "-exec", "cmd.exe", "-path", rw}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "takes no path value") {
			t.Fatalf("stderr does not explain the boolean contract:\n%s", stderr.String())
		}
	})

	t.Run("-mxc=value is rejected by bool parsing", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := realMain([]string{"-mxc=" + rw}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "invalid boolean value") {
			t.Fatalf("stderr does not show the boolean parse error:\n%s", stderr.String())
		}
	})

	t.Run("config mxc must be a bool", func(t *testing.T) {
		path := writeTestConfig(t, `{"exec":"cmd.exe","paths":[`+quoteJSON(rw)+`],"stdio":"pipe","mxc":"true"}`)
		if _, err := buildConfig(path, overrides{}); err == nil || !strings.Contains(err.Error(), "bool") {
			t.Fatalf("buildConfig error = %v, want a bool decode error", err)
		}
	})

	t.Run("config and CLI mxc precedence", func(t *testing.T) {
		path := writeTestConfig(t, `{"exec":"cmd.exe","paths":[`+quoteJSON(rw)+`],"stdio":"pipe","mxc":true}`)
		cfg, err := buildConfig(path, overrides{})
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.MXC {
			t.Fatal("config mxc=true was not kept")
		}
		cfg, err = buildConfig(path, overrides{mxcSet: true, mxc: false})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MXC {
			t.Fatal("-mxc=false did not override the config")
		}
	})

	t.Run("-mxc=false keeps read_paths and rejects them", func(t *testing.T) {
		path := writeTestConfig(t, `{"exec":"cmd.exe","paths":[`+quoteJSON(rw)+`],"read_paths":[`+quoteJSON(ro)+`],"stdio":"pipe","mxc":true}`)
		_, err := buildConfig(path, overrides{mxcSet: true, mxc: false})
		if err == nil || !strings.Contains(err.Error(), "read paths require -mxc") {
			t.Fatalf("buildConfig error = %v, want read-path-without-MXC", err)
		}
	})

	t.Run("readpath without MXC", func(t *testing.T) {
		_, err := buildConfig("", overrides{exec: "cmd.exe", paths: []string{rw}, readPaths: []string{ro}, stdio: "pipe"})
		if err == nil || !strings.Contains(err.Error(), "read paths require -mxc") {
			t.Fatalf("buildConfig error = %v, want read-path-without-MXC", err)
		}
	})

	t.Run("restore and MXC conflict", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := realMain([]string{"-restore", filepath.Join(ro, "cache.json"), "-mxc"}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "cannot be combined with -mxc") {
			t.Fatalf("stderr does not show the restore conflict:\n%s", stderr.String())
		}
	})
}

func TestMXCFlagTakesValue(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var mxc bool
	var path string
	fs.BoolVar(&mxc, "mxc", false, "")
	fs.StringVar(&path, "path", "", "")
	fs.StringVar(&path, "exec", "", "")

	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"bare flag before positional", []string{"-mxc", `C:\work`}, true},
		{"explicit false", []string{"-mxc=false", `C:\work`}, false},
		{"explicit true", []string{"-mxc=true", `C:\work`}, false},
		{"next is a flag", []string{"-mxc", "-path", `C:\work`}, false},
		{"next is the separator", []string{"-mxc", "--", `C:\work`}, false},
		{"single dash is positional", []string{"-mxc", "-"}, true},
		{"value of another flag is not mxc", []string{"-exec", "-mxc", "-path", `C:\work`}, false},
		{"second bare flag after a value", []string{"-path", "-mxc", "-mxc", `C:\work`}, true},
		{"no following token", []string{"-mxc"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mxcFlagTakesValue(fs, tc.args); got != tc.want {
				t.Fatalf("mxcFlagTakesValue(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestMXCConflicts(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\Windows`)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	rw := t.TempDir()

	body := func(stdio, extra string) string {
		return fmt.Sprintf(`{"exec":"cmd.exe","paths":[%s],"stdio":%s,"mxc":true%s}`,
			quoteJSON(rw), quoteJSON(stdio), extra)
	}

	if _, err := buildConfig("", overrides{exec: "cmd.exe", paths: []string{rw}, stdio: "pipe", mxc: true, mxcSet: true}); err != nil {
		t.Fatalf("valid MXC baseline failed: %v", err)
	}

	cases := []struct {
		name  string
		body  string
		error string
	}{
		{"label", body("pipe", `,"label":{"level":"low"}`), "does not apply integrity labels"},
		{"integrity", body("pipe", `,"integrity":"low"`), "does not change the token integrity"},
		{"restricted SID", body("pipe", `,"token":{"restricted_sids":["S-1-5-32-545"]}`), "does not derive a restricted token"},
		{"deny-only SID", body("pipe", `,"token":{"deny_only_sids":["S-1-5-32-545"]}`), "does not derive a restricted token"},
		{"sandbox inert", body("pipe", `,"token":{"sandbox_inert":true}`), "does not derive a restricted token"},
		{"max privilege", body("pipe", `,"token":{"disable_max_privilege":false}`), "does not derive a restricted token"},
		{"capability disabled", body("pipe", `,"capability":{"enabled":false}`), "does not use the ACL capability allowlist"},
		{"job kill on exit disabled", body("pipe", `,"job":{"kill_on_exit":false}`), "always destroys the container on exit"},
		{"recursive", body("pipe", `,"recursive":true`), "no ACL propagation"},
		{"sid cache", body("pipe", `,"sidcache":`+quoteJSON(filepath.Join(rw, "cache.json"))), "does not use a SID cache"},
		{"temp dir", body("pipe", `,"temp":{"dir":`+quoteJSON(t.TempDir())+`}`), "supplies its own temp workspace"},
		{"temp disabled", body("pipe", `,"temp":{"enabled":false}`), "supplies its own temp workspace"},
		{"missing required env", body("pipe", `,"env":{"unset":["SYSTEMROOT"]}`), "requires SYSTEMROOT"},
		{"stdio inherit", body("inherit", ""), "cannot inherit the console"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestConfig(t, tc.body)
			if _, err := buildConfig(path, overrides{}); err == nil || !strings.Contains(err.Error(), tc.error) {
				t.Fatalf("buildConfig error = %v, want containing %q", err, tc.error)
			}
		})
	}

	for _, name := range []string{"LOCALAPPDATA", "TEMP", "TMP"} {
		t.Run("reserved env set "+name, func(t *testing.T) {
			path := writeTestConfig(t, body("pipe", `,"env":{"set":{`+quoteJSON(name)+`:"x"}}`))
			if _, err := buildConfig(path, overrides{}); err == nil || !strings.Contains(err.Error(), "MXC owns "+name) {
				t.Fatalf("buildConfig error = %v, want reserved-env error for %s", err, name)
			}
		})
		t.Run("reserved env unset "+name, func(t *testing.T) {
			path := writeTestConfig(t, body("pipe", `,"env":{"unset":[`+quoteJSON(name)+`]}`))
			if _, err := buildConfig(path, overrides{}); err == nil || !strings.Contains(err.Error(), "MXC owns "+name) {
				t.Fatalf("buildConfig error = %v, want reserved-env error for %s", err, name)
			}
		})
	}

	t.Run("stdio auto with a console is refused", func(t *testing.T) {
		cfg := &Config{}
		err := cfg.validateMXCConflicts(IntegrityMedium, IntegrityNone, StdioAuto, true)
		if err == nil || !strings.Contains(err.Error(), "would inherit this console") {
			t.Fatalf("validateMXCConflicts error = %v, want console refusal", err)
		}
	})
	t.Run("stdio auto without a console is allowed", func(t *testing.T) {
		cfg := &Config{}
		if err := cfg.validateMXCConflicts(IntegrityMedium, IntegrityNone, StdioAuto, false); err != nil {
			t.Fatalf("validateMXCConflicts error = %v, want nil", err)
		}
	})
}

func TestMXCPathValidation(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\Windows`)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	rw := t.TempDir()
	ro := t.TempDir()

	t.Run("read-only-only grant with explicit cwd", func(t *testing.T) {
		cfg, err := buildConfig("", overrides{exec: "cmd.exe", readPaths: []string{ro}, cwd: ro, stdio: "pipe", mxc: true, mxcSet: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Paths) != 0 || len(cfg.ReadPaths) != 1 || cfg.Cwd != ro {
			t.Fatalf("config = paths %q, read paths %q, cwd %q", cfg.Paths, cfg.ReadPaths, cfg.Cwd)
		}
	})
	t.Run("read-only-only grant needs explicit cwd", func(t *testing.T) {
		_, err := buildConfig("", overrides{exec: "cmd.exe", readPaths: []string{ro}, stdio: "pipe", mxc: true, mxcSet: true})
		if err == nil || !strings.Contains(err.Error(), "needs an explicit cwd") {
			t.Fatalf("buildConfig error = %v, want explicit-cwd error", err)
		}
	})
	t.Run("no grant", func(t *testing.T) {
		_, err := buildConfig("", overrides{exec: "cmd.exe", stdio: "pipe", mxc: true, mxcSet: true})
		if err == nil || !strings.Contains(err.Error(), "no sandbox path") {
			t.Fatalf("buildConfig error = %v, want no-grant error", err)
		}
	})
	t.Run("volume-root read-write grant", func(t *testing.T) {
		_, err := buildConfig("", overrides{exec: "cmd.exe", paths: []string{`C:\`}, stdio: "pipe", mxc: true, mxcSet: true})
		if err == nil || !strings.Contains(err.Error(), "volume-root MXC read-write grant") {
			t.Fatalf("buildConfig error = %v, want volume-root error", err)
		}
	})
	t.Run("volume-root read-only grant", func(t *testing.T) {
		_, err := buildConfig("", overrides{exec: "cmd.exe", paths: []string{rw}, readPaths: []string{`C:\`}, stdio: "pipe", mxc: true, mxcSet: true})
		if err == nil || !strings.Contains(err.Error(), "volume-root MXC read-only grant") {
			t.Fatalf("buildConfig error = %v, want volume-root error", err)
		}
	})
	t.Run("cwd outside grants", func(t *testing.T) {
		outside := t.TempDir()
		_, err := buildConfig("", overrides{exec: "cmd.exe", paths: []string{rw}, cwd: outside, stdio: "pipe", mxc: true, mxcSet: true})
		if err == nil || !strings.Contains(err.Error(), "is not inside a read-write or read-only grant") {
			t.Fatalf("buildConfig error = %v, want cwd-inside-grant error", err)
		}
	})
}

func TestMXCRequest(t *testing.T) {
	rw := t.TempDir()
	ro := t.TempDir()
	cwd := filepath.Join(rw, "sub")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Exec:      `C:\Program Files\app.exe`,
		Args:      []string{"a b", `he said "hi"`, `C:\trail\`, "", "plain"},
		Cwd:       cwd,
		Paths:     []string{rw},
		ReadPaths: []string{ro},
	}
	env := []string{
		`SystemRoot=C:\Windows`,
		`localappdata=C:\Users\me\AppData\Local`,
		"FOO=bar",
	}
	data, err := buildMXCRequestWithEnv(cfg, env)
	if err != nil {
		t.Fatal(err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	wantTop := []string{"version", "containment", "lifecycle", "process", "filesystem", "network", "ui", "processContainer"}
	if len(top) != len(wantTop) {
		t.Fatalf("top-level keys = %v, want %v", keysOf(top), wantTop)
	}
	for _, key := range wantTop {
		if _, ok := top[key]; !ok {
			t.Fatalf("top-level key %q is missing from %s", key, data)
		}
	}

	var fs map[string]json.RawMessage
	if err := json.Unmarshal(top["filesystem"], &fs); err != nil {
		t.Fatal(err)
	}
	wantFS := []string{"readwritePaths", "readonlyPaths"}
	if len(fs) != len(wantFS) {
		t.Fatalf("filesystem keys = %v, want %v", keysOf(fs), wantFS)
	}
	for _, key := range wantFS {
		if _, ok := fs[key]; !ok {
			t.Fatalf("filesystem key %q is missing", key)
		}
	}

	var req mxcRequest
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	if req.Version != "1.0.0" {
		t.Errorf("version = %q", req.Version)
	}
	if req.Containment != "processcontainer" {
		t.Errorf("containment = %q", req.Containment)
	}
	if !req.Lifecycle.DestroyOnExit || req.Lifecycle.PreservePolicy {
		t.Errorf("lifecycle = %#v", req.Lifecycle)
	}
	wantCmd := `"C:\Program Files\app.exe" "a b" "he said \"hi\"" C:\trail\ "" plain`
	if req.Process.CommandLine != wantCmd {
		t.Errorf("commandLine = %q, want %q", req.Process.CommandLine, wantCmd)
	}
	if req.Process.Cwd != cwd {
		t.Errorf("cwd = %q, want %q", req.Process.Cwd, cwd)
	}
	if !slices.Equal(req.Process.Env, env) {
		t.Errorf("env = %q, want %q", req.Process.Env, env)
	}
	if req.Process.InheritDefaultEnv {
		t.Error("inheritDefaultEnv must be false")
	}
	if req.Process.Timeout != 0 {
		t.Errorf("timeout = %d, want 0", req.Process.Timeout)
	}
	if !slices.Equal(req.Filesystem.ReadwritePaths, []string{rw}) {
		t.Errorf("readwritePaths = %q, want %q", req.Filesystem.ReadwritePaths, []string{rw})
	}
	if !slices.Equal(req.Filesystem.ReadonlyPaths, []string{ro}) {
		t.Errorf("readonlyPaths = %q, want %q", req.Filesystem.ReadonlyPaths, []string{ro})
	}
	if req.Network.Egress.Default != "allow" || req.Network.Ingress.Default != "allow" || req.Network.Ingress.HostLoopback != "allow" {
		t.Errorf("network = %#v", req.Network)
	}
	if req.UI.Disable || req.UI.Clipboard != "all" || !req.UI.Injection {
		t.Errorf("ui = %#v", req.UI)
	}
	if !slices.Equal(req.ProcessContainer.Capabilities, []string{"internetClient", "privateNetworkClientServer"}) {
		t.Errorf("capabilities = %q", req.ProcessContainer.Capabilities)
	}
	if req.ProcessContainer.Filesystem == nil {
		t.Fatal("processContainer.filesystem is missing")
	}
	wantEnumerate := dedupeFold([]string{
		filepath.Clean(filepath.VolumeName(rw) + string(filepath.Separator)),
		filepath.Clean(filepath.VolumeName(ro) + string(filepath.Separator)),
	})
	if !slices.Equal(req.ProcessContainer.Filesystem.EnumeratePaths, wantEnumerate) {
		t.Errorf("enumeratePaths = %q, want %q", req.ProcessContainer.Filesystem.EnumeratePaths, wantEnumerate)
	}
	if strings.Contains(string(data), "base64") {
		t.Errorf("request unexpectedly contains base64:\n%s", data)
	}
	for _, grant := range append(append([]string(nil), req.Filesystem.ReadwritePaths...), req.Filesystem.ReadonlyPaths...) {
		if strings.Contains(strings.ToLower(grant), "sbxshell-") {
			t.Errorf("request contains an sbxshell temp grant %q", grant)
		}
	}
}

func TestMXCEnumeratePaths(t *testing.T) {
	tests := []struct {
		name string
		rw   []string
		ro   []string
		want []string
	}{
		{
			name: "one volume",
			rw:   []string{`C:\work\one`, `C:\work\two`},
			ro:   []string{`C:\reference`},
			want: []string{`C:\`},
		},
		{
			name: "multiple volumes",
			rw:   []string{`C:\work`, `D:\data`},
			ro:   []string{`E:\reference`},
			want: []string{`C:\`, `D:\`, `E:\`},
		},
		{
			name: "unc share",
			rw:   []string{`\\server\share\work`},
			want: []string{`\\server\share\`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mxcEnumeratePaths(tt.rw, tt.ro); !slices.Equal(got, tt.want) {
				t.Errorf("mxcEnumeratePaths() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMXCProbeRequiresEnumerationSupport(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\Windows`)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Chdir(t.TempDir())
	cfg, err := buildConfig("", overrides{
		paths:  []string{t.TempDir()},
		exec:   "cmd.exe",
		stdio:  "pipe",
		mxc:    true,
		mxcSet: true,
		dryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		probe   string
		wantErr string
	}{
		{
			name:    "enumeration unsupported",
			probe:   `{"tier":"base-container","probes":{"baseContainerSupportsEnumeratePaths":false}}`,
			wantErr: "does not support ProcessContainer directory enumeration",
		},
		{
			name:    "probe error field",
			probe:   `{"error":"Windows ProcessContainer requires native PSEC enumeration-only access support for this request","probes":{"baseContainerSupportsEnumeratePaths":true}}`,
			wantErr: "MXC host rejected the request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := &fakeMXCRuntime{
				path:    `C:\test\mxc_ffi.dll`,
				version: "1.3.0",
				probe:   tt.probe,
			}
			var stderr bytes.Buffer
			code, err := runMXCSandboxWith(cfg, &stderr, rt)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("runMXCSandboxWith() error = %v, want containing %q", err, tt.wantErr)
			}
			if code != 1 {
				t.Fatalf("exit code = %d, want 1", code)
			}
			if rt.spawned || rt.spawnCalls != 0 {
				t.Fatalf("probe failure called Spawn %d times", rt.spawnCalls)
			}
		})
	}
}

func TestMXCRequestRequiredEnvAndPaths(t *testing.T) {
	rw := t.TempDir()
	ro := t.TempDir()
	cwd := filepath.Join(rw, "sub")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	base := func() *Config {
		return &Config{
			Exec:  "cmd.exe",
			Cwd:   cwd,
			Paths: []string{rw},
		}
	}

	badEnv := []struct {
		name string
		env  []string
		want string
	}{
		{"no env", nil, "SYSTEMROOT"},
		{"no localappdata", []string{`SYSTEMROOT=C:\Windows`}, "LOCALAPPDATA"},
		{"empty systemroot", []string{`SYSTEMROOT=`, `LOCALAPPDATA=C:\x`}, "SYSTEMROOT"},
		{"empty localappdata", []string{`SYSTEMROOT=C:\Windows`, `LOCALAPPDATA=`}, "LOCALAPPDATA"},
	}
	for _, tc := range badEnv {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildMXCRequestWithEnv(base(), tc.env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("buildMXCRequestWithEnv error = %v, want containing %q", err, tc.want)
			}
		})
	}

	env := []string{`SYSTEMROOT=C:\Windows`, `LOCALAPPDATA=C:\Users\me\AppData\Local`}

	t.Run("cwd outside grants", func(t *testing.T) {
		cfg := base()
		cfg.Cwd = t.TempDir()
		_, err := buildMXCRequestWithEnv(cfg, env)
		if err == nil || !strings.Contains(err.Error(), "is not inside a read-write or read-only grant") {
			t.Fatalf("buildMXCRequestWithEnv error = %v, want cwd error", err)
		}
	})
	t.Run("relative grant", func(t *testing.T) {
		cfg := base()
		cfg.Paths = []string{"relative"}
		_, err := buildMXCRequestWithEnv(cfg, env)
		if err == nil || !strings.Contains(err.Error(), "not fully qualified") {
			t.Fatalf("buildMXCRequestWithEnv error = %v, want relative-path error", err)
		}
	})
	t.Run("unclean grant", func(t *testing.T) {
		cfg := base()
		cfg.Paths = []string{ro + `\`}
		_, err := buildMXCRequestWithEnv(cfg, env)
		if err == nil || !strings.Contains(err.Error(), "not cleaned") {
			t.Fatalf("buildMXCRequestWithEnv error = %v, want unclean-path error", err)
		}
	})
	t.Run("volume-root grant", func(t *testing.T) {
		cfg := base()
		cfg.Paths = []string{`C:\`}
		cfg.Cwd = `C:\`
		_, err := buildMXCRequestWithEnv(cfg, env)
		if err == nil || !strings.Contains(err.Error(), "volume-root MXC grant") {
			t.Fatalf("buildMXCRequestWithEnv error = %v, want volume-root error", err)
		}
	})
}

func TestMXCCommandLine(t *testing.T) {
	cases := []struct {
		name    string
		program string
		args    []string
		want    string
	}{
		{"plain", "app.exe", nil, "app.exe"},
		{"program with spaces", `C:\Program Files\app.exe`, []string{"a b"}, `"C:\Program Files\app.exe" "a b"`},
		{"empty argument", "app.exe", []string{""}, `app.exe ""`},
		{"quote argument", "app.exe", []string{`he said "hi"`}, `app.exe "he said \"hi\""`},
		{"trailing backslashes", "app.exe", []string{`C:\Program Files\trailing space \`}, `app.exe "C:\Program Files\trailing space \\"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mxcCommandLine(tc.program, tc.args); got != tc.want {
				t.Fatalf("mxcCommandLine = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMXCReadCString(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"text", append([]byte("hello, MXC"), 0), "hello, MXC"},
		{"empty", []byte{0}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mxcReadCString(uintptr(unsafe.Pointer(&tc.data[0])))
			runtime.KeepAlive(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("mxcReadCString = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMXCABI(t *testing.T) {
	if ptrSize := unsafe.Sizeof(uintptr(0)); ptrSize != 8 {
		t.Fatalf("ptr size = %d, want 8; the MXC ABI declarations assume 64-bit Windows", ptrSize)
	}
	var detail mxcErrorDetail
	if got, want := unsafe.Sizeof(detail), uintptr(5*unsafe.Sizeof(uintptr(0))); got != want {
		t.Fatalf("MxcErrorDetail size = %d, want %d", got, want)
	}
	offsets := []struct {
		name string
		got  uintptr
	}{
		{"message", unsafe.Offsetof(detail.message)},
		{"operation", unsafe.Offsetof(detail.operation)},
		{"nativeCode", unsafe.Offsetof(detail.nativeCode)},
		{"remediation", unsafe.Offsetof(detail.remediation)},
		{"detailsJSON", unsafe.Offsetof(detail.detailsJSON)},
	}
	for i, field := range offsets {
		if want := uintptr(i) * unsafe.Sizeof(uintptr(0)); field.got != want {
			t.Errorf("MxcErrorDetail.%s offset = %d, want %d", field.name, field.got, want)
		}
	}
	if unsafe.Sizeof(int32(0)) != 4 {
		t.Fatalf("wait output int32 size = %d, want 4", unsafe.Sizeof(int32(0)))
	}
	if len(mxcRequiredExports) == 0 {
		t.Fatal("mxcRequiredExports is empty")
	}
	for _, name := range mxcRequiredExports {
		if name == "" {
			t.Fatal("mxcRequiredExports contains an empty name")
		}
	}
}

type testMXCModule struct {
	missing string
	err     error
}

func (m testMXCModule) Proc(name string) (uintptr, error) {
	if m.err != nil {
		return 0, m.err
	}
	if name == m.missing {
		return 0, nil
	}
	return 0x1000, nil
}

func testMXCLoadDeps(t *testing.T, appExists, sysExists bool, loadErr error, mod mxcModule, version, backends string) (mxcLoadDeps, *[]string) {
	t.Helper()
	appLocal := `C:\app\mxc_ffi.dll`
	system32 := `C:\Windows\System32\mxc_ffi.dll`
	loaded := new([]string)
	deps := mxcLoadDeps{
		executable: func() (string, error) { return `C:\app\sbxshell.exe`, nil },
		systemDirectory: func() (string, error) {
			return `C:\Windows\System32`, nil
		},
		exists: func(path string) (bool, error) {
			switch path {
			case appLocal:
				return appExists, nil
			case system32:
				return sysExists, nil
			default:
				return false, fmt.Errorf("unexpected DLL candidate %s", path)
			}
		},
		load: func(path string) (mxcModule, error) {
			*loaded = append(*loaded, path)
			if loadErr != nil {
				return nil, loadErr
			}
			return mod, nil
		},
		newLibrary: func(path string, module mxcModule) (*mxcLibrary, error) {
			if module != nil {
				lib, err := newMXCLibrary(path, module)
				if err != nil {
					return nil, err
				}
				lib.versionFn = func() (string, error) { return version, nil }
				lib.backendsFn = func() (string, error) { return backends, nil }
				return lib, nil
			}
			return &mxcLibrary{
				path:       path,
				versionFn:  func() (string, error) { return version, nil },
				backendsFn: func() (string, error) { return backends, nil },
			}, nil
		},
	}
	return deps, loaded
}

const (
	testMXCPCOrOnlyBackends = `[{"backend":"windows_sandbox"}]`
	testMXCGoodBackends     = `[{"backend":"processcontainer","tier":"base-container"}]`
)

func TestMXCLoader(t *testing.T) {
	appLocal := `C:\app\mxc_ffi.dll`
	system32 := `C:\Windows\System32\mxc_ffi.dll`

	t.Run("app-local wins", func(t *testing.T) {
		deps, loaded := testMXCLoadDeps(t, true, true, nil, nil, "1.3.0", testMXCGoodBackends)
		lib, err := loadMXCLibraryWithDeps(deps)
		if err != nil {
			t.Fatal(err)
		}
		if lib.Path() != appLocal || lib.Version() != "1.3.0" {
			t.Fatalf("-library = path %q, version %q", lib.Path(), lib.Version())
		}
		if !slices.Equal(*loaded, []string{appLocal}) {
			t.Fatalf("load calls = %q, want only the app-local DLL", *loaded)
		}
	})

	t.Run("system32 fallback", func(t *testing.T) {
		deps, loaded := testMXCLoadDeps(t, false, true, nil, nil, "1.3.0", testMXCGoodBackends)
		lib, err := loadMXCLibraryWithDeps(deps)
		if err != nil {
			t.Fatal(err)
		}
		if lib.Path() != system32 {
			t.Fatalf("lib path = %q, want %q", lib.Path(), system32)
		}
		if !slices.Equal(*loaded, []string{system32}) {
			t.Fatalf("load calls = %q, want only System32", *loaded)
		}
	})

	t.Run("missing everywhere", func(t *testing.T) {
		deps, loaded := testMXCLoadDeps(t, false, false, nil, nil, "1.3.0", testMXCGoodBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil || !strings.Contains(err.Error(), appLocal) || !strings.Contains(err.Error(), system32) {
			t.Fatalf("load error = %v, want both candidate paths", err)
		}
		if len(*loaded) != 0 {
			t.Fatalf("load calls = %q, want none", *loaded)
		}
	})

	t.Run("broken app-local does not fall through", func(t *testing.T) {
		deps, loaded := testMXCLoadDeps(t, true, true, errors.New("not a valid Win32 application"), nil, "1.3.0", testMXCGoodBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{appLocal, "app-local file exists", "not tried", "not a valid Win32 application"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("load error = %v, want containing %q", err, want)
			}
		}
		if !slices.Equal(*loaded, []string{appLocal}) {
			t.Fatalf("load calls = %q, want only the present app-local DLL", *loaded)
		}
	})

	t.Run("wrong architecture", func(t *testing.T) {
		deps, loaded := testMXCLoadDeps(t, true, true, errors.New("%1 is not a valid Win32 application"), nil, "1.3.0", testMXCGoodBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil || !strings.Contains(err.Error(), "not a valid Win32 application") || !strings.Contains(err.Error(), "not tried") {
			t.Fatalf("load error = %v, want wrong-architecture failure without fallback", err)
		}
		if !slices.Equal(*loaded, []string{appLocal}) {
			t.Fatalf("load calls = %q, want only the app-local DLL", *loaded)
		}
	})

	t.Run("missing export", func(t *testing.T) {
		deps, _ := testMXCLoadDeps(t, true, true, nil, testMXCModule{missing: "mxc_spawn_json"}, "1.3.0", testMXCGoodBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil || !strings.Contains(err.Error(), "resolve MXC export mxc_spawn_json") {
			t.Fatalf("load error = %v, want missing-export error", err)
		}
	})

	t.Run("version mismatch", func(t *testing.T) {
		deps, _ := testMXCLoadDeps(t, true, true, nil, nil, "1.3.1", testMXCGoodBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{`mxc_version = "1.3.1"`, `want exactly "1.3.0"`, "app-local file exists", "not tried"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("load error = %v, want containing %q", err, want)
			}
		}
	})

	t.Run("missing processcontainer backend", func(t *testing.T) {
		deps, _ := testMXCLoadDeps(t, true, true, nil, nil, "1.3.0", testMXCPCOrOnlyBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil || !strings.Contains(err.Error(), "do not include") || !strings.Contains(err.Error(), "processcontainer") {
			t.Fatalf("load error = %v, want missing-backend error", err)
		}
	})

	t.Run("invalid backends JSON", func(t *testing.T) {
		deps, _ := testMXCLoadDeps(t, true, true, nil, nil, "1.3.0", "not json")
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil || !strings.Contains(err.Error(), "parse MXC available backends") {
			t.Fatalf("load error = %v, want backend parse error", err)
		}
	})

	t.Run("broken system32 reports app-local absence", func(t *testing.T) {
		deps, loaded := testMXCLoadDeps(t, false, true, errors.New("load failed"), nil, "1.3.0", testMXCGoodBackends)
		_, err := loadMXCLibraryWithDeps(deps)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{system32, "app-local candidate", "was absent", "load failed"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("load error = %v, want containing %q", err, want)
			}
		}
		if !slices.Equal(*loaded, []string{system32}) {
			t.Fatalf("load calls = %q", *loaded)
		}
	})
}

type fakeMXCRuntime struct {
	path       string
	version    string
	probe      string
	probeErr   error
	spawn      func([]byte) (mxcChild, error)
	probed     bool
	probeReq   []byte
	spawned    bool
	spawnCalls int
}

func (f *fakeMXCRuntime) Path() string    { return f.path }
func (f *fakeMXCRuntime) Version() string { return f.version }

func (f *fakeMXCRuntime) Probe(request []byte) (string, error) {
	f.probed = true
	f.probeReq = append([]byte(nil), request...)
	return f.probe, f.probeErr
}

func (f *fakeMXCRuntime) Spawn(request []byte) (mxcChild, error) {
	f.spawned = true
	f.spawnCalls++
	if f.spawn == nil {
		return nil, errors.New("spawn must not be called")
	}
	return f.spawn(request)
}

func TestMXCDryRunAndSummary(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\Windows`)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	work := t.TempDir()
	tempBase := t.TempDir()
	t.Setenv("TEMP", tempBase)
	t.Setenv("TMP", tempBase)
	t.Chdir(work)

	rw := t.TempDir()
	ro := t.TempDir()
	cfg, err := buildConfig("", overrides{
		paths:     []string{rw},
		readPaths: []string{ro},
		exec:      "cmd.exe",
		stdio:     "pipe",
		mxc:       true,
		mxcSet:    true,
		dryRun:    true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rt := &fakeMXCRuntime{
		path:    `C:\test\mxc_ffi.dll`,
		version: "1.3.0",
		probe:   `{"tier":"base-container","needsDaclAugmentation":false,"warnings":["test warning"],"probes":{"baseContainerSupportsEnumeratePaths":true}}`,
	}
	var stderr bytes.Buffer
	code, err := runMXCSandboxWith(cfg, &stderr, rt)
	if err != nil {
		t.Fatalf("runMXCSandboxWith error = %v\n%s", err, stderr.String())
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !rt.probed {
		t.Fatal("dry-run did not run the host-support probe")
	}
	if rt.spawned || rt.spawnCalls != 0 {
		t.Fatalf("dry-run called Spawn %d times", rt.spawnCalls)
	}
	if !strings.Contains(string(rt.probeReq), `"version":"1.0.0"`) {
		t.Fatalf("probe request is not the built request:\n%s", rt.probeReq)
	}
	if strings.Contains(string(rt.probeReq), "base64") {
		t.Fatalf("probe request unexpectedly contains base64:\n%s", rt.probeReq)
	}

	out := stderr.String()
	for _, want := range []string{
		"backend   : MXC ProcessContainer",
		`dll       : C:\test\mxc_ffi.dll`,
		"version   : 1.3.0",
		"support   : base-container",
		"stdio     : pipe",
		"hardening : none: no restricted token, DACL, label, sbxshell temp or SID cache",
		"rw paths  : " + rw,
		"ro paths  : " + ro,
		"enumerate : " + strings.Join(mxcEnumeratePaths([]string{rw}, []string{ro}), "; "),
		"warning   : test warning",
		"dry run: MXC preflight and host-support probe passed; not launching cmd.exe",
		"dry run: host support is not a guarantee that MXC will accept every policy detail at spawn time",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary is missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"token     : restricted copy of your token", "allowlist :", "temp      :", "paths     :"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("MXC summary contains ACL claim %q:\n%s", unwanted, out)
		}
	}
	if entries, err := os.ReadDir(work); err != nil || len(entries) != 0 {
		t.Fatalf("dry-run left files in the working directory: %v (err %v)", entries, err)
	}
	if entries, err := os.ReadDir(tempBase); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "sbxshell-") {
				t.Fatalf("dry-run created a temp workspace %q", entry.Name())
			}
		}
	}
}

func TestMXCRunSandboxEarlyBranchDoesNoACLState(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\Windows`)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	work := t.TempDir()
	tempBase := t.TempDir()
	t.Setenv("TEMP", tempBase)
	t.Setenv("TMP", tempBase)
	t.Chdir(work)

	rw := t.TempDir()
	cfg, err := buildConfig("", overrides{
		paths:  []string{rw},
		exec:   "cmd.exe",
		stdio:  "pipe",
		mxc:    true,
		mxcSet: true,
		dryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	_, _ = runSandbox(cfg, &stderr)

	for _, claim := range []string{"token     : restricted copy of your token", "allowlist :", "temp      :", "paths     :"} {
		if strings.Contains(stderr.String(), claim) {
			t.Fatalf("MXC run printed an ACL summary line %q:\n%s", claim, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "restricted copy of your token") {
		t.Fatalf("MXC run fell back to an ACL summary:\n%s", stderr.String())
	}
	if entries, err := os.ReadDir(work); err != nil || len(entries) != 0 {
		t.Fatalf("MXC run left ACL/cache state in the working directory: %v (err %v)", entries, err)
	}
	if entries, err := os.ReadDir(tempBase); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "sbxshell-") {
				t.Fatalf("MXC run created an sbxshell temp workspace %q", entry.Name())
			}
		}
	}
}

func keysOf(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
