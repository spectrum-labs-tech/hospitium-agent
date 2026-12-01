// SPDX-License-Identifier: Apache-2.0

package locks_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/sim"
)

// codesAt are every status res has for the slot on lock 10.
func codesAt(res locks.Result, slot int) []v1.CodeStatus {
	var out []v1.CodeStatus
	for _, c := range res.Codes {
		if c.LockID == 10 && c.Slot == slot {
			out = append(out, c)
		}
	}
	return out
}

// A closed stay stays in the schedule for v1.ClosedStayDays: its slot must be empty, and its code
// is reported with its stay, removed or remove_failed, on every pass, exactly once per report, with
// no warning for a normal departure. Each report is accepted (Delivered), as against a live control
// plane.
func TestClosedStayIsReportedWithItsStay(t *testing.T) {
	t.Parallel()
	closes := t0.Add(48 * time.Hour)
	for _, c := range []struct {
		name       string
		clearFails bool
		want       string
	}{
		{"a normal departure: removed, and it stays removed", false, v1.CodeRemoved},
		{"a lock that ignores clears: remove_failed with the stay, still trying", true, v1.CodeRemoveFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var buf safeBuffer
			lk := sim.NewLocks()
			r := newRec(lk)
			r.Log = slog.New(slog.NewTextHandler(&buf, nil))
			s := schedule()
			pass(r, s, t0.Add(time.Hour), true)
			lk.Update(entity, func(l *sim.Lock) { l.IgnoreClears = c.clearFails })
			for i, at := range []time.Time{closes, closes.Add(time.Minute), closes.Add(time.Hour), closes.Add(48 * time.Hour)} {
				res := pass(r, s, at, true)
				got := codesAt(res, 11)
				if len(got) != 1 {
					t.Fatalf("pass %d: %d statuses for slot 11: %+v", i, len(got), got)
				}
				if cs := got[0]; cs.StayID != 100 || cs.State != c.want || (c.clearFails && cs.Reason == "") {
					t.Fatalf("pass %d: %+v, want %s for stay 100", i, cs, c.want)
				}
				r.Delivered(res.Codes)
			}
			if held := lk.Get(entity).Slots[11].InUse; held != c.clearFails {
				t.Fatalf("slot 11 in use: %v", held)
			}
			if strings.Contains(buf.String(), "level=WARN msg=\"removing a code") {
				t.Fatalf("a departure was logged as a code nobody accounts for:\n%s", buf.String())
			}
		})
	}
}

// A code nobody accounts for names neither a stay nor an emergency code and always carries
// ReasonUnaccountedCode, including while it won't go; it is warned about once.
func TestUnaccountedCodeThatWontGo(t *testing.T) {
	t.Parallel()
	var buf safeBuffer
	lk := sim.NewLocks()
	lk.PutForeign(entity, 13, "999999")
	lk.Update(entity, func(l *sim.Lock) { l.IgnoreClears = true })
	r := newRec(lk)
	r.Log = slog.New(slog.NewTextHandler(&buf, nil))
	for i := range 3 {
		got := codesAt(pass(r, schedule(), t0.Add(time.Duration(i+1)*time.Hour), true), 13)
		if len(got) != 1 {
			t.Fatalf("pass %d: %+v", i, got)
		}
		if cs := got[0]; cs.StayID != 0 || cs.EmergencyUnitID != 0 || cs.State != v1.CodeRemoveFailed || cs.Reason != v1.ReasonUnaccountedCode {
			t.Fatalf("pass %d: %+v", i, cs)
		}
	}
	if n := strings.Count(buf.String(), "removing a code the schedule doesn't account for"); n != 1 {
		t.Fatalf("warned %d times, want once", n)
	}
}

// A code's ObservedAt is when the lock was last read for it, kept across passes that don't read it
// again, never the report's time.
func TestObservedAtIsTheReadBack(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	r := newRec(lk)
	r.AuditEvery = 24 * time.Hour
	clock := t0.Add(time.Hour)
	r.Now = func() time.Time { return clock }
	s := schedule()

	first := codeOf(pass(r, s, t0.Add(time.Hour), true), 100)
	if first.State != v1.CodeConfirmed || !first.ObservedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("first pass %+v", first)
	}
	// Two hours later the cache still shows the code, so the slot isn't read from the lock again.
	clock = t0.Add(3 * time.Hour)
	if cs := codeOf(pass(r, s, clock, true), 100); !cs.ObservedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("a pass that didn't read the lock moved ObservedAt to %s", cs.ObservedAt)
	}
	// The departure reads the slot back gone: that read is when it was observed.
	closes := t0.Add(48 * time.Hour)
	clock = closes.Add(5 * time.Second)
	if cs := codeOf(pass(r, s, closes, true), 100); cs.State != v1.CodeRemoved || !cs.ObservedAt.Equal(clock) {
		t.Fatalf("departure %+v, want observed at the read back %s", cs, clock)
	}
}
