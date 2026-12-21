// SPDX-License-Identifier: Apache-2.0
package version

import (
	"runtime/debug"
	"testing"
)

func TestGet(t *testing.T) {
	tagged := &debug.BuildInfo{
		GoVersion: "go1.27.1",
		Main:      debug.Module{Path: "github.com/kubermatic-labs/sonic-operator", Version: "v0.1.0"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
			{Key: "vcs.modified", Value: "false"},
		},
	}
	dirty := &debug.BuildInfo{
		GoVersion: "go1.27.1",
		Main:      debug.Module{Version: "v0.1.1-0.20261221120000-0123456789ab+dirty"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
			{Key: "vcs.modified", Value: "true"},
		},
	}
	tests := []struct {
		name                string
		bi                  *debug.BuildInfo
		ok                  bool
		ldVersion, ldCommit string
		want                Info
		wantString          string
	}{
		{
			name: "tagged build from a checkout",
			bi:   tagged, ok: true,
			want:       Info{Version: "v0.1.0", Commit: "0123456789abcdef0123456789abcdef01234567", GoVersion: "go1.27.1"},
			wantString: "v0.1.0 commit 0123456789abcdef0123456789abcdef01234567 go1.27.1",
		},
		{
			name: "modified checkout",
			bi:   dirty, ok: true,
			want:       Info{Version: "v0.1.1-0.20261221120000-0123456789ab+dirty", Commit: "0123456789abcdef0123456789abcdef01234567", Modified: true, GoVersion: "go1.27.1"},
			wantString: "v0.1.1-0.20261221120000-0123456789ab+dirty commit 0123456789abcdef0123456789abcdef01234567 (modified) go1.27.1",
		},
		{
			name: "no build information",
			want: Info{Version: "(devel)"}, wantString: "(devel)",
		},
		{
			name: "build without a checkout, stamped with -X",
			bi:   &debug.BuildInfo{GoVersion: "go1.27.1", Main: debug.Module{Version: "(devel)"}}, ok: true,
			ldVersion: "v0.1.0", ldCommit: "fedcba9876543210fedcba9876543210fedcba98",
			want:       Info{Version: "v0.1.0", Commit: "fedcba9876543210fedcba9876543210fedcba98", GoVersion: "go1.27.1"},
			wantString: "v0.1.0 commit fedcba9876543210fedcba9876543210fedcba98 go1.27.1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := get(tt.bi, tt.ok, tt.ldVersion, tt.ldCommit)
			if got != tt.want {
				t.Fatalf("get() = %+v, want %+v", got, tt.want)
			}
			if s := got.String(); s != tt.wantString {
				t.Fatalf("String() = %q, want %q", s, tt.wantString)
			}
		})
	}
}

// The test binary has build information; Get must not panic and must always
// name some version.
func TestGetRunningBinary(t *testing.T) {
	if Get().Version == "" {
		t.Fatal("empty version")
	}
}
