package main

import (
	"os"
	"sort"
	"strings"
)

// buildEnv assembles the child's environment block: the inherited (or minimal)
// environment, then unsets, then sets, then the sandbox temp directory.
func buildEnv(cfg *Config, tempDir string) []string {
	var env []string
	if cfg.inheritEnv() {
		env = os.Environ()
	} else {
		env = minimalEnv()
	}

	for _, name := range cfg.Env.Unset {
		env = envRemove(env, name)
	}

	keys := make([]string, 0, len(cfg.Env.Set))
	for k := range cfg.Env.Set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = envSet(env, k, cfg.Env.Set[k])
	}

	// Without a writable TEMP/TMP, most Windows tools fail with access denied,
	// because the inherited location is at a higher integrity level.
	if tempDir != "" {
		env = envSet(env, "TEMP", tempDir)
		env = envSet(env, "TMP", tempDir)
	}
	return env
}

// envKey returns the variable name of a NAME=value entry.
func envKey(entry string) string {
	if i := strings.IndexByte(entry, '='); i >= 0 {
		return entry[:i]
	}
	return entry
}

// envRemove drops every case-insensitive match of name.
func envRemove(env []string, name string) []string {
	out := env[:0]
	for _, e := range env {
		if strings.EqualFold(envKey(e), name) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// envSet replaces an existing variable in place, or appends it.
func envSet(env []string, name, value string) []string {
	entry := name + "=" + value
	for i, e := range env {
		if strings.EqualFold(envKey(e), name) {
			env[i] = entry
			return env
		}
	}
	return append(env, entry)
}

// minimalEnv is the environment used with `env.inherit = false`: enough for
// Windows programs to start, nothing user- or secret-specific.
func minimalEnv() []string {
	names := []string{
		"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "PATH",
		"PROCESSOR_ARCHITECTURE", "PROCESSOR_IDENTIFIER", "NUMBER_OF_PROCESSORS",
		"OS", "USERNAME", "USERDOMAIN", "USERPROFILE", "HOMEDRIVE", "HOMEPATH",
		"APPDATA", "LOCALAPPDATA", "ProgramData", "ProgramFiles", "ProgramFiles(x86)",
	}
	env := make([]string, 0, len(names))
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}
