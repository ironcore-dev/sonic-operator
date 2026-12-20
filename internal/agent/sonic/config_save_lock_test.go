// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// With host units, a save of the running configuration holds the config
// save lock that the generated ZTP script takes around its hostname save,
// and waits while the script holds it (kubermatic-labs/sonic-operator#176).
func TestConfigSaveHoldsTheZTPLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "units")
	m := &SonicAgent{}
	if err := m.SetHostUnits(nativeprog.HostDir{Container: dir, Host: dir}); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, nativeprog.ConfigSaveLock)
	held := func() bool {
		f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
			return false
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatal(err)
		}
		return true
	}
	var saves atomic.Int32
	m.saveConfig = func(context.Context) *agent.Status {
		saves.Add(1)
		if m.hostUnits != nil && !held() {
			t.Error("config saved without the config save lock")
		}
		return nil
	}
	if st := m.saveConfigLocked(t.Context()); st != nil {
		t.Fatal(st)
	}
	if saves.Load() != 1 || held() {
		t.Fatalf("saves %d, lock still held %v", saves.Load(), held())
	}

	// The ZTP script holds the lock: the save waits and then gives up
	// without saving.
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if st := m.saveConfigLocked(ctx); st == nil || st.Code == 0 || saves.Load() != 1 {
		t.Fatalf("saved while the ZTP script held the lock: %v, saves %d", st, saves.Load())
	}
	// Released, the save goes ahead.
	done := make(chan *agent.Status, 1)
	go func() { done <- m.saveConfigLocked(t.Context()) }()
	time.Sleep(50 * time.Millisecond)
	if saves.Load() != 1 {
		t.Fatal("saved while the lock was held")
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	if st := <-done; st != nil || saves.Load() != 2 {
		t.Fatalf("after release: %v, saves %d", st, saves.Load())
	}

	// Without host units there is no shared directory and no lock.
	m.hostUnits = nil
	if st := m.saveConfigLocked(t.Context()); st != nil || saves.Load() != 3 {
		t.Fatalf("without host units: %v", st)
	}
}

// The lock's holder can be another save of the agent as well as the ZTP
// script's hostname save; the error names both (kubermatic-labs/sonic-operator#209).
func TestConfigSaveLockErrorNamesEitherHolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "units")
	m := &SonicAgent{}
	if err := m.SetHostUnits(nativeprog.HostDir{Container: dir, Host: dir}); err != nil {
		t.Fatal(err)
	}
	unlock, err := m.lockConfigSave(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = m.lockConfigSave(ctx)
	if err == nil || !strings.Contains(err.Error(), "held by another save (another agent save or the ZTP script's hostname save)") {
		t.Fatalf("error %v", err)
	}
}
