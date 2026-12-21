// SPDX-License-Identifier: Apache-2.0

// Package version reports which build of sonic-operator a binary is.
//
// The version comes from the Go build information: a build from a git
// checkout records the commit and, at a tagged commit, the tag (Go 1.24 and
// later). Builds without a checkout, such as the container images, pass the
// version and commit with -ldflags -X instead.
//
// The host artifact binaries (agent, supervisor, watchdog, controller) must
// never be built with -X: the release bundle generator refuses any link-time
// override and reads the commit from the Go VCS provenance itself. This
// package only reports a version; it is not release provenance.
package version

import (
	"fmt"
	"os"
	"runtime/debug"
)

// Set with -ldflags "-X github.com/kubermatic-labs/sonic-operator/internal/version.version=..."
// for builds that have no git checkout. Empty means: use the build information.
var (
	version string
	commit  string
)

// Info describes a build.
type Info struct {
	// Version is a tag such as v0.1.0, a Go pseudo-version for an untagged
	// commit, or "(devel)" when the build recorded neither.
	Version string `json:"version"`
	// Commit is the full git commit, empty when unknown.
	Commit string `json:"commit,omitempty"`
	// Modified is true when the build came from a checkout with uncommitted changes.
	Modified  bool   `json:"modified,omitempty"`
	GoVersion string `json:"goVersion,omitempty"`
}

// Get returns the version of the running binary.
func Get() Info {
	bi, ok := debug.ReadBuildInfo()
	return get(bi, ok, version, commit)
}

func get(bi *debug.BuildInfo, ok bool, ldVersion, ldCommit string) Info {
	i := Info{Version: "(devel)"}
	if ok && bi != nil {
		i.GoVersion = bi.GoVersion
		if v := bi.Main.Version; v != "" {
			i.Version = v
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				i.Commit = s.Value
			case "vcs.modified":
				i.Modified = s.Value == "true"
			}
		}
	}
	if ldVersion != "" {
		i.Version = ldVersion
	}
	if ldCommit != "" {
		i.Commit = ldCommit
	}
	return i
}

// String formats the version for a log line or --version output.
func (i Info) String() string {
	s := i.Version
	if i.Commit != "" {
		s += " commit " + i.Commit
	}
	if i.Modified {
		s += " (modified)"
	}
	if i.GoVersion != "" {
		s += " " + i.GoVersion
	}
	return s
}

// PrintRequested prints the version and reports true when the program was
// started with the single argument --version. Like releaseinfo.PrintRequested
// it runs before any flag parsing and touches nothing else.
func PrintRequested(program string) bool {
	if len(os.Args) != 2 || os.Args[1] != "--version" {
		return false
	}
	fmt.Printf("%s %s\n", program, Get())
	return true
}
