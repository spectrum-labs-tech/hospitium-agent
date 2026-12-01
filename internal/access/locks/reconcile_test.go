// SPDX-License-Identifier: Apache-2.0

package locks_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/sim"
)

var t0 = time.Date(2027, 1, 8, 12, 0, 0, 0, time.UTC)

const entity = "lock.front"

// schedule: one lock, owner slots 1-8, emergency 9-10 (no secret here), stays 11-14, and one
// stay with access from t0 for two days in slot 11.
func schedule() *v1.AccessSchedule {
	return &v1.AccessSchedule{
		ControllerID: 1, Version: 1,
		Units: []v1.AccessUnit{{UnitID: 1}},
		Locks: []v1.AccessLock{{LockID: 10, Entity: entity, UnitIDs: []int64{1}, CodeLength: 6,
			EmergencySlots: []int{9, 10}, StaySlotFirst: 11, StaySlotLast: 14}},
		Stays: []v1.AccessStay{{StayID: 100, UnitIDs: []int64{1}, CheckIn: t0, CheckOut: t0.Add(48 * time.Hour),
			AccessFrom: t0, AccessUntil: t0.Add(48 * time.Hour), Code: "482913",
			Slots: []v1.StaySlot{{LockID: 10, Slot: 11}}}},
	}
}

func newRec(d locks.Driver) *locks.Reconciler {
	return &locks.Reconciler{Driver: d, VerifyReads: 2, Attempts: 2, CommandTimeout: time.Second}
}

func pass(r *locks.Reconciler, s *v1.AccessSchedule, at time.Time, trusted bool) locks.Result {
	return r.Pass(context.Background(), locks.PlanLocks(s, at, trusted), at)
}

func codeOf(res locks.Result, stayID int64) v1.CodeStatus {
	for _, c := range res.Codes {
		if c.StayID == stayID {
			return c
		}
	}
	return v1.CodeStatus{}
}

func writes(l sim.Lock) []string {
	var out []string
	for _, c := range l.Log {
		if strings.HasPrefix(c, "set ") || strings.HasPrefix(c, "clear ") {
			out = append(out, c)
		}
	}
	return out
}

func touchedOwnerSlot(l sim.Lock) string {
	for _, c := range l.Log {
		var verb string
		var slot int
		if n, _ := fmt.Sscanf(c, "%s %d", &verb, &slot); n == 2 && slot < 9 {
			return c
		}
	}
	return ""
}

func TestStoreIsVerifiedAgainstTheLock(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		setup      func(*sim.Lock)
		wantState  string
		wantReason string
		wantOnLock bool
	}{
		{"stores and confirms", func(*sim.Lock) {}, v1.CodeConfirmed, "", true},
		{"one write silently ignored, the retry takes", func(l *sim.Lock) { l.IgnoreWrites = 1 }, v1.CodeConfirmed, "", true},
		// The cache shows the code (optimistic), so only a refresh finds out it never took.
		{"every write silently ignored", func(l *sim.Lock) { l.IgnoreAllWrites = true }, v1.CodeFailed, v1.ReasonNotConfirmed, false},
		{"duplicate of an owner's code is refused", func(l *sim.Lock) { l.Slots[3] = locks.Slot{InUse: true, Code: "482913"} }, v1.CodeFailed, v1.ReasonNotConfirmed, false},
		{"unreachable", func(l *sim.Lock) { l.Unreachable = true }, v1.CodeFailed, v1.ReasonLockUnreachable, false},
		{"slower than the command timeout", func(l *sim.Lock) { l.Latency = 2 * time.Second }, v1.CodeFailed, v1.ReasonLockUnreachable, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			lk := sim.NewLocks()
			lk.Update(entity, c.setup)
			r := newRec(lk)
			if c.name == "slower than the command timeout" {
				r.CommandTimeout = 20 * time.Millisecond
			}
			res := pass(r, schedule(), t0.Add(time.Hour), true)
			cs := codeOf(res, 100)
			if cs.State != c.wantState || cs.Reason != c.wantReason {
				t.Fatalf("code status %s/%s, want %s/%s", cs.State, cs.Reason, c.wantState, c.wantReason)
			}
			l := lk.Get(entity)
			onLock := l.Slots[11] == locks.Slot{InUse: true, Code: "482913"}
			if onLock != c.wantOnLock {
				t.Fatalf("code on the lock = %v, want %v (log %v)", onLock, c.wantOnLock, l.Log)
			}
			if s := touchedOwnerSlot(l); s != "" {
				t.Fatalf("touched an owner slot: %q", s)
			}
			if n := len(writes(l)); n > 2 {
				t.Fatalf("%d writes in one pass, want at most the 2 attempts: %v", n, writes(l))
			}
		})
	}
}

func TestFailedStoreIsRetriedUntilAccessCloses(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	lk.Update(entity, func(l *sim.Lock) { l.IgnoreAllWrites = true })
	r := newRec(lk)
	s := schedule()
	for i := range 3 {
		if cs := codeOf(pass(r, s, t0.Add(time.Duration(i+1)*time.Hour), true), 100); cs.State != v1.CodeFailed {
			t.Fatalf("pass %d: %s", i, cs.State)
		}
	}
	if n := len(writes(lk.Get(entity))); n != 6 {
		t.Fatalf("%d writes over 3 passes, want 6 (retried every pass)", n)
	}
	// The lock starts listening; the next pass gets it there.
	lk.Update(entity, func(l *sim.Lock) { l.IgnoreAllWrites = false })
	if cs := codeOf(pass(r, s, t0.Add(4*time.Hour), true), 100); cs.State != v1.CodeConfirmed {
		t.Fatalf("after the lock recovered: %s", cs.State)
	}
}

func TestDepartureRemovesTheCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		ignore    bool
		wantState string
	}{
		{"removed and read back gone", false, v1.CodeRemoved},
		{"clear silently ignored: retried, reported", true, v1.CodeRemoveFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			lk := sim.NewLocks()
			r := newRec(lk)
			s := schedule()
			if cs := codeOf(pass(r, s, t0.Add(time.Hour), true), 100); cs.State != v1.CodeConfirmed {
				t.Fatalf("arrival: %s", cs.State)
			}
			lk.Update(entity, func(l *sim.Lock) { l.IgnoreAllWrites = c.ignore })
			// A minute before access closes the code is still there: never removed early.
			pass(r, s, t0.Add(48*time.Hour-time.Minute), true)
			if !lk.Get(entity).Slots[11].InUse {
				t.Fatal("removed before access closed")
			}
			cs := codeOf(pass(r, s, t0.Add(48*time.Hour), true), 100)
			if cs.State != c.wantState {
				t.Fatalf("departure: %s/%s, want %s", cs.State, cs.Reason, c.wantState)
			}
			if c.ignore {
				before := len(writes(lk.Get(entity)))
				pass(r, s, t0.Add(49*time.Hour), true)
				if len(writes(lk.Get(entity))) == before {
					t.Fatal("a failed removal must be retried on every pass")
				}
			}
		})
	}
}

func TestForeignCodeInAnOwnedSlotIsRemoved(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	lk.PutForeign(entity, 13, "999999")
	lk.PutForeign(entity, 5, "123456") // the owner's slot: never touched or reported
	r := newRec(lk)
	res := pass(r, schedule(), t0.Add(time.Hour), true)
	l := lk.Get(entity)
	if l.Slots[13].InUse {
		t.Fatalf("foreign code left in owned slot 13: %v", l.Log)
	}
	if !l.Slots[5].InUse {
		t.Fatal("the owner's code in slot 5 was removed")
	}
	if s := touchedOwnerSlot(l); s != "" {
		t.Fatalf("touched an owner slot: %q", s)
	}
	var found bool
	for _, c := range res.Codes {
		if c.Slot == 5 {
			t.Fatal("reported an owner slot")
		}
		if c.Slot == 13 && c.StayID == 0 && c.State == v1.CodeRemoved && c.Reason == v1.ReasonUnaccountedCode {
			found = true
		}
	}
	if !found {
		t.Fatalf("the removal of an unaccounted code isn't reported: %+v", res.Codes)
	}
}

// A code put in an owned slot between audits, which the driver's cache doesn't show, is found at
// the next audit.
func TestAuditFindsWhatTheCacheHides(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	r := newRec(lk)
	r.AuditEvery = 6 * time.Hour
	s := schedule()
	pass(r, s, t0.Add(time.Hour), true)
	lk.PutForeign(entity, 14, "777777")
	pass(r, s, t0.Add(2*time.Hour), true)
	if !lk.Get(entity).Slots[14].InUse {
		t.Fatal("expected the cache to hide the code until the audit (test premise)")
	}
	pass(r, s, t0.Add(7*time.Hour+time.Minute), true)
	if lk.Get(entity).Slots[14].InUse {
		t.Fatal("the audit didn't find and remove the foreign code")
	}
}

func TestCompliantLockGetsOnlyReads(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	r := newRec(lk)
	s := schedule()
	pass(r, s, t0.Add(time.Hour), true)
	before := len(lk.Get(entity).Log)
	pass(r, s, t0.Add(time.Hour+time.Minute), true)
	l := lk.Get(entity)
	for _, c := range l.Log[before:] {
		if !strings.HasPrefix(c, "read ") && c != "status" {
			t.Fatalf("a compliant lock got %q", c)
		}
	}
}

func TestUntrustedClockAddsAndRemovesNothing(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	r := newRec(lk)
	s := schedule()
	// Confirmed while trusted, then the stay ends while the clock isn't trusted.
	pass(r, s, t0.Add(time.Hour), true)
	s.Stays = append(s.Stays, v1.AccessStay{StayID: 200, UnitIDs: []int64{1}, AccessFrom: t0, AccessUntil: t0.Add(72 * time.Hour),
		CheckIn: t0, CheckOut: t0.Add(72 * time.Hour), Code: "135790", Slots: []v1.StaySlot{{LockID: 10, Slot: 12}}})
	lk.PutForeign(entity, 13, "999999")
	before := len(writes(lk.Get(entity)))
	res := pass(r, s, t0.Add(50*time.Hour), false)
	l := lk.Get(entity)
	if len(writes(l)) != before {
		t.Fatalf("wrote with an untrusted clock: %v", writes(l)[before:])
	}
	if !l.Slots[11].InUse || !l.Slots[13].InUse || l.Slots[12].InUse {
		t.Fatal("slots changed with an untrusted clock")
	}
	if cs := codeOf(res, 100); cs.State != v1.CodeConfirmed || cs.Reason != v1.ReasonClockUntrusted {
		t.Fatalf("stay 100: %s/%s, want its last state, marked clock_untrusted", cs.State, cs.Reason)
	}
	if cs := codeOf(res, 200); cs.State != v1.CodeWaiting || cs.Reason != v1.ReasonClockUntrusted {
		t.Fatalf("stay 200: %s/%s", cs.State, cs.Reason)
	}
}

// serialChecker fails the test if two commands reach one lock at once.
type serialChecker struct {
	locks.Driver
	t        *testing.T
	mu       sync.Mutex
	inFlight map[string]int
	parallel int // max locks busy at once
	busy     int
}

func (s *serialChecker) enter(e string) func() {
	s.mu.Lock()
	s.inFlight[e]++
	s.busy++
	s.parallel = max(s.parallel, s.busy)
	if s.inFlight[e] > 1 {
		s.t.Errorf("two commands at once on %s", e)
	}
	s.mu.Unlock()
	return func() { s.mu.Lock(); s.inFlight[e]--; s.busy--; s.mu.Unlock() }
}

func (s *serialChecker) SetCode(ctx context.Context, e string, slot int, c string) error {
	defer s.enter(e)()
	return s.Driver.SetCode(ctx, e, slot, c)
}

func (s *serialChecker) Refresh(ctx context.Context, e string, slot int) error {
	defer s.enter(e)()
	return s.Driver.Refresh(ctx, e, slot)
}

func (s *serialChecker) Read(ctx context.Context, e string, slot int) (locks.Slot, error) {
	defer s.enter(e)()
	return s.Driver.Read(ctx, e, slot)
}

func TestOneCommandAtATimePerLock(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	s := schedule()
	for i := 2; i <= 4; i++ {
		e := fmt.Sprintf("lock.door%d", i)
		lk.Update(e, func(l *sim.Lock) { l.Latency = time.Millisecond })
		s.Locks = append(s.Locks, v1.AccessLock{LockID: int64(10 + i), Entity: e, UnitIDs: []int64{1}, CodeLength: 6,
			StaySlotFirst: 11, StaySlotLast: 14})
		s.Stays[0].Slots = append(s.Stays[0].Slots, v1.StaySlot{LockID: int64(10 + i), Slot: 11})
	}
	lk.Update(entity, func(l *sim.Lock) { l.Latency = time.Millisecond })
	chk := &serialChecker{Driver: lk, t: t, inFlight: map[string]int{}}
	res := newRec(chk).Pass(context.Background(), locks.PlanLocks(s, t0.Add(time.Hour), true), t0.Add(time.Hour))
	for _, c := range res.Codes {
		if c.StayID == 100 && c.State != v1.CodeConfirmed {
			t.Fatalf("lock %d: %s", c.LockID, c.State)
		}
	}
	if chk.parallel < 2 {
		t.Log("locks were not driven concurrently (allowed, but slower)")
	}
}

func TestWipeEmptiesEveryOwnedSlot(t *testing.T) {
	t.Parallel()
	lk := sim.NewLocks()
	r := newRec(lk)
	s := schedule()
	pass(r, s, t0.Add(time.Hour), true)
	lk.PutForeign(entity, 14, "777777")
	lk.PutForeign(entity, 2, "246810")
	p := locks.WipePlan(s.Locks)
	r.Forget()
	r.Pass(context.Background(), p, t0.Add(2*time.Hour))
	if u := r.Uncleared(p); len(u) != 0 {
		t.Fatalf("uncleared locks %v (log %v)", u, lk.Get(entity).Log)
	}
	l := lk.Get(entity)
	for slot := 9; slot <= 14; slot++ {
		if l.Slots[slot].InUse {
			t.Fatalf("slot %d still holds a code", slot)
		}
	}
	if !l.Slots[2].InUse {
		t.Fatal("the wipe removed the owner's code")
	}
	lk.Update(entity, func(l *sim.Lock) { l.Unreachable = true })
	r.Forget()
	r.Pass(context.Background(), p, t0.Add(3*time.Hour))
	if u := r.Uncleared(p); len(u) != 1 {
		t.Fatalf("an unreachable lock can't be known clear: %v", u)
	}
}

// codeRecorder is a sim lock that remembers every code it was asked to store.
type codeRecorder struct {
	*sim.Locks
	mu    sync.Mutex
	codes []string
}

func (c *codeRecorder) SetCode(ctx context.Context, e string, slot int, code string) error {
	c.mu.Lock()
	c.codes = append(c.codes, code)
	c.mu.Unlock()
	return c.Locks.SetCode(ctx, e, slot, code)
}

// A stay whose code arrives empty can't open a slot (nothing is stored, no empty code reaches the
// lock) and can't clear one (a code already there stays): it is reported failed instead.
func TestEmptyCodeNeitherOpensNorClears(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		before  *locks.Slot // what slot 11 holds before the empty code arrives
		wantIn  bool
		wantErr string
	}{
		{"an empty slot stays empty", nil, false, locks.ReasonNoCode},
		{"the stay's stored code stays", &locks.Slot{InUse: true, Code: "482913"}, true, locks.ReasonNoCode},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sl := sim.NewLocks()
			if c.before != nil {
				sl.Update(entity, func(l *sim.Lock) { l.Slots[11], l.Cache[11] = *c.before, *c.before })
			}
			d := &codeRecorder{Locks: sl}
			r := newRec(d)
			s := schedule()
			s.Stays[0].Code = ""
			for i := range 3 {
				res := pass(r, s, t0.Add(time.Duration(i+1)*time.Hour), true)
				if cs := codeOf(res, 100); cs.State != v1.CodeFailed || cs.Reason != c.wantErr {
					t.Fatalf("pass %d: %s/%s, want failed/%s", i, cs.State, cs.Reason, c.wantErr)
				}
			}
			l := sl.Get(entity)
			if w := writes(l); len(w) != 0 {
				t.Fatalf("an empty code wrote to the lock: %v", w)
			}
			if got := l.Slots[11]; got.InUse != c.wantIn || (c.wantIn && got.Code != c.before.Code) {
				t.Fatalf("slot 11 now %+v", got)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			for _, code := range d.codes {
				if code == "" {
					t.Fatal("an empty code reached the driver")
				}
			}
		})
	}
}

// The faults --simulate-fault puts on a simulated lock are caught by verification.
func TestSimulatedFaultsAreCaught(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		fault  func(*sim.Lock)
		state  string
		reason string
	}{
		{"stores are dropped", func(l *sim.Lock) { l.IgnoreSets = true }, v1.CodeFailed, v1.ReasonNotConfirmed},
		{"unreachable", func(l *sim.Lock) { l.Unreachable = true }, v1.CodeFailed, v1.ReasonLockUnreachable},
		{"no fault", func(*sim.Lock) {}, v1.CodeConfirmed, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sl := sim.NewLocks()
			sl.Template = c.fault
			res := pass(newRec(sl), schedule(), t0.Add(time.Hour), true)
			if cs := codeOf(res, 100); cs.State != c.state || cs.Reason != c.reason {
				t.Fatalf("%s/%s, want %s/%s", cs.State, cs.Reason, c.state, c.reason)
			}
		})
	}
}

// A removal is reported until Delivered says a report with it was accepted, even after the stay
// leaves the schedule, with the time it was first read back gone; only while its lock is planned.
func TestRemovalCarriedUntilDelivered(t *testing.T) {
	t.Parallel()
	closes := t0.Add(48 * time.Hour)
	cases := []struct {
		name      string
		deliver   bool // the report at closing was accepted
		dropLock  bool // the next schedule no longer has the lock
		wantAfter string
	}{
		{"accepted at once: not reported again", true, false, ""},
		{"not accepted: carried, observed at closing", false, false, v1.CodeRemoved},
		{"lock gone from the schedule: dropped", false, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			lk := sim.NewLocks()
			r := newRec(lk)
			pass(r, schedule(), t0.Add(time.Hour), true)
			res := pass(r, schedule(), closes, true)
			if cs := codeOf(res, 100); cs.State != v1.CodeRemoved {
				t.Fatalf("at closing: %s", cs.State)
			}
			if c.deliver {
				r.Delivered(res.Codes)
			}
			next := schedule()
			next.Stays = nil
			if c.dropLock {
				next.Locks = []v1.AccessLock{{LockID: 11, Entity: "lock.back", UnitIDs: []int64{1}, CodeLength: 6,
					StaySlotFirst: 11, StaySlotLast: 14}}
			}
			later := closes.Add(time.Hour)
			cs := codeOf(pass(r, next, later, true), 100)
			if cs.State != c.wantAfter {
				t.Fatalf("after the stay left the schedule: %q, want %q", cs.State, c.wantAfter)
			}
			if c.wantAfter != "" && (!cs.ObservedAt.Equal(closes) || cs.Slot != 11 || cs.LockID != 10) {
				t.Fatalf("carried removal %+v, want slot 11 on lock 10 observed at %s", cs, closes)
			}
		})
	}
}

// Removing a code names whose it was in the log (never the code itself).
func TestRemovalLogNamesTheStay(t *testing.T) {
	t.Parallel()
	var buf safeBuffer
	lk := sim.NewLocks()
	r := newRec(lk)
	r.Log = slog.New(slog.NewTextHandler(&buf, nil))
	pass(r, schedule(), t0.Add(time.Hour), true)
	next := schedule()
	next.Stays = nil // left the schedule: the code is removed as one it no longer accounts for
	pass(r, next, t0.Add(49*time.Hour), true)
	var line string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, `msg="lock code removed"`) {
			line = l
		}
	}
	if !strings.Contains(line, "slot=11") || !strings.Contains(line, "stay_id=100") {
		t.Fatalf("removal log line %q, want slot 11 and stay 100", line)
	}
	if strings.Contains(buf.String(), "482913") {
		t.Fatal("a code reached the log")
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
