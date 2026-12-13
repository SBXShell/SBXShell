package main

import (
	"runtime/debug"
	"strings"
)

// version is the release version. It is empty in an ordinary `go build`, and a
// release build fills it from the git tag at link time:
//
//	go build -ldflags "-X main.version=$(git describe --tags --abbrev=0)"
//
// It has to stay a package-level string variable with no initializer: -X only
// patches a string, and the fallbacks live in versionString instead of in the
// initializer, so -X cannot be undone by an initializer running afterwards.
var version string

// devVersion is what a build reports when it cannot tell where it came from.
const devVersion = "dev"

// shortRevision is how many characters of the git revision are shown.
const shortRevision = 7

// versionString resolves the version to print, in order of authority:
//
//  1. the link-time override, which is the git tag the release was cut from;
//  2. the module version, when the binary was installed from a tagged module;
//  3. the VCS stamp the go command records when it builds inside a checkout,
//     as dev+<commit> or dev+<commit>.dirty;
//  4. dev.
func versionString() string {
	if v := cleanVersion(version); v != "" {
		return v
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return devVersion
	}
	return versionFromBuildInfo(bi)
}

// versionFromBuildInfo derives a version from the build metadata. The go
// command stamps vcs.revision, vcs.time and vcs.modified on its own whenever it
// builds a module inside a git checkout, which is what makes a local build
// identify itself without any build script.
func versionFromBuildInfo(bi *debug.BuildInfo) string {
	if bi == nil {
		return devVersion
	}
	if v := cleanVersion(bi.Main.Version); v != "" {
		return v
	}

	var revision, modified string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if revision == "" {
		return devVersion
	}
	if len(revision) > shortRevision {
		revision = revision[:shortRevision]
	}
	out := "dev+" + revision
	if modified == "true" {
		out += ".dirty"
	}
	return out
}

// cleanVersion normalises something that claims to be a version and rejects the
// placeholders the toolchain uses for "no version". A leading v is dropped, so
// the tag v0.1.0 and the value 0.1.0 both report 0.1.0.
func cleanVersion(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	switch s {
	case "", "(devel)", "(unknown)", "devel", "unknown":
		return ""
	}
	return s
}
