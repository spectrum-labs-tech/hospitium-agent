// SPDX-License-Identifier: Apache-2.0

package climate_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/sim"
)

var t0 = time.Date(2027, 1, 8, 16, 0, 0, 0, time.UTC) // a check-in

func f(v float64) *float64 { return &v }

func settings(mode string) *v1.ClimateSettings {
	return &v1.ClimateSettings{
		Mode: mode, PreconditionSeconds: 6 * 3600,
		Heat:      v1.ClimateTargets{OccupiedC: 21, VacantC: f(16)},
		Cool:      v1.ClimateTargets{OccupiedC: 24, VacantC: nil},
		GuestMinC: 18, GuestMaxC: 25, HardMinC: 10, HardMaxC: 27,
	}
}

// One unit, one head; a stay checks in at t0 and out two days later.
func schedule(mode string) *v1.AccessSchedule {
	return &v1.AccessSchedule{
		Units:   []v1.AccessUnit{{UnitID: 1, Climate: settings(mode)}},
		Climate: []v1.ClimateDevice{{DeviceID: 1, Entity: "climate.head1", UnitID: 1}},
		Stays: []v1.AccessStay{{StayID: 1, UnitIDs: []int64{1}, CheckIn: t0, CheckOut: t0.Add(48 * time.Hour),
			AccessFrom: t0.Add(-2 * time.Hour), AccessUntil: t0.Add(48*time.Hour + 30*time.Minute)}},
	}
}

func TestPlanPhases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		mode       string
		at         time.Time
		edit       func(*v1.AccessSchedule)
		trusted    bool
		wantPhase  climate.Phase
		wantMode   string
		wantTarget *float64
	}{
		{"vacant, heating: setback", v1.ClimateHeat, t0.Add(-7 * time.Hour), nil, true, climate.Vacant, "heat", f(16)},
		{"preconditioning starts the lead time before check-in", v1.ClimateHeat, t0.Add(-6 * time.Hour), nil, true, climate.Precondition, "heat", f(21)},
		{"occupied", v1.ClimateHeat, t0.Add(time.Hour), nil, true, climate.Occupied, "heat", f(21)},
		{"after checkout: setback", v1.ClimateHeat, t0.Add(48 * time.Hour), nil, true, climate.Vacant, "heat", f(16)},
		{"vacant, cooling with no setback: off", v1.ClimateCool, t0.Add(-7 * time.Hour), nil, true, climate.Vacant, "off", nil},
		{"unit mode off: off even when occupied", v1.ClimateOff, t0.Add(time.Hour), nil, true, climate.Occupied, "off", nil},
		{"same-day turnover: no setback between stays", v1.ClimateHeat, t0.Add(48 * time.Hour), func(s *v1.AccessSchedule) {
			s.Stays = append(s.Stays, v1.AccessStay{StayID: 2, UnitIDs: []int64{1}, CheckIn: t0.Add(52 * time.Hour), CheckOut: t0.Add(96 * time.Hour)})
		}, true, climate.Precondition, "heat", f(21)},
		{"targets are clamped to the hard limits", v1.ClimateHeat, t0.Add(time.Hour), func(s *v1.AccessSchedule) {
			s.Units[0].Climate.Heat.OccupiedC = 35
		}, true, climate.Occupied, "heat", f(27)},
		{"untrusted clock: hold", v1.ClimateHeat, t0.Add(time.Hour), nil, false, climate.Hold, "", nil},
		{"unmanaged unit", v1.ClimateHeat, t0, func(s *v1.AccessSchedule) { s.Units[0].Climate = nil }, true, climate.Unmanaged, "", nil},
		{"broken limits: unmanaged", v1.ClimateHeat, t0, func(s *v1.AccessSchedule) { s.Units[0].Climate.HardMinC = 30 }, true, climate.Unmanaged, "", nil},
		{"unknown mode: unmanaged", "auto", t0, nil, true, climate.Unmanaged, "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := schedule(c.mode)
			if c.edit != nil {
				c.edit(s)
			}
			ds := climate.PlanClimate(s, c.at, c.trusted)
			if len(ds) != 1 {
				t.Fatalf("%d plans", len(ds))
			}
			d := ds[0]
			if d.Phase != c.wantPhase || d.Mode != c.wantMode {
				t.Fatalf("phase %s mode %q, want %s %q", d.Phase, d.Mode, c.wantPhase, c.wantMode)
			}
			if (d.TargetC == nil) != (c.wantTarget == nil) || (d.TargetC != nil && *d.TargetC != *c.wantTarget) {
				t.Fatalf("target %v, want %v", d.TargetC, c.wantTarget)
			}
			if d.Phase != climate.Unmanaged && (d.MinC < 10 || d.MaxC > 27) {
				t.Fatalf("range %v..%v escapes the hard limits", d.MinC, d.MaxC)
			}
		})
	}
}

func TestGroupNeverGetsOpposingModes(t *testing.T) {
	t.Parallel()
	s := &v1.AccessSchedule{
		Units: []v1.AccessUnit{{UnitID: 1, Climate: settings(v1.ClimateHeat)}, {UnitID: 2, Climate: settings(v1.ClimateCool)}},
		Climate: []v1.ClimateDevice{
			{DeviceID: 1, Entity: "climate.a", UnitID: 1, Group: "outdoor1"},
			{DeviceID: 2, Entity: "climate.b", UnitID: 2, Group: "outdoor1"},
		},
		// Unit 2 is occupied, unit 1 vacant: unit 2's cooling wins the shared outdoor unit.
		Stays: []v1.AccessStay{{StayID: 1, UnitIDs: []int64{2}, CheckIn: t0, CheckOut: t0.Add(48 * time.Hour)}},
	}
	ds := climate.PlanClimate(s, t0.Add(time.Hour), true)
	if ds[0].Mode != v1.ClimateOff || ds[0].Reason != v1.ReasonGroupConflict || ds[1].Mode != v1.ClimateCool {
		t.Fatalf("plans %+v", ds)
	}
}

func TestTargetAction(t *testing.T) {
	t.Parallel()
	occ := climate.Desired{Phase: climate.Occupied, Mode: "heat", TargetC: f(21), MinC: 18, MaxC: 25}
	vac := climate.Desired{Phase: climate.Vacant, Mode: "heat", TargetC: f(16), MinC: 16, MaxC: 16}
	hold := climate.Desired{Phase: climate.Hold, MinC: 10, MaxC: 27}
	cases := []struct {
		name    string
		d       climate.Desired
		obs     *float64
		entered bool
		want    *float64
	}{
		{"entering sets the target", occ, f(16), true, f(21)},
		{"entering, already there", occ, f(21.2), true, nil},
		{"guest within range is left", occ, f(24), false, nil},
		{"guest above range: back to the top of it", occ, f(29), false, f(25)},
		{"guest below range: back to the bottom of it", occ, f(12), false, f(18)},
		{"Fahrenheit rounding is not a change", occ, f(25.2), false, nil},
		{"vacant: setback enforced", vac, f(20), false, f(16)},
		{"hold: inside the hard limits is left", hold, f(26), false, nil},
		{"hold: outside the hard limits is clamped", hold, f(30), false, f(27)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := climate.TargetAction(c.d, c.obs, c.entered)
			if (got == nil) != (c.want == nil) || (got != nil && math.Abs(*got-*c.want) > 1e-9) {
				t.Fatalf("got %v, want %v", deref(got), deref(c.want))
			}
		})
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestReconcileFollowsTheStayAndPutsBackTheGuest(t *testing.T) {
	t.Parallel()
	sc := sim.NewClimate()
	r := &climate.Reconciler{Driver: sc}
	s := schedule(v1.ClimateHeat)
	run := func(at time.Time, trusted bool) v1.ClimateStatus {
		return r.Pass(context.Background(), climate.PlanClimate(s, at, trusted), at)[0]
	}
	dev := func() sim.Device { return sc.Get("climate.head1") }

	if st := run(t0.Add(-7*time.Hour), true); st.Mode != "heat" || *st.TargetC != 16 {
		t.Fatalf("vacant: %+v", st)
	}
	if st := run(t0.Add(-5*time.Hour), true); *st.TargetC != 21 {
		t.Fatalf("preconditioning: target %v", *st.TargetC)
	}
	// A guest picks 23 (in range): kept. Then 29 and cool mode: put back to heat at 25.
	sc.Guest("climate.head1", "heat", 23)
	if st := run(t0.Add(time.Hour), true); *st.TargetC != 23 {
		t.Fatalf("an in-range choice was overwritten: %v", *st.TargetC)
	}
	sc.Guest("climate.head1", "cool", 29)
	if st := run(t0.Add(2*time.Hour), true); st.Mode != "heat" || *st.TargetC != 25 {
		t.Fatalf("out-of-range guest: %+v (log %v)", st, dev().Log)
	}
	// A restart keeps what was applied: the guest's in-range choice survives it.
	sc.Guest("climate.head1", "heat", 22)
	r2 := &climate.Reconciler{Driver: sc}
	r2.SetApplied(r.Applied())
	if st := r2.Pass(context.Background(), climate.PlanClimate(s, t0.Add(3*time.Hour), true), t0.Add(3*time.Hour))[0]; *st.TargetC != 22 {
		t.Fatalf("after restart: %v", *st.TargetC)
	}
	// Untrusted clock at checkout: no setback, but a guest's 35 is clamped to the hard limit.
	sc.Guest("climate.head1", "heat", 35)
	if st := r2.Pass(context.Background(), climate.PlanClimate(s, t0.Add(49*time.Hour), false), t0.Add(49*time.Hour))[0]; st.Mode != "heat" || *st.TargetC != 27 {
		t.Fatalf("untrusted: %+v", st)
	}
	// Trusted again after checkout: setback.
	if st := r2.Pass(context.Background(), climate.PlanClimate(s, t0.Add(50*time.Hour), true), t0.Add(50*time.Hour))[0]; *st.TargetC != 16 {
		t.Fatalf("after checkout: %v", *st.TargetC)
	}
}

func TestReconcileSwitchesAGroupWithoutOpposingModes(t *testing.T) {
	t.Parallel()
	sc := sim.NewClimate()
	sc.Update("climate.a", func(d *sim.Device) { d.Mode = "heat" })
	sc.Update("climate.b", func(d *sim.Device) { d.Mode = "heat" })
	s := &v1.AccessSchedule{
		Units: []v1.AccessUnit{{UnitID: 1, Climate: settings(v1.ClimateCool)}},
		Climate: []v1.ClimateDevice{
			{DeviceID: 1, Entity: "climate.a", UnitID: 1, Group: "o"},
			{DeviceID: 2, Entity: "climate.b", UnitID: 1, Group: "o"},
		},
		Stays: []v1.AccessStay{{StayID: 1, UnitIDs: []int64{1}, CheckIn: t0, CheckOut: t0.Add(48 * time.Hour)}},
	}
	// Watch every mode change and check the group after each.
	w := &watcher{Climate: sc, t: t}
	r := &climate.Reconciler{Driver: w}
	out := r.Pass(context.Background(), climate.PlanClimate(s, t0.Add(time.Hour), true), t0.Add(time.Hour))
	for _, st := range out {
		if st.Mode != "cool" {
			t.Fatalf("device %d: %s", st.DeviceID, st.Mode)
		}
	}
	// One head refuses to leave heat: the other must not start cooling.
	sc2 := sim.NewClimate()
	sc2.Update("climate.a", func(d *sim.Device) { d.Mode = "heat"; d.IgnoreWrites = 99 })
	sc2.Update("climate.b", func(d *sim.Device) { d.Mode = "off" })
	w2 := &watcher{Climate: sc2, t: t}
	out = (&climate.Reconciler{Driver: w2}).Pass(context.Background(), climate.PlanClimate(s, t0.Add(time.Hour), true), t0.Add(time.Hour))
	if out[1].Mode != "off" {
		t.Fatalf("device b started %s while a still heats", out[1].Mode)
	}
}

type watcher struct {
	*sim.Climate
	t *testing.T
}

func (w *watcher) SetMode(ctx context.Context, e, mode string) error {
	err := w.Climate.SetMode(ctx, e, mode)
	a, b := w.Climate.Get("climate.a").Mode, w.Climate.Get("climate.b").Mode
	if a != "off" && b != "off" && a != b {
		w.t.Errorf("opposing modes on one outdoor unit: a=%s b=%s", a, b)
	}
	return err
}

func TestUnreachableDeviceIsReportedAndLeft(t *testing.T) {
	t.Parallel()
	sc := sim.NewClimate()
	sc.Update("climate.head1", func(d *sim.Device) { d.Unreachable = true })
	r := &climate.Reconciler{Driver: sc}
	st := r.Pass(context.Background(), climate.PlanClimate(schedule(v1.ClimateHeat), t0.Add(time.Hour), true), t0.Add(time.Hour))[0]
	if st.Reachable {
		t.Fatal("reported reachable")
	}
	for _, c := range sc.Get("climate.head1").Log {
		if strings.HasPrefix(c, "mode") || strings.HasPrefix(c, "target") {
			t.Fatalf("wrote to an unreachable device: %s", c)
		}
	}
}

// Each device's report says why it is not as its unit's settings want it, and nothing when it is.
func TestReportSaysWhy(t *testing.T) {
	t.Parallel()
	at := t0.Add(time.Hour) // occupied
	cases := []struct {
		name    string
		edit    func(*v1.AccessSchedule)
		device  func(*sim.Device)
		trusted bool
		want    string
	}{
		{"as wanted", nil, nil, true, ""},
		{"unreachable", nil, func(d *sim.Device) { d.Unreachable = true }, true, v1.ReasonDeviceUnreach},
		{"a change that doesn't take", nil, func(d *sim.Device) { d.IgnoreWrites = 99 }, true, v1.ReasonChangeNotApplied},
		{"hard limits upside down", func(s *v1.AccessSchedule) { s.Units[0].Climate.HardMinC = 30 }, nil, true, v1.ReasonSettingsInvalid},
		{"a mode nobody knows", func(s *v1.AccessSchedule) { s.Units[0].Climate.Mode = "auto" }, nil, true, v1.ReasonSettingsInvalid},
		{"clock untrusted", nil, nil, false, v1.ReasonClockUntrusted},
		{"no climate settings: nothing wanted", func(s *v1.AccessSchedule) { s.Units[0].Climate = nil }, nil, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := schedule(v1.ClimateHeat)
			if c.edit != nil {
				c.edit(s)
			}
			sc := sim.NewClimate()
			if c.device != nil {
				sc.Update("climate.head1", c.device)
			}
			st := (&climate.Reconciler{Driver: sc}).Pass(context.Background(), climate.PlanClimate(s, at, c.trusted), at)[0]
			if st.Reason != c.want {
				t.Fatalf("reason %q, want %q (%+v)", st.Reason, c.want, st)
			}
		})
	}
}

func TestGroupConflictIsReported(t *testing.T) {
	t.Parallel()
	at := t0.Add(time.Hour)
	// Two units on one outdoor unit, one heating and one cooling: the planner holds one off.
	s := &v1.AccessSchedule{
		Units: []v1.AccessUnit{{UnitID: 1, Climate: settings(v1.ClimateHeat)}, {UnitID: 2, Climate: settings(v1.ClimateCool)}},
		Climate: []v1.ClimateDevice{
			{DeviceID: 1, Entity: "climate.a", UnitID: 1, Group: "o"},
			{DeviceID: 2, Entity: "climate.b", UnitID: 2, Group: "o"},
		},
		Stays: []v1.AccessStay{{StayID: 1, UnitIDs: []int64{1, 2}, CheckIn: t0, CheckOut: t0.Add(48 * time.Hour)}},
	}
	out := (&climate.Reconciler{Driver: sim.NewClimate()}).Pass(context.Background(), climate.PlanClimate(s, at, true), at)
	if out[0].Reason != "" || out[1].Reason != v1.ReasonGroupConflict || out[1].Mode != v1.ClimateOff {
		t.Fatalf("planned conflict: %+v", out)
	}
	// One head stuck heating holds its neighbor (same unit, cooling wanted) off: held, reported.
	s2 := &v1.AccessSchedule{
		Units: []v1.AccessUnit{{UnitID: 1, Climate: settings(v1.ClimateCool)}},
		Climate: []v1.ClimateDevice{
			{DeviceID: 1, Entity: "climate.a", UnitID: 1, Group: "o"},
			{DeviceID: 2, Entity: "climate.b", UnitID: 1, Group: "o"},
		},
		Stays: s.Stays,
	}
	sc := sim.NewClimate()
	sc.Update("climate.a", func(d *sim.Device) { d.Mode = "heat"; d.IgnoreWrites = 99 })
	out = (&climate.Reconciler{Driver: sc}).Pass(context.Background(), climate.PlanClimate(s2, at, true), at)
	if out[0].Reason != v1.ReasonChangeNotApplied || out[1].Reason != v1.ReasonGroupConflict {
		t.Fatalf("held off: %+v", out)
	}
}

// onlyDriver hides the simulator's LimitSetter, as a driver without device-held limits.
type onlyDriver struct{ climate.Driver }

func countPrefix(log []string, prefix string) int {
	n := 0
	for _, l := range log {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// A device that can hold limits gets the unit's hard limits once, re-checked at each audit and
// rewritten only when they differ; then even a guest's remote can't leave them.
func TestDeviceHeldLimits(t *testing.T) {
	t.Parallel()
	s := schedule(v1.ClimateHeat)
	sc := sim.NewClimate()
	r := &climate.Reconciler{Driver: sc, AuditEvery: time.Hour}
	run := func(at time.Time) v1.ClimateStatus {
		return r.Pass(context.Background(), climate.PlanClimate(s, at, true), at)[0]
	}
	dev := func() sim.Device { return sc.Get("climate.head1") }

	at := t0.Add(time.Hour)
	run(at)
	run(at.Add(time.Minute))
	if d := dev(); d.Limits == nil || d.Limits.MinC != 10 || d.Limits.MaxC != 27 || countPrefix(d.Log, "limits") != 1 {
		t.Fatalf("limits %+v, written %d times, want 10..27 once", d.Limits, countPrefix(d.Log, "limits"))
	}
	sc.Guest("climate.head1", "heat", 35)
	if d := dev(); *d.TargetC != 27 {
		t.Fatalf("the device let a guest set %v past its limit", *d.TargetC)
	}
	// Someone widens them on the device: found and put back at the next audit, not before.
	sc.Update("climate.head1", func(d *sim.Device) { d.Limits = &climate.Limits{MinC: 5, MaxC: 35} })
	run(at.Add(30 * time.Minute))
	if d := dev(); d.Limits.MaxC != 35 {
		t.Fatal("re-read the limits before the audit was due")
	}
	run(at.Add(2 * time.Hour))
	if d := dev(); d.Limits.MaxC != 27 || countPrefix(d.Log, "limits") != 2 {
		t.Fatalf("after the audit: %+v", d.Limits)
	}
	// New hard limits in the schedule are written at once.
	s.Units[0].Climate.HardMaxC = 26
	run(at.Add(2*time.Hour + time.Minute))
	if d := dev(); d.Limits.MaxC != 26 {
		t.Fatalf("new limits not written: %+v", d.Limits)
	}
	// A device that won't take them is reported.
	sc.Update("climate.head1", func(d *sim.Device) { d.IgnoreWrites = 99 })
	s.Units[0].Climate.HardMaxC = 25
	if st := run(at.Add(3 * time.Hour)); st.Reason != v1.ReasonChangeNotApplied {
		t.Fatalf("refused limits: reason %q", st.Reason)
	}

	// Without the capability nothing is written, and the hard limits are still kept by the pass.
	sc2 := sim.NewClimate()
	r2 := &climate.Reconciler{Driver: onlyDriver{sc2}}
	r2.Pass(context.Background(), climate.PlanClimate(schedule(v1.ClimateHeat), at, true), at)
	if d := sc2.Get("climate.head1"); d.Limits != nil || countPrefix(d.Log, "limits") != 0 {
		t.Fatalf("wrote limits through a driver without them: %+v", d.Log)
	}
}
