// SPDX-License-Identifier: Apache-2.0

// Package clock decides whether the access service may act on the hub's clock. Every code it adds
// or removes, and every climate change it makes, depends on the time; a clock that is wrong in
// either direction would let a guest in early or lock one out. When the clock isn't trusted the
// service adds nothing, removes nothing and holds climate where it is.
package clock

import (
	"context"
	"time"
)

// Sync is what the operating system says about time synchronization since boot.
type Sync int

const (
	SyncUnknown Sync = iota // the platform can't tell (not Linux, no systemd, no timedatectl)
	SyncNo
	SyncYes
)

// Source gathers the facts about this machine's clock.
type Source interface {
	// Synchronized reports whether the clock has been synchronized since boot.
	Synchronized(ctx context.Context) Sync
	// HasHardwareClock reports whether the machine has a battery-backed clock that keeps time
	// across a restart without a network.
	HasHardwareClock(ctx context.Context) bool
}

// Facts are everything the decision looks at.
type Facts struct {
	Now          time.Time
	Synchronized Sync
	HardwareRTC  bool
	// LastSaved is the last time the service recorded while it trusted its clock; zero if never.
	LastSaved time.Time
	// ScheduleServerTime is the stored schedule's ServerTime; zero without a schedule.
	ScheduleServerTime time.Time
	// FreshServerTime is the control plane's time from an answer received in this pass; zero when
	// the control plane wasn't reached.
	FreshServerTime time.Time
}

// Tolerance absorbs the difference between two honest clocks and the time an answer spends in
// flight. A hub clock further than this behind a time it has already seen, or ahead of the
// control plane's time in a fresh answer, is not trusted.
const Tolerance = 5 * time.Minute

// Verdict is the decision with its reason, for logs and reports.
type Verdict struct {
	Trusted bool
	Reason  string
}

// Judge decides. Synchronized since boot is trusted outright. Otherwise the machine needs a
// hardware clock, and its time must not be before the last time the service saved, nor before
// the newest schedule's server time, nor (when the control plane answered this pass) more than
// Tolerance ahead of the control plane. A machine that can't say whether it is synchronized and
// has no hardware clock is not trusted.
func Judge(f Facts) Verdict {
	if f.Synchronized == SyncYes {
		return Verdict{Trusted: true, Reason: "synchronized"}
	}
	if !f.HardwareRTC {
		return Verdict{Reason: "not synchronized since boot and no hardware clock"}
	}
	floor := f.LastSaved
	if f.ScheduleServerTime.After(floor) {
		floor = f.ScheduleServerTime
	}
	if !floor.IsZero() && f.Now.Before(floor.Add(-Tolerance)) {
		return Verdict{Reason: "hardware clock is behind a time already seen"}
	}
	if !f.FreshServerTime.IsZero() && f.Now.After(f.FreshServerTime.Add(Tolerance)) {
		return Verdict{Reason: "hardware clock is ahead of the control plane"}
	}
	return Verdict{Trusted: true, Reason: "hardware clock"}
}

// Fixed is a Source with fixed answers (tests, and platforms where the operator vouches).
type Fixed struct {
	Sync Sync
	RTC  bool
}

func (f Fixed) Synchronized(context.Context) Sync     { return f.Sync }
func (f Fixed) HasHardwareClock(context.Context) bool { return f.RTC }
