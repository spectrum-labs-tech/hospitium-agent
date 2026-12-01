// SPDX-License-Identifier: Apache-2.0

// Package climate keeps heating and cooling in step with stays. The planner is pure: from the
// schedule, the time and whether the clock is trusted it says, per device, the mode to hold, the
// target to set on entering a phase, and the range a target may sit in. The reconciler applies it
// through a Driver and puts back what a guest changed outside their range.
package climate

import (
	"cmp"
	"math"
	"slices"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// Phase is what a unit is doing.
type Phase string

const (
	Vacant       Phase = "vacant"
	Precondition Phase = "precondition" // vacant, but the next check-in is within the lead time
	Occupied     Phase = "occupied"
	Hold         Phase = "hold"      // the clock isn't trusted: hold where it is, inside the hard limits
	Unmanaged    Phase = "unmanaged" // the unit's climate isn't managed, or its settings are unusable
)

// Desired.Reason holds the protocol's reasons (v1.ReasonSettingsInvalid, v1.ReasonGroupConflict),
// reported in ClimateStatus.Reason. A device whose unit has no climate settings has no reason:
// nothing is wanted of it.

// Desired is one device's plan.
type Desired struct {
	DeviceID int64
	Entity   string
	UnitID   int64
	Group    string
	Phase    Phase
	// Mode to hold: heat, cool or off. Empty for Hold and Unmanaged (the mode is left alone).
	Mode string
	// TargetC is set on entering the phase. Nil when the mode is off, or for Hold and Unmanaged.
	TargetC *float64
	// MinC..MaxC is where an observed target may sit without being put back: the guest range
	// while occupied or preconditioning, exactly TargetC while vacant, the hard limits on Hold.
	MinC, MaxC float64
	// HardMinC..HardMaxC are the unit's hard limits; Limited is false when there are none to
	// apply (Unmanaged).
	HardMinC, HardMaxC float64
	Limited            bool
	Reason             string
}

// Tolerance absorbs rounding between units (a whole degree Fahrenheit is 0.56 C, so a target set
// in Celsius can read back up to about 0.28 C away).
const Tolerance = 0.3

func clamp(v, lo, hi float64) float64 { return math.Min(math.Max(v, lo), hi) }

func ptr(v float64) *float64 { return &v }

// PlanClimate computes every device's plan at now.
//
//   - Untrusted clock: Hold. The mode is left alone; a target outside the hard limits is clamped.
//   - Mode off for the unit: off, whatever the phase.
//   - Occupied (a stay's CheckIn <= now < CheckOut) or preconditioning (the next check-in is at
//     most PreconditionSeconds away): the occupied target, and the guest range is accepted.
//   - Vacant: the setback target, or off when the mode's VacantC is nil. A vacancy shorter than
//     the lead time is never vacant: preconditioning starts at once.
//   - Every target and range is clamped to the hard limits.
//   - A group (devices on one outdoor unit) never gets opposing modes: if its devices' units want
//     different non-off modes, the mode of the occupied (else preconditioning) device with the
//     lowest DeviceID wins, else the lowest DeviceID's; the others are set off (group_mode_conflict).
func PlanClimate(s *v1.AccessSchedule, now time.Time, trusted bool) []Desired {
	if s == nil {
		return nil
	}
	units := map[int64]v1.AccessUnit{}
	for _, u := range s.Units {
		units[u.UnitID] = u
	}
	var out []Desired
	for _, dev := range s.Climate {
		d := Desired{DeviceID: dev.DeviceID, Entity: dev.Entity, UnitID: dev.UnitID, Group: dev.Group}
		u, ok := units[dev.UnitID]
		switch {
		case !ok || u.Climate == nil || dev.Entity == "":
			d.Phase = Unmanaged
		case !validLimits(*u.Climate):
			d.Phase, d.Reason = Unmanaged, v1.ReasonSettingsInvalid
		case u.Climate.Mode != v1.ClimateHeat && u.Climate.Mode != v1.ClimateCool && u.Climate.Mode != v1.ClimateOff:
			d.Phase, d.Reason = Unmanaged, v1.ReasonSettingsInvalid
		case !trusted:
			d.Phase, d.MinC, d.MaxC = Hold, u.Climate.HardMinC, u.Climate.HardMaxC
		default:
			planUnit(&d, *u.Climate, unitPhase(s.Stays, dev.UnitID, now, u.Climate.PreconditionSeconds))
		}
		if d.Phase != Unmanaged {
			d.HardMinC, d.HardMaxC, d.Limited = u.Climate.HardMinC, u.Climate.HardMaxC, true
		}
		out = append(out, d)
	}
	resolveGroups(out)
	return out
}

func validLimits(c v1.ClimateSettings) bool {
	return c.HardMinC < c.HardMaxC && !math.IsNaN(c.HardMinC) && !math.IsNaN(c.HardMaxC)
}

func unitPhase(stays []v1.AccessStay, unit int64, now time.Time, leadSeconds int64) Phase {
	var next time.Time
	for _, st := range stays {
		if !slices.Contains(st.UnitIDs, unit) {
			continue
		}
		if !now.Before(st.CheckIn) && now.Before(st.CheckOut) {
			return Occupied
		}
		if st.CheckIn.After(now) && (next.IsZero() || st.CheckIn.Before(next)) {
			next = st.CheckIn
		}
	}
	if !next.IsZero() && !now.Before(next.Add(-time.Duration(leadSeconds)*time.Second)) {
		return Precondition
	}
	return Vacant
}

func planUnit(d *Desired, c v1.ClimateSettings, ph Phase) {
	d.Phase = ph
	d.MinC, d.MaxC = c.HardMinC, c.HardMaxC
	if c.Mode == v1.ClimateOff {
		d.Mode = v1.ClimateOff
		return
	}
	t := c.Heat
	if c.Mode == v1.ClimateCool {
		t = c.Cool
	}
	occ := clamp(t.OccupiedC, c.HardMinC, c.HardMaxC)
	switch ph {
	case Occupied, Precondition:
		d.Mode, d.TargetC = c.Mode, ptr(occ)
		lo, hi := math.Max(c.GuestMinC, c.HardMinC), math.Min(c.GuestMaxC, c.HardMaxC)
		if lo > hi || c.GuestMinC == 0 && c.GuestMaxC == 0 {
			lo, hi = occ, occ // no usable guest range: the target only
		}
		d.MinC, d.MaxC = lo, hi
	default:
		if t.VacantC == nil {
			d.Mode = v1.ClimateOff
			return
		}
		v := clamp(*t.VacantC, c.HardMinC, c.HardMaxC)
		d.Mode, d.TargetC, d.MinC, d.MaxC = c.Mode, ptr(v), v, v
	}
}

var phaseRank = map[Phase]int{Occupied: 0, Precondition: 1}

func resolveGroups(ds []Desired) {
	groups := map[string][]int{}
	for i, d := range ds {
		if d.Group != "" && (d.Mode == v1.ClimateHeat || d.Mode == v1.ClimateCool) {
			groups[d.Group] = append(groups[d.Group], i)
		}
	}
	for _, idx := range groups {
		winner := slices.MinFunc(idx, func(a, b int) int {
			ra, oka := phaseRank[ds[a].Phase]
			rb, okb := phaseRank[ds[b].Phase]
			if !oka {
				ra = 9
			}
			if !okb {
				rb = 9
			}
			return cmp.Or(cmp.Compare(ra, rb), cmp.Compare(ds[a].DeviceID, ds[b].DeviceID))
		})
		mode := ds[winner].Mode
		for _, i := range idx {
			if ds[i].Mode != mode {
				ds[i].Mode, ds[i].TargetC, ds[i].Reason = v1.ClimateOff, nil, v1.ReasonGroupConflict
			}
		}
	}
}

// TargetAction says what target to set on a device in mode d.Mode whose observed target is obs,
// or nil to leave it. entered is true when the device hasn't had this phase's target applied yet
// (a new phase, a changed target, or first sight).
//
// On entering, the phase's target is set. Within a phase an observed target inside MinC..MaxC is
// left alone (a guest's choice in their range); outside it, the target goes to the nearest end of
// the range. On Hold only the hard limits (MinC..MaxC) apply, and the same rule clamps to them.
func TargetAction(d Desired, obs *float64, entered bool) *float64 {
	switch d.Phase {
	case Unmanaged:
		return nil
	case Hold:
		if obs == nil || (*obs >= d.MinC-Tolerance && *obs <= d.MaxC+Tolerance) {
			return nil
		}
		return ptr(clamp(*obs, d.MinC, d.MaxC))
	}
	if d.TargetC == nil || d.Mode == v1.ClimateOff {
		return nil
	}
	if entered {
		if obs != nil && math.Abs(*obs-*d.TargetC) <= Tolerance {
			return nil
		}
		return ptr(*d.TargetC)
	}
	if obs == nil {
		return ptr(*d.TargetC)
	}
	if *obs < d.MinC-Tolerance || *obs > d.MaxC+Tolerance {
		return ptr(clamp(*obs, d.MinC, d.MaxC))
	}
	return nil
}
