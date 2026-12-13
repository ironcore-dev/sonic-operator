// SPDX-License-Identifier: Apache-2.0

package switchcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
)

func req(command api.SwitchCommandName) *api.SwitchCommandRequest {
	return &api.SwitchCommandRequest{ID: "r1", Command: command}
}

// Every command in the CRD's enum is on the allowlist, and only Reboot
// writes; it needs the reboot group.
func TestAllowlist(t *testing.T) {
	for _, d := range Definitions() {
		if d.Writes != "" && (d.Name != api.SwitchCommandReboot || d.Writes != ceiling.Reboot) {
			t.Fatalf("%s writes %s", d.Name, d.Writes)
		}
	}
	for _, n := range []api.SwitchCommandName{api.SwitchCommandShowVersion, api.SwitchCommandShowInterfaces, api.SwitchCommandShowInterface,
		api.SwitchCommandShowPorts, api.SwitchCommandShowBGPSummary, api.SwitchCommandShowIPRoute, api.SwitchCommandDiff, api.SwitchCommandReboot} {
		if _, ok := Lookup(n); !ok {
			t.Fatalf("%s is not on the allowlist", n)
		}
	}
	if len(Definitions()) != 8 {
		t.Fatalf("allowlist has %d commands", len(Definitions()))
	}
}

// Injection attempts in every field a user controls are refused before
// anything runs: unknown commands, shell syntax, option injection, newlines
// and arguments on commands that take none.
func TestValidateRefusesInjection(t *testing.T) {
	ok := []*api.SwitchCommandRequest{
		req(api.SwitchCommandShowVersion),
		{ID: "a-1", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0"},
		{ID: "a-2", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0.10"},
		{ID: "a-3", Command: api.SwitchCommandShowInterface, Interface: "PortChannel12"},
		{ID: "a-4", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf-red"},
		{ID: "a-5", Command: api.SwitchCommandShowIPRoute, VRF: "default"},
		{ID: "a-6", Command: api.SwitchCommandDiff, TimeoutSeconds: 300},
	}
	for _, r := range ok {
		if _, err := Validate(r); err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	bad := []*api.SwitchCommandRequest{
		nil,
		{ID: "r1", Command: "show version"},
		{ID: "r1", Command: "ShowVersion; reboot"},
		{ID: "r1", Command: "bash"},
		{ID: "r1", Command: "Shell"},
		{ID: "r1", Command: ""},
		{ID: "r1", Command: "showversion"},
		{ID: "", Command: api.SwitchCommandShowVersion},
		{ID: "R1", Command: api.SwitchCommandShowVersion},
		{ID: "r1;reboot", Command: api.SwitchCommandShowVersion},
		{ID: strings.Repeat("a", 64), Command: api.SwitchCommandShowVersion},
		{ID: "r1", Command: api.SwitchCommandShowInterface},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0; reboot"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0 && reboot"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "$(reboot)"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "`reboot`"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0\nreboot"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0|reboot"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "--help"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "../../etc/shadow"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "eth0"},
		{ID: "r1", Command: api.SwitchCommandShowVersion, Interface: "Ethernet0"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf-red json\nconfigure terminal"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "Vrfx; reboot"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf red"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "red"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf$(id)"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "-c"},
		{ID: "r1", Command: api.SwitchCommandShowBGPSummary, VRF: "Vrf-red"},
		{ID: "r1", Command: api.SwitchCommandReboot, Interface: "Ethernet0"},
		{ID: "r1", Command: api.SwitchCommandDiff, TimeoutSeconds: 301},
		{ID: "r1", Command: api.SwitchCommandDiff, TimeoutSeconds: -1},
	}
	for _, r := range bad {
		if _, err := Validate(r); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v accepted: %v", r, err)
		}
		if r != nil {
			if argv, err := Argv(r); err == nil {
				t.Fatalf("%+v gave argv %q", r, argv)
			}
		}
	}
}

// The exec commands run a fixed program with a fixed argv and no shell; the
// VRF is the only value from the request in it, as one word of vtysh's
// command.
func TestArgvIsFixed(t *testing.T) {
	for _, tt := range []struct {
		r    *api.SwitchCommandRequest
		want []string
	}{
		{req(api.SwitchCommandShowBGPSummary), []string{Docker, "exec", "bgp", "vtysh", "-c", "show bgp vrf all summary json"}},
		{req(api.SwitchCommandShowIPRoute), []string{Docker, "exec", "bgp", "vtysh", "-c", "show ip route json"}},
		{&api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "default"}, []string{Docker, "exec", "bgp", "vtysh", "-c", "show ip route json"}},
		{&api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf-red"}, []string{Docker, "exec", "bgp", "vtysh", "-c", "show ip route vrf Vrf-red json"}},
	} {
		got, err := Argv(tt.r)
		if err != nil || !slices.Equal(got, tt.want) {
			t.Fatalf("Argv(%+v) = %q, %v; want %q", tt.r, got, err, tt.want)
		}
		for _, a := range got {
			if strings.Contains(a, "sh -c") || a == "sh" || a == "bash" || a == "/bin/sh" {
				t.Fatalf("argv %q runs a shell", got)
			}
		}
	}
	for _, n := range []api.SwitchCommandName{api.SwitchCommandShowVersion, api.SwitchCommandDiff, api.SwitchCommandReboot} {
		if argv, err := Argv(req(n)); err == nil {
			t.Fatalf("%s has argv %q", n, argv)
		}
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &LimitedBuffer{Limit: 5}
	for _, p := range []string{"abc", "defgh", "ij"} {
		if n, err := b.Write([]byte(p)); err != nil || n != len(p) {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if b.String() != "abcde" || b.Total() != 10 || !b.Truncated() {
		t.Fatalf("%q %d %v", b.String(), b.Total(), b.Truncated())
	}
	b = &LimitedBuffer{Limit: 4}
	_, _ = b.Write([]byte{'a', 0xff, 0xfe})
	if b.String() != "a�" || b.Truncated() {
		t.Fatalf("%q", b.String())
	}
}

func TestRedact(t *testing.T) {
	in := json.RawMessage(`{"name":"p1","password":"s3cret","auth":{"authKey":"k","community":"c","nested":[{"key":"v","ok":1}]},"tacacs_key":"t"}`)
	out := string(Redact(in))
	for _, secret := range []string{"s3cret", `"k"`, `"c"`, `"v"`, `"t"`} {
		if strings.Contains(out, secret) {
			t.Fatalf("%s leaked in %s", secret, out)
		}
	}
	if !strings.Contains(out, `"name":"p1"`) || !strings.Contains(out, `"ok":1`) {
		t.Fatalf("redacted too much: %s", out)
	}
	if got := string(Redact(json.RawMessage("not json password=x"))); strings.Contains(got, "password=x") {
		t.Fatalf("non-JSON shown: %s", got)
	}
	for k, secret := range map[string]bool{
		"password": true, "enable_password": true, "authPassword": true, "auth_key": true, "authKey": true, "key": true, "tacacskey": true,
		"snmp_rocommunity": true, "community": true, "joinToken": true, "send_password": true, "match_secret": true, "SNMP_USER_AUTH_PASSWORD": true,
		"send_community": false, "match_ext_community": false, "lacp_key": false, "name": false, "admin_status": false, "keepalive": false, "monkey": false,
	} {
		if secretKey(k) != secret {
			t.Errorf("secretKey(%q) = %v", k, !secret)
		}
	}
}

func TestFlatten(t *testing.T) {
	got := Flatten(json.RawMessage(`{"a":{"b":[1,{"c":"x"}]},"e":{}}`))
	want := map[string]string{"a.b[0]": "1", "a.b[1].c": `"x"`, "e": "{}"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q; want %q (%v)", k, got[k], v, got)
		}
	}
}

// Fit lists only the entries that differ, cuts at an element boundary with
// counts of what it left out, and always returns a whole JSON document.
func TestDiffReportFit(t *testing.T) {
	rep := DiffReport{SwitchConfig: "leaf", ExtraClaims: []string{"VRF/a", "VRF/b", "VRF/c"}}
	for i := range 50 {
		state := DiffInSync
		if i%5 == 0 {
			state = DiffDrifted
		}
		rep.Entries = append(rep.Entries, DiffEntry{Source: "VRF/x", State: state, Desired: json.RawMessage(`{"name":"` + strings.Repeat("x", 100) + `"}`)})
	}
	whole, b, err := rep.Fit(1 << 20)
	if err != nil || whole.Truncated || whole.InSyncEntries != 40 || len(whole.Entries) != 10 || b[len(b)-1] != '\n' || strings.Contains(string(b), "\n ") {
		t.Fatalf("whole: %v %+v", err, whole)
	}
	for _, limit := range []int{len(b) - 1, 600, 250, 160} {
		r := rep
		r.Entries = slices.Clone(rep.Entries)
		fitted, out, err := r.Fit(limit)
		if err != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
		// Fit does not change the report: a second call gives the same.
		again, out2, err := r.Fit(limit)
		if err != nil || !bytes.Equal(out, out2) || !reflect.DeepEqual(fitted, again) || len(r.Entries) != 50 || r.InSyncEntries != 0 {
			t.Fatalf("limit %d: second Fit: %v\n%s\n%s", limit, err, out, out2)
		}
		var back DiffReport
		if len(out) > limit || json.Unmarshal(out, &back) != nil {
			t.Fatalf("limit %d: %d bytes: %s", limit, len(out), out)
		}
		if !back.Truncated || len(back.Entries)+back.OmittedEntries != 10 || len(back.ExtraClaims)+back.OmittedExtraClaims != 3 || back.InSyncEntries != 40 || back.InSync() {
			t.Fatalf("limit %d: %+v", limit, back)
		}
	}
	r := rep
	if _, _, err := r.Fit(20); !errors.Is(err, ErrDiffTooLarge) {
		t.Fatalf("tiny limit: %v", err)
	}
}

// The switch starts a request only within its validity; a Reboot without
// one never.
func TestCheckValidity(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { return ptr(metav1.NewTime(now.Add(d))) }
	for _, tc := range []struct {
		name string
		r    api.SwitchCommandRequest
		want error
	}{
		{"within", api.SwitchCommandRequest{Command: api.SwitchCommandReboot, IssuedAt: at(-time.Minute), NotAfter: at(4 * time.Minute)}, nil},
		{"expired", api.SwitchCommandRequest{Command: api.SwitchCommandReboot, IssuedAt: at(-time.Hour), NotAfter: at(-time.Second)}, ErrExpired},
		{"skew tolerated", api.SwitchCommandRequest{Command: api.SwitchCommandReboot, IssuedAt: at(ClockSkew), NotAfter: at(ClockSkew + time.Minute)}, nil},
		{"future", api.SwitchCommandRequest{Command: api.SwitchCommandReboot, IssuedAt: at(ClockSkew + time.Second), NotAfter: at(time.Hour)}, ErrNotYetValid},
		{"reboot without", api.SwitchCommandRequest{Command: api.SwitchCommandReboot}, ErrExpired},
		{"read without", api.SwitchCommandRequest{Command: api.SwitchCommandShowVersion}, nil},
		{"read expired", api.SwitchCommandRequest{Command: api.SwitchCommandShowVersion, IssuedAt: at(-time.Hour), NotAfter: at(-time.Minute)}, ErrExpired},
	} {
		if err := CheckValidity(&tc.r, now); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	for _, r := range []api.SwitchCommandRequest{
		{ID: "a", Command: api.SwitchCommandReboot, IssuedAt: at(0)},
		{ID: "a", Command: api.SwitchCommandReboot, IssuedAt: at(0), NotAfter: at(0)},
		{ID: "a", Command: api.SwitchCommandReboot, IssuedAt: at(0), NotAfter: at(api.SwitchCommandMaxValidity + time.Second)},
	} {
		if _, err := Validate(&r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", r, err)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// A destructive request is checked against kube-apiserver's clock: the
// clocks must agree within ClockSkew, and the request must be valid on
// kube-apiserver's clock as well.
func TestCheckServerClock(t *testing.T) {
	server := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	r := &api.SwitchCommandRequest{ID: "r", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: server.Add(-61 * time.Minute)}, NotAfter: &metav1.Time{Time: server.Add(-time.Minute)}}
	// Behind by 30m: valid on the switch, expired in truth.
	if err := CheckValidity(r, server.Add(-30*time.Minute)); err != nil {
		t.Fatalf("the switch's clock alone: %v", err)
	}
	if err := CheckServerClock(r, server.Add(-30*time.Minute), server, time.Second); !errors.Is(err, ErrClockMismatch) {
		t.Fatalf("30m behind: %v", err)
	}
	// Within the skew, but expired on kube-apiserver's clock.
	if err := CheckServerClock(r, server.Add(-time.Minute-10*time.Second), server, time.Second); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired on the server: %v", err)
	}
	fresh := &api.SwitchCommandRequest{ID: "r", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: server}, NotAfter: &metav1.Time{Time: server.Add(5 * time.Minute)}}
	if err := CheckServerClock(fresh, server.Add(time.Minute), server, time.Second); err != nil {
		t.Fatalf("within the skew: %v", err)
	}
	future := &api.SwitchCommandRequest{ID: "r", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: server.Add(10 * time.Minute)}, NotAfter: &metav1.Time{Time: server.Add(15 * time.Minute)}}
	if err := CheckServerClock(future, server, server, time.Second); !errors.Is(err, ErrNotYetValid) || !strings.Contains(err.Error(), "issue it again with a new id") {
		t.Fatalf("issued in the future of the server: %v", err)
	}
}

// A NotYetValid refusal tells the operator to issue the request again, like
// ClockMismatch and Expired do: the refused id never runs.
func TestNotYetValidSaysIssueAgain(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	r := &api.SwitchCommandRequest{ID: "r", Command: api.SwitchCommandReboot,
		IssuedAt: ptr(metav1.NewTime(now.Add(10 * time.Minute))), NotAfter: ptr(metav1.NewTime(now.Add(15 * time.Minute)))}
	if err := CheckValidity(r, now); !errors.Is(err, ErrNotYetValid) || !strings.Contains(err.Error(), "issue it again with a new id") {
		t.Fatalf("%v", err)
	}
}

// A request is due to be reported its timeout plus RunningGrace after it
// started.
func TestReportDue(t *testing.T) {
	start := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	if got := ReportDue(&api.SwitchCommandRequest{TimeoutSeconds: 60}, start); !got.Equal(start.Add(time.Minute + RunningGrace)) {
		t.Fatal(got)
	}
	if got := ReportDue(&api.SwitchCommandRequest{}, start); !got.Equal(start.Add(DefaultTimeout + RunningGrace)) {
		t.Fatal(got)
	}
}
