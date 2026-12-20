// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// BootTime is a point on the boot-relative clock: the kernel boot ID and the
// seconds since boot. Deadlines on this clock do not move with NTP steps and
// expire on reboot.
type BootTime struct {
	ID      string
	Seconds float64
}

// Clock reads the boot-relative clock.
type Clock interface {
	Now() (BootTime, error)
}

// SystemClock reads /proc/sys/kernel/random/boot_id and /proc/uptime.
type SystemClock struct{}

// Now implements Clock.
func (SystemClock) Now() (BootTime, error) {
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return BootTime{}, fmt.Errorf("read boot ID: %w", err)
	}
	uptime, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return BootTime{}, fmt.Errorf("read uptime: %w", err)
	}
	fields := strings.Fields(string(uptime))
	if len(fields) != 2 {
		return BootTime{}, fmt.Errorf("unexpected /proc/uptime format")
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	bootID := strings.TrimSpace(string(id))
	if err != nil || seconds < 0 || len(bootID) != 36 {
		return BootTime{}, fmt.Errorf("unexpected boot clock values")
	}
	return BootTime{ID: bootID, Seconds: seconds}, nil
}
