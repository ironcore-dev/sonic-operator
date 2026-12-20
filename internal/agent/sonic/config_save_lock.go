// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// lockConfigSave takes the config save lock, an flock on
// nativeprog.ConfigSaveLock in the host unit directory, for one save of the
// running configuration to /etc/sonic/config_db.json. The generated ZTP
// script takes the same lock around its read-modify-rename of that file
// (the hostname), so neither puts back what the other just saved. The host
// unit directory is the one directory both the agent and the host see.
// Without host units there is no such directory and no lock. The holder the
// agent waits for is either the ZTP script's hostname save or another save of
// an agent (another save in flight, or an agent process being replaced).
func (m *SonicAgent) lockConfigSave(ctx context.Context) (func(), error) {
	if m.hostUnits == nil {
		return func() {}, nil
	}
	path := filepath.Join(m.hostUnits.Dir().Container, nativeprog.ConfigSaveLock)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("config save lock %s: %w", path, err)
	}
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("config save lock %s: %w", path, err)
		}
		if err := txn.Backoff(ctx, 10*time.Millisecond); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("config save lock %s held by another save (another agent save or the ZTP script's hostname save): %w", path, err)
		}
	}
}
