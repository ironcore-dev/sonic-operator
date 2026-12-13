// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The record is created private, survives a new process (a new
// executedRecord on the same directory), refuses a recorded id, keeps an
// entry until executedRecordMargin after its notAfter, and fails closed on
// a file others can read.
func TestExecutedRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "commands")
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	req := &api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: now.Add(-time.Minute)}, NotAfter: &metav1.Time{Time: now.Add(4 * time.Minute)}}
	r := newExecutedRecord(dir)
	if e, err := r.Lookup("boot-1", now); err != nil || e != nil {
		t.Fatalf("empty record: %+v %v", e, err)
	}
	if err := r.Add(entryFor(req, "uid-1", "boot-a", now), now); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("directory: %v %v", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Join(dir, executedRecordFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, executedRecordFile+".tmp")); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}

	// A new process, also after a reboot.
	r = newExecutedRecord(dir)
	e, err := r.Lookup("boot-1", now.Add(time.Minute))
	if err != nil || e == nil || e.BootID != "boot-a" || e.UID != "uid-1" || !e.NotAfter.Equal(req.NotAfter.Time) {
		t.Fatalf("after a restart: %+v %v", e, err)
	}
	if err := r.Add(entryFor(req, "uid-2", "boot-b", now), now); err == nil || !strings.Contains(err.Error(), "already recorded") {
		t.Fatalf("second add of boot-1: %v", err)
	}
	// Kept until the margin after notAfter, then dropped.
	keep := req.NotAfter.Add(executedRecordMargin)
	if e, _ := r.Lookup("boot-1", keep); e == nil {
		t.Fatal("dropped before the margin passed")
	}
	if e, err := r.Lookup("boot-1", keep.Add(time.Second)); err != nil || e != nil {
		t.Fatalf("kept after the margin: %+v %v", e, err)
	}

	// Fail closed: a record others can read, and no record at all.
	if err := os.Chmod(filepath.Join(dir, executedRecordFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Lookup("boot-1", now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("0644 record: %v", err)
	}
	var none *executedRecord
	if _, err := none.Lookup("boot-1", now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("no record: %v", err)
	}
	if err := none.Add(entryFor(req, "", "", now), now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("no record: %v", err)
	}
}

// What the switchlet writes to status fits the CRD's bounds.
func TestFitCommandStatus(t *testing.T) {
	st := fitCommandStatus(api.SwitchCommandStatus{Message: strings.Repeat("m", 5000), BootID: "boot\n", ExecutedBy: "switch:leaf:t:1\x1b" + strings.Repeat("x", 400)})
	if len(st.Message) != commandMessageLimit || !strings.HasSuffix(st.Message, "...") {
		t.Fatalf("message: %d", len(st.Message))
	}
	if st.BootID != "" {
		t.Fatalf("boot ID: %q", st.BootID)
	}
	if len(st.ExecutedBy) != maxExecutedBy || strings.ContainsRune(st.ExecutedBy, 0x1b) || !strings.HasSuffix(st.ExecutedBy, "...") {
		t.Fatalf("executedBy: %q", st.ExecutedBy)
	}
	ok := api.SwitchCommandStatus{Message: "fine", BootID: "6f1c3c1e-0000-4000-8000-00000000000a", ExecutedBy: "switch:leaf:t:1"}
	if got := fitCommandStatus(ok); got != ok {
		t.Fatalf("changed a status that fits: %+v", got)
	}
}

func rebootRequest(now time.Time) *api.SwitchCommandRequest {
	return &api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: now.Add(-time.Minute)}, NotAfter: &metav1.Time{Time: now.Add(4 * time.Minute)}}
}

// The record directory is created with its missing parents, as the flag
// help and the docs say: on a switch without /var/lib/sonic-operator a
// Reboot is not refused for it. Every created component is private.
func TestExecutedRecordCreatesMissingParents(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "sonic-operator", "switchlet-commands")
	now := time.Now()
	r := newExecutedRecord(dir)
	if err := r.Usable(now); err != nil {
		t.Fatalf("record with a missing parent directory is unusable: %v", err)
	}
	if err := r.Add(entryFor(rebootRequest(now), "uid", "boot-a", now), now); err != nil {
		t.Fatalf("record with a missing parent directory is unusable: %v", err)
	}
	for _, p := range []string{filepath.Join(base, "sonic-operator"), dir} {
		if info, err := os.Lstat(p); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", p, info, err)
		}
	}
}

// The path to the record is refused when a component is a symbolic link,
// a parent others can write to (without the sticky bit), or a component
// owned by another user; the directory itself must be 0700 and the
// agent's, and so must the record file.
func TestExecutedRecordPathIsChecked(t *testing.T) {
	now := time.Now()
	base := t.TempDir()

	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	sticky := filepath.Join(base, "sticky")
	if err := os.Mkdir(sticky, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sticky, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dir  string
		want string
	}{
		{filepath.Join(link, "commands"), "symbolic link"},
		{link, "symbolic link"},
		{filepath.Join(open, "commands"), "can be written by everyone"},
	} {
		if err := newExecutedRecord(tc.dir).Usable(now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.dir, err)
		}
	}
	if err := newExecutedRecord(filepath.Join(sticky, "commands")).Usable(now); err != nil {
		t.Errorf("below a sticky directory: %v", err)
	}

	// Owned by another user: the directory, then the record file.
	dir := filepath.Join(base, "mine")
	r := newExecutedRecord(dir)
	if err := r.Add(entryFor(rebootRequest(now), "uid", "boot-a", now), now); err != nil {
		t.Fatal(err)
	}
	orig := processUID
	t.Cleanup(func() { processUID = orig })
	other := orig() + 1
	processUID = func() uint32 { return other }
	if _, err := r.Lookup("boot-1", now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), fmt.Sprintf("(uid %d)", other)) {
		t.Fatalf("a directory of another user: %v", err)
	}
	processUID = orig
	// A record file of another user in the agent's directory.
	if os.Geteuid() == 0 {
		if err := os.Chown(filepath.Join(dir, executedRecordFile), 65534, 65534); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Lookup("boot-1", now); !errors.Is(err, ErrRecordUnavailable) {
			t.Fatalf("a record file of another user: %v", err)
		}
		return
	}
	if _, err := readRecordFile(filepath.Join(dir, executedRecordFile)); err != nil {
		t.Fatal(err)
	}
	processUID = func() uint32 { return other }
	if _, err := readRecordFile(filepath.Join(dir, executedRecordFile)); err == nil || !strings.Contains(err.Error(), "owned by the agent's user") {
		t.Fatalf("a record file of another user: %v", err)
	}
}

// A full record or one that cannot be written is found unusable before the
// request is written as Running.
func TestExecutedRecordUsable(t *testing.T) {
	now := time.Now()
	dir := filepath.Join(t.TempDir(), "commands")
	r := newExecutedRecord(dir)
	if err := r.Usable(now); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := r.Usable(now); !errors.Is(err, ErrRecordUnavailable) {
			t.Fatalf("read-only directory: %v", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxExecutedRecords {
		req := rebootRequest(now)
		req.ID = fmt.Sprintf("old-%d", i)
		if err := r.Add(entryFor(req, "", "", now), now); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Usable(now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), "the most it keeps") {
		t.Fatalf("full record: %v", err)
	}
	// An id it holds is refused with errAlreadyRecorded.
	if err := r.Add(entryFor(&api.SwitchCommandRequest{ID: "old-1", Command: api.SwitchCommandReboot}, "", "", now), now); !errors.Is(err, errAlreadyRecorded) {
		t.Fatalf("recorded id: %v", err)
	}
}
