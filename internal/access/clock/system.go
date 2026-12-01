// SPDX-License-Identifier: Apache-2.0

package clock

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// System reads the facts from this machine. On Linux it asks systemd: the file
// /run/systemd/timesync/synchronized exists once systemd-timesyncd has synchronized since boot,
// and otherwise `timedatectl show -p NTPSynchronized --value` reports the kernel's view, which any
// NTP daemon sets. A hardware clock is /sys/class/rtc/rtc0. Elsewhere both answers are unknown and
// false, so the service trusts its clock there only if a Source says it is synchronized.
type System struct {
	// Root prefixes every path read (tests); empty in production.
	Root string
	// Timedatectl is the command to run; empty means "timedatectl" on the PATH.
	Timedatectl string
}

func (s System) Synchronized(ctx context.Context) Sync {
	if runtime.GOOS != "linux" && s.Root == "" {
		return SyncUnknown
	}
	if _, err := os.Stat(s.Root + "/run/systemd/timesync/synchronized"); err == nil {
		return SyncYes
	}
	if s.Root != "" && s.Timedatectl == "" {
		return SyncUnknown
	}
	name := s.Timedatectl
	if name == "" {
		name = "timedatectl"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, "show", "-p", "NTPSynchronized", "--value").Output() //nolint:gosec // fixed command, configured by the operator
	if err != nil {                                                                                 // not installed, no systemd, or it failed: nothing known
		return SyncUnknown
	}
	return parseNTPSynchronized(string(out))
}

func (s System) HasHardwareClock(context.Context) bool {
	if runtime.GOOS != "linux" && s.Root == "" {
		return false
	}
	_, err := os.Stat(s.Root + "/sys/class/rtc/rtc0")
	return err == nil
}

func parseNTPSynchronized(out string) Sync {
	switch strings.TrimSpace(out) {
	case "yes":
		return SyncYes
	case "no":
		return SyncNo
	default:
		return SyncUnknown
	}
}
