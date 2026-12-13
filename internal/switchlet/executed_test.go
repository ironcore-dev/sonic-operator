// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"errors"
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
