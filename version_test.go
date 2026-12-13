package main

import (
	"bytes"
	"runtime/debug"
	"strings"
	"testing"
)

func TestCleanVersion(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"v0.1.0", "0.1.0"},
		{"0.1.0", "0.1.0"},
		{" v1.2.3 ", "1.2.3"},
		{"v1.2.3-rc1", "1.2.3-rc1"},
		{"(devel)", ""},
		{"(unknown)", ""},
		{"devel", ""},
		{"unknown", ""},
	}
	for _, tc := range tests {
		if got := cleanVersion(tc.in); got != tc.want {
			t.Errorf("cleanVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestVersionFromBuildInfo(t *testing.T) {
	rev := "0123456789abcdef0123456789abcdef01234567"

	tests := []struct {
		name string
		bi   *debug.BuildInfo
		want string
	}{
		{
			name: "installed from a tagged module",
			bi:   &debug.BuildInfo{Main: debug.Module{Version: "v9.8.7"}},
			want: "9.8.7",
		},
		{
			name: "module version wins over the VCS stamp",
			bi: &debug.BuildInfo{
				Main:     debug.Module{Version: "v2.0.0"},
				Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: rev}},
			},
			want: "2.0.0",
		},
		{
			name: "local build reports the commit",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: rev},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "dev+" + rev[:shortRevision],
		},
		{
			name: "uncommitted changes are marked",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: rev},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "dev+" + rev[:shortRevision] + ".dirty",
		},
		{
			name: "short revision is not truncated further",
			bi: &debug.BuildInfo{
				Main:     debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abc1234"}},
			},
			want: "dev+abc1234",
		},
		{
			name: "no build info at all",
			bi:   &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}},
			want: devVersion,
		},
		{
			name: "nil build info",
			bi:   nil,
			want: devVersion,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := versionFromBuildInfo(tc.bi); got != tc.want {
				t.Fatalf("versionFromBuildInfo() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestVersionStringOverride pins the link-time path: a release build sets
// main.version with -ldflags -X, and that value wins over everything the binary
// could work out for itself.
func TestVersionStringOverride(t *testing.T) {
	saved := version
	t.Cleanup(func() { version = saved })

	version = "v1.2.3"
	if got := versionString(); got != "1.2.3" {
		t.Fatalf("versionString() = %q, want %q (the v prefix must be dropped)", got, "1.2.3")
	}

	version = ""
	got := versionString()
	if got == "" {
		t.Fatal("versionString() is empty; it must never be")
	}
	if strings.HasPrefix(got, "v") {
		t.Fatalf("versionString() = %q, want no leading v", got)
	}
}

// TestInfoFlagsPrintVersion pins that every information flag reports the
// version, not only -version: -help and -license are the two a user is most
// likely to run when asking "what am I running?".
func TestInfoFlagsPrintVersion(t *testing.T) {
	want := "sbxshell " + versionString()
	for _, args := range [][]string{{"-version"}, {"-help"}, {"-h"}, {"-license"}} {
		var stdout, stderr bytes.Buffer
		if code := realMain(args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit code = %d, want 0", args, code)
		}
		first, _, _ := strings.Cut(stdout.String(), "\n")
		if strings.TrimSpace(first) != want {
			t.Errorf("%v: first line = %q, want %q", args, first, want)
		}
	}
}
