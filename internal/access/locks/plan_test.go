// SPDX-License-Identifier: Apache-2.0

package locks

import (
	"encoding/base64"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

var t0 = time.Date(2027, 1, 8, 12, 0, 0, 0, time.UTC)

const week = 7 * 24 * 60 * 60

var secret = base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

func baseSchedule() *v1.AccessSchedule {
	return &v1.AccessSchedule{
		ControllerID: 1, Version: 1, ServerTime: t0,
		Units: []v1.AccessUnit{
			{UnitID: 1, EmergencySecret: secret, EmergencyPeriodSeconds: week},
			{UnitID: 2},
		},
		Locks: []v1.AccessLock{
			{LockID: 10, Entity: "lock.front", UnitIDs: []int64{1, 2}, CodeLength: 6, EmergencySlots: []int{9, 10}, StaySlotFirst: 11, StaySlotLast: 14},
		},
	}
}

func stay(id int64, unit int64, from, until time.Time, code string, slot int) v1.AccessStay {
	return v1.AccessStay{StayID: id, UnitIDs: []int64{unit}, CheckIn: from, CheckOut: until,
		AccessFrom: from, AccessUntil: until, Code: code, Slots: []v1.StaySlot{{LockID: 10, Slot: slot}}}
}

func slotPlan(p Plan, lockID int64, slot int) (SlotPlan, bool) {
	for _, lp := range p.Locks {
		if lp.LockID != lockID {
			continue
		}
		for _, sp := range lp.Slots {
			if sp.Slot == slot {
				return sp, true
			}
		}
	}
	return SlotPlan{}, false
}

func intentFor(p Plan, ref Ref) (Intent, bool) {
	for _, in := range p.Intents {
		if in.Ref == ref {
			return in, true
		}
	}
	return Intent{}, false
}

func TestPlanStayWindow(t *testing.T) {
	t.Parallel()
	from, until := t0, t0.Add(48*time.Hour)
	cases := []struct {
		name      string
		at        time.Time
		trusted   bool
		wantWant  Want
		wantPhase Phase
	}{
		{"a second before access opens", from.Add(-time.Second), true, Empty, Waiting},
		{"as access opens", from, true, Code, Open},
		{"during the stay", from.Add(time.Hour), true, Code, Open},
		{"as access closes", until, true, Empty, Closed},
		{"after", until.Add(time.Hour), true, Empty, Closed},
		{"untrusted clock during the stay", from.Add(time.Hour), false, Hold, Unknown},
		{"untrusted clock after the stay", until.Add(time.Hour), false, Hold, Unknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := baseSchedule()
			s.Stays = []v1.AccessStay{stay(100, 1, from, until, "482913", 11)}
			p := PlanLocks(s, c.at, c.trusted)
			sp, ok := slotPlan(p, 10, 11)
			if !ok || sp.Want != c.wantWant {
				t.Fatalf("slot 11: %+v, want %v", sp, c.wantWant)
			}
			if c.wantWant == Code && (sp.Code != "482913" || sp.Ref.StayID != 100) {
				t.Fatalf("slot 11 holds the wrong code: %+v", sp)
			}
			in, ok := intentFor(p, Ref{StayID: 100})
			if !ok || in.Phase != c.wantPhase {
				t.Fatalf("intent %+v, want phase %v", in, c.wantPhase)
			}
		})
	}
}

func TestPlanOwnsOnlyItsSlots(t *testing.T) {
	t.Parallel()
	s := baseSchedule()
	p := PlanLocks(s, t0.Add(72*time.Hour), true)
	var got []int
	for _, sp := range p.Locks[0].Slots {
		got = append(got, sp.Slot)
		if sp.Slot > 10 && sp.Want != Empty {
			t.Errorf("slot %d with no stay should be empty, got %v", sp.Slot, sp.Want)
		}
	}
	want := []int{9, 10, 11, 12, 13, 14}
	if len(got) != len(want) {
		t.Fatalf("owned slots %v, want %v (never the owner's 1-8)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("owned slots %v, want %v", got, want)
		}
	}
}

func TestPlanEmergencyCodes(t *testing.T) {
	t.Parallel()
	start := time.Unix(100*week, 0).UTC()
	cases := []struct {
		name      string
		at        time.Time
		slots     []int
		unitOrder []int64
		want      map[int]int64 // slot -> period; absent slots are empty
	}{
		{"mid period: one code", start.Add(72 * time.Hour), []int{9, 10}, []int64{1, 2}, map[int]int64{9: 100}},
		{"a day before rotating: both, in different slots", start.Add(6*24*time.Hour + time.Hour), []int{9, 10}, []int64{1, 2}, map[int]int64{9: 100, 10: 101}},
		{"just rotated: the old one still works", start.Add(time.Hour), []int{9, 10}, []int64{1, 2}, map[int]int64{10: 99, 9: 100}},
		{"one emergency slot keeps only the current code", start.Add(6*24*time.Hour + time.Hour), []int{9}, []int64{1, 2}, map[int]int64{9: 100}},
		{"a shared lock takes codes from its first unit only (here one without a secret)", start.Add(72 * time.Hour), []int{9, 10}, []int64{2, 1}, map[int]int64{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := baseSchedule()
			s.Locks[0].EmergencySlots = c.slots
			s.Locks[0].UnitIDs = c.unitOrder
			p := PlanLocks(s, c.at, true)
			for _, slot := range c.slots {
				sp, _ := slotPlan(p, 10, slot)
				per, want := c.want[slot]
				if !want {
					if sp.Want != Empty {
						t.Errorf("slot %d: %+v, want empty", slot, sp)
					}
					continue
				}
				code := v1.EmergencyCode([]byte("0123456789abcdef0123456789abcdef"), per, 6)
				if sp.Want != Code || sp.Code != code || sp.Ref != (Ref{EmergencyUnitID: 1, EmergencyPeriod: per}) {
					t.Errorf("slot %d: %+v, want period %d code %s", slot, sp, per, code)
				}
			}
		})
	}
}

func TestPlanRefusesWhatCantBePlaced(t *testing.T) {
	t.Parallel()
	from, until := t0, t0.Add(48*time.Hour)
	at := t0.Add(time.Hour)
	cases := []struct {
		name   string
		edit   func(*v1.AccessSchedule)
		ref    int64
		reason string
	}{
		{"an owner slot", func(s *v1.AccessSchedule) { s.Stays = []v1.AccessStay{stay(1, 1, from, until, "482913", 3)} }, 1, ReasonSlotNotOwned},
		{"an emergency slot", func(s *v1.AccessSchedule) { s.Stays = []v1.AccessStay{stay(1, 1, from, until, "482913", 9)} }, 1, ReasonSlotNotOwned},
		{"wrong length", func(s *v1.AccessSchedule) { s.Stays = []v1.AccessStay{stay(1, 1, from, until, "4829", 11)} }, 1, ReasonCodeFormat},
		{"not digits", func(s *v1.AccessSchedule) { s.Stays = []v1.AccessStay{stay(1, 1, from, until, "48291a", 11)} }, 1, ReasonCodeFormat},
		{"a unit the lock doesn't serve", func(s *v1.AccessSchedule) { s.Stays = []v1.AccessStay{stay(1, 3, from, until, "482913", 11)} }, 1, v1.ReasonLockNotServing},
		{"a lock not in the schedule", func(s *v1.AccessSchedule) {
			st := stay(1, 1, from, until, "482913", 11)
			st.Slots[0].LockID = 99
			s.Stays = []v1.AccessStay{st}
		}, 1, ReasonUnknownLock},
		{"two open stays in one slot: the later start loses", func(s *v1.AccessSchedule) {
			s.Stays = []v1.AccessStay{stay(2, 1, from.Add(30*time.Minute), until, "111222", 11), stay(1, 1, from, until, "482913", 11)}
		}, 2, v1.ReasonSlotConflict},
		{"the same code twice on a lock", func(s *v1.AccessSchedule) {
			s.Stays = []v1.AccessStay{stay(1, 1, from, until, "482913", 11), stay(2, 2, from.Add(time.Minute), until, "482913", 12)}
		}, 2, v1.ReasonDuplicateCode},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := baseSchedule()
			c.edit(s)
			p := PlanLocks(s, at, true)
			in, ok := intentFor(p, Ref{StayID: c.ref})
			if !ok || in.Phase != Invalid || in.Reason != c.reason {
				t.Fatalf("intent %+v, want invalid %s", in, c.reason)
			}
			for _, lp := range p.Locks {
				for _, sp := range lp.Slots {
					if sp.Ref.StayID == c.ref {
						t.Fatalf("a code that can't be placed was planned into slot %d", sp.Slot)
					}
					if sp.Slot < 9 {
						t.Fatalf("planned an owner slot %d", sp.Slot)
					}
				}
			}
		})
	}
}

func TestPlanLeavesABrokenLockAlone(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*v1.AccessLock){
		"no code length":  func(l *v1.AccessLock) { l.CodeLength = 0 },
		"slot zero":       func(l *v1.AccessLock) { l.EmergencySlots = []int{0} },
		"thousands slots": func(l *v1.AccessLock) { l.StaySlotLast = 5000 },
		"no entity":       func(l *v1.AccessLock) { l.Entity = "" },
	} {
		s := baseSchedule()
		edit(&s.Locks[0])
		if p := PlanLocks(s, t0, true); len(p.Locks) != 0 {
			t.Errorf("%s: planned %+v; a lock described this badly must not be touched", name, p.Locks)
		}
	}
}

func TestWipePlanEmptiesEveryOwnedSlot(t *testing.T) {
	t.Parallel()
	p := WipePlan(baseSchedule().Locks)
	if !p.Trusted || len(p.Locks) != 1 || len(p.Locks[0].Slots) != 6 {
		t.Fatalf("wipe plan %+v", p)
	}
	for _, sp := range p.Locks[0].Slots {
		if sp.Want != Empty {
			t.Fatalf("slot %d: %v", sp.Slot, sp.Want)
		}
	}
}

// An empty code is never stored and never an order to clear: while the stay's access is open the
// slot is held as it is, and the stay is reported failed.
func TestPlanEmptyCode(t *testing.T) {
	t.Parallel()
	from, until := t0, t0.Add(48*time.Hour)
	cases := []struct {
		name       string
		stays      []v1.AccessStay
		at         time.Time
		wantWant   Want
		wantIntent bool
	}{
		{"open, with a slot: held, not cleared", []v1.AccessStay{stay(1, 1, from, until, "", 11)}, from.Add(time.Hour), Hold, true},
		{"waiting, with a slot: nothing to hold", []v1.AccessStay{stay(1, 1, from, until, "", 11)}, from.Add(-time.Hour), Empty, true},
		{"closed, with a slot: emptied because access ended", []v1.AccessStay{stay(1, 1, from, until, "", 11)}, until.Add(time.Hour), Empty, true},
		{"no code and no slots: names no lock at all", []v1.AccessStay{func() v1.AccessStay {
			s := stay(1, 1, from, until, "", 11)
			s.Slots = nil
			return s
		}()}, from.Add(time.Hour), Empty, false},
		{"a departed stay's slot is not held for it", []v1.AccessStay{
			stay(2, 1, from.Add(-72*time.Hour), from.Add(-time.Hour), "135790", 11),
			stay(1, 1, from, until, "", 11),
		}, from.Add(time.Hour), Empty, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := baseSchedule()
			s.Stays = c.stays
			p := PlanLocks(s, c.at, true)
			sp, _ := slotPlan(p, 10, 11)
			if sp.Want != c.wantWant || sp.Code != "" {
				t.Fatalf("slot 11: %+v, want %v and no code", sp, c.wantWant)
			}
			in, ok := intentFor(p, Ref{StayID: 1})
			if ok != c.wantIntent {
				t.Fatalf("intent %+v present=%v, want %v", in, ok, c.wantIntent)
			}
			if ok && (in.Phase != Invalid || in.Reason != ReasonNoCode) {
				t.Fatalf("intent %+v, want invalid %s", in, ReasonNoCode)
			}
		})
	}
}

// A stay's code outlives its checkout: it leaves the lock at AccessUntil, never at CheckOut.
func TestPlanKeepsTheCodeUntilAccessUntil(t *testing.T) {
	t.Parallel()
	checkOut := t0.Add(48 * time.Hour)
	st := stay(1, 1, t0, checkOut.Add(30*time.Minute), "482913", 11)
	st.CheckOut = checkOut
	for _, c := range []struct {
		name string
		at   time.Time
		want Want
	}{
		{"at checkout", checkOut, Code},
		{"in the grace after checkout", checkOut.Add(29 * time.Minute), Code},
		{"at access end", checkOut.Add(30 * time.Minute), Empty},
	} {
		s := baseSchedule()
		s.Stays = []v1.AccessStay{st}
		if sp, _ := slotPlan(PlanLocks(s, c.at, true), 10, 11); sp.Want != c.want {
			t.Errorf("%s: slot 11 %v, want %v", c.name, sp.Want, c.want)
		}
	}
}

func TestAttributeUnlocks(t *testing.T) {
	t.Parallel()
	start := time.Unix(100*week, 0).UTC()
	at := start.Add(72 * time.Hour)
	s := baseSchedule()
	s.Stays = []v1.AccessStay{stay(7, 1, at.Add(-time.Hour), at.Add(time.Hour), "482913", 12)}
	cases := []struct {
		name string
		u    Unlock
		ref  Ref
		ok   bool
	}{
		{"a stay's slot", Unlock{Entity: "lock.front", Slot: 12, At: at}, Ref{StayID: 7}, true},
		{"the emergency slot", Unlock{Entity: "lock.front", Slot: 9, At: at}, Ref{EmergencyUnitID: 1, EmergencyPeriod: 100}, true},
		{"an owner's slot", Unlock{Entity: "lock.front", Slot: 2, At: at}, Ref{}, false},
		{"a stay's slot outside its access", Unlock{Entity: "lock.front", Slot: 12, At: at.Add(2 * time.Hour)}, Ref{}, false},
		{"another lock", Unlock{Entity: "lock.back", Slot: 12, At: at}, Ref{}, false},
	}
	for _, c := range cases {
		lockID, ref, ok := Attribute(s, c.u)
		if ok != c.ok || ref != c.ref || (ok && lockID != 10) {
			t.Errorf("%s: lock %d ref %+v ok %v, want %+v %v", c.name, lockID, ref, ok, c.ref, c.ok)
		}
	}
}
