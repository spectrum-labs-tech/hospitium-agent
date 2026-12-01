// SPDX-License-Identifier: Apache-2.0

// Package locks keeps door-lock codes in step with the stored schedule. The planner is pure: from
// the schedule, the time and whether the clock is trusted it computes the exact content of every
// slot the service owns on every lock. The reconciler makes the locks match through a Driver, one
// command at a time per lock, and counts nothing as done until it has read it back from the lock.
package locks

import (
	"cmp"
	"encoding/base64"
	"slices"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// Ref names whose code a slot holds: a stay, or a unit's emergency code for one period. The zero
// Ref is a code nobody accounts for.
type Ref struct {
	StayID          int64
	EmergencyUnitID int64
	EmergencyPeriod int64
}

func (r Ref) IsZero() bool { return r == Ref{} }

// Want is what a slot should hold.
type Want int

const (
	// Hold: leave the slot alone (the clock isn't trusted).
	Hold Want = iota
	// Empty: nothing may be in the slot.
	Empty
	// Code: exactly Code must be in the slot.
	Code
)

// SlotPlan is one owned slot's desired content.
type SlotPlan struct {
	Slot int
	Want Want
	Code string
	Ref  Ref
}

// LockPlan is every owned slot on one lock, in slot order.
type LockPlan struct {
	LockID int64
	Entity string
	// BatteryEntity is where the lock's battery is read; empty means on the lock itself.
	BatteryEntity string
	Slots         []SlotPlan
}

// Phase is where a code the schedule names stands in time.
type Phase int

const (
	Waiting Phase = iota // before AccessFrom
	Open                 // AccessFrom <= now < AccessUntil
	Closed               // at or after AccessUntil
	Invalid              // can't be placed (Reason says why); reported as failed
	Unknown              // the clock isn't trusted, so the phase can't be told
)

// Intent is one code the schedule names on one lock, for the report.
type Intent struct {
	Ref    Ref
	LockID int64
	Slot   int
	Code   string
	Phase  Phase
	Reason string
}

// Plan is the planner's whole answer.
type Plan struct {
	Trusted bool
	Locks   []LockPlan
	Intents []Intent
}

// Reasons a code can't be placed that the protocol has no constant for (consumers tolerate
// reasons they don't know). Every other reason is the protocol's (v1.Reason*).
const (
	ReasonSlotNotOwned = "slot_not_owned"       // the stay's slot isn't one of the lock's stay slots
	ReasonUnknownLock  = "unknown_lock"         // the stay names a lock the schedule doesn't have
	ReasonCodeFormat   = "code_format"          // not digits, or not the lock's code length
	ReasonNoCode       = "no_code"              // a slot was named with an empty code: never stored, never "remove"
	ReasonBadSecret    = "bad_emergency_secret" // the unit's emergency secret doesn't decode
	ReasonInvalidLock  = "invalid_lock"         // the lock's code length or slots make no sense
)

// maxOwnedSlots bounds how many slots one lock may give the service; a schedule asking for more is
// treated as broken rather than driving thousands of commands.
const maxOwnedSlots = 255

// OwnedSlots lists the slots the service owns on l, ascending, or nil if l's slots make no sense.
func OwnedSlots(l v1.AccessLock) []int {
	var out []int
	for _, s := range l.EmergencySlots {
		if s < 1 {
			return nil
		}
		out = append(out, s)
	}
	if l.StaySlotFirst > 0 && l.StaySlotLast >= l.StaySlotFirst {
		if l.StaySlotLast-l.StaySlotFirst+1 > maxOwnedSlots {
			return nil
		}
		for s := l.StaySlotFirst; s <= l.StaySlotLast; s++ {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxOwnedSlots {
		return nil
	}
	return out
}

func isStaySlot(l v1.AccessLock, slot int) bool {
	return slot >= l.StaySlotFirst && slot <= l.StaySlotLast && l.StaySlotFirst > 0 &&
		!slices.Contains(l.EmergencySlots, slot)
}

// ValidCode reports whether code can go on a lock whose codes have length n.
func ValidCode(code string, n int) bool {
	if len(code) != n || n < 4 || n > 10 {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// PlanLocks computes every owned slot's content on every lock at now.
//
// Rules, beyond the schedule's own:
//   - Untrusted clock: every slot is Hold; nothing is added or removed.
//   - A stay's code is wanted only while AccessOpen(now) holds, in the slot the schedule gives it,
//     and only on a lock that serves one of its units.
//   - Emergency codes: a lock serving several units takes its emergency codes from the FIRST unit
//     in its UnitIDs only. One unit's codes need at most two slots (the current period and, near a
//     rotation, its neighbor), so this never needs more slots than the lock has. Period p goes in
//     EmergencySlots[p mod len], which keeps each code in one slot for its whole life and puts
//     consecutive periods in different slots. A lock with one emergency slot keeps only the
//     current period's code.
//   - Two open stays given the same slot: the one whose access started first keeps it; the other
//     is reported failed (slot_conflict). The control plane should never send this.
//   - The same code wanted twice on one lock: the later one is reported failed (duplicate_code),
//     since locks refuse a duplicate.
//   - A slot named with an empty code is reported failed (no_code) and is never stored. While
//     the stay's access is open the slot is held as it is: an empty code is not "remove" either
//     (unless a closed stay names the same slot, whose code is being removed).
//     A stay with an empty code and no slots names no lock at all; it only drives climate.
//   - Everything else in an owned slot is Empty, so whatever the schedule doesn't account for is removed.
func PlanLocks(s *v1.AccessSchedule, now time.Time, trusted bool) Plan {
	p := Plan{Trusted: trusted}
	if s == nil {
		return p
	}
	units := map[int64]v1.AccessUnit{}
	for _, u := range s.Units {
		units[u.UnitID] = u
	}
	locks := map[int64]v1.AccessLock{}
	for _, l := range s.Locks {
		locks[l.LockID] = l
	}
	stays := slices.Clone(s.Stays)
	slices.SortFunc(stays, func(a, b v1.AccessStay) int {
		return cmp.Or(a.AccessFrom.Compare(b.AccessFrom), cmp.Compare(a.StayID, b.StayID))
	})

	// A stay slot on a lock that isn't in the schedule can't be placed.
	for _, st := range stays {
		for _, ss := range st.Slots {
			if _, ok := locks[ss.LockID]; !ok {
				p.Intents = append(p.Intents, Intent{Ref: Ref{StayID: st.StayID}, LockID: ss.LockID, Slot: ss.Slot,
					Phase: Invalid, Reason: ReasonUnknownLock})
			}
		}
	}

	for _, l := range s.Locks {
		owned := OwnedSlots(l)
		lp := LockPlan{LockID: l.LockID, Entity: l.Entity, BatteryEntity: l.BatteryEntity}
		valid := owned != nil && l.CodeLength >= 4 && l.CodeLength <= 10 && l.Entity != ""
		if !valid {
			// Touch nothing on a lock described this badly; report every stay on it.
			for _, st := range stays {
				for _, ss := range st.Slots {
					if ss.LockID == l.LockID {
						p.Intents = append(p.Intents, Intent{Ref: Ref{StayID: st.StayID}, LockID: l.LockID, Slot: ss.Slot,
							Phase: Invalid, Reason: ReasonInvalidLock})
					}
				}
			}
			continue
		}
		want := map[int]*SlotPlan{}
		for _, slot := range owned {
			w := Empty
			if !trusted {
				w = Hold
			}
			sp := &SlotPlan{Slot: slot, Want: w}
			want[slot] = sp
			lp.Slots = append(lp.Slots, SlotPlan{}) // filled below, in order
		}
		codeInUse := func(code string) bool {
			for _, sp := range want {
				if sp.Want == Code && sp.Code == code {
					return true
				}
			}
			return false
		}

		// Slots a closed stay names: whatever they hold is being removed, so a stay with an empty
		// code never holds one of them (it would keep a departed guest's code alive).
		closing := map[int]bool{}
		for _, st := range stays {
			for _, ss := range st.Slots {
				if ss.LockID == l.LockID && trusted && !now.Before(st.AccessUntil) {
					closing[ss.Slot] = true
				}
			}
		}

		// Emergency codes, from the first unit the lock serves.
		if len(l.UnitIDs) > 0 && len(l.EmergencySlots) > 0 {
			u, ok := units[l.UnitIDs[0]]
			if ok && u.EmergencySecret != "" && u.EmergencyPeriodSeconds > 0 {
				secret, err := base64.RawURLEncoding.DecodeString(u.EmergencySecret)
				if err != nil || len(secret) == 0 {
					p.Intents = append(p.Intents, Intent{Ref: Ref{EmergencyUnitID: u.UnitID}, LockID: l.LockID,
						Phase: Invalid, Reason: ReasonBadSecret})
				} else if trusted {
					periods := v1.EmergencyPeriodsAt(now, u.EmergencyPeriodSeconds)
					if len(l.EmergencySlots) == 1 {
						periods = periods[:1]
					}
					for _, per := range periods {
						n := int64(len(l.EmergencySlots))
						slot := l.EmergencySlots[((per%n)+n)%n]
						ref := Ref{EmergencyUnitID: u.UnitID, EmergencyPeriod: per}
						code := v1.EmergencyCode(secret, per, l.CodeLength)
						*want[slot] = SlotPlan{Slot: slot, Want: Code, Code: code, Ref: ref}
						p.Intents = append(p.Intents, Intent{Ref: ref, LockID: l.LockID, Slot: slot, Code: code, Phase: Open})
					}
				}
			}
		}

		for _, st := range stays {
			for _, ss := range st.Slots {
				if ss.LockID != l.LockID {
					continue
				}
				in := Intent{Ref: Ref{StayID: st.StayID}, LockID: l.LockID, Slot: ss.Slot, Code: st.Code}
				switch {
				case !trusted:
					in.Phase = Unknown
				case st.AccessOpen(now):
					in.Phase = Open
				case now.Before(st.AccessFrom):
					in.Phase = Waiting
				default:
					in.Phase = Closed
				}
				reason := ""
				switch {
				case !isStaySlot(l, ss.Slot):
					reason = ReasonSlotNotOwned
				case !servesAny(l, st.UnitIDs):
					reason = v1.ReasonLockNotServing
				case st.Code == "":
					reason = ReasonNoCode
				case !ValidCode(st.Code, l.CodeLength):
					reason = ReasonCodeFormat
				case in.Phase == Open && want[ss.Slot].Want == Code:
					reason = v1.ReasonSlotConflict
				case in.Phase == Open && codeInUse(st.Code):
					reason = v1.ReasonDuplicateCode
				}
				if reason == ReasonNoCode && in.Phase == Open && want[ss.Slot].Want == Empty && !closing[ss.Slot] {
					// An empty code is neither a code to store nor an order to clear: whatever the
					// slot holds stays until the stay names a real code or its access ends.
					want[ss.Slot].Want = Hold
				}
				if reason != "" && (in.Phase != Closed || reason == ReasonNoCode) {
					in.Phase, in.Reason = Invalid, reason
				}
				if in.Phase == Open {
					*want[ss.Slot] = SlotPlan{Slot: ss.Slot, Want: Code, Code: st.Code, Ref: in.Ref}
				}
				if in.Phase == Closed && reason == ReasonSlotNotOwned {
					// Never report on a slot the service doesn't own.
					in.Phase, in.Reason = Invalid, reason
				}
				p.Intents = append(p.Intents, in)
			}
		}
		for i, slot := range owned {
			lp.Slots[i] = *want[slot]
		}
		p.Locks = append(p.Locks, lp)
	}
	return p
}

func servesAny(l v1.AccessLock, units []int64) bool {
	for _, u := range units {
		if slices.Contains(l.UnitIDs, u) {
			return true
		}
	}
	return false
}

// WipePlan wants every owned slot on every given lock empty: the hub was removed, so nothing it
// stored may stay on a door. It ignores the clock: removing every code depends on no time.
func WipePlan(locks []v1.AccessLock) Plan {
	p := Plan{Trusted: true}
	for _, l := range locks {
		owned := OwnedSlots(l)
		if owned == nil || l.Entity == "" {
			continue
		}
		lp := LockPlan{LockID: l.LockID, Entity: l.Entity, BatteryEntity: l.BatteryEntity}
		for _, s := range owned {
			lp.Slots = append(lp.Slots, SlotPlan{Slot: s, Want: Empty})
		}
		p.Locks = append(p.Locks, lp)
	}
	return p
}
