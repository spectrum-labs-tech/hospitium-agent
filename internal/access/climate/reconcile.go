// SPDX-License-Identifier: Apache-2.0

package climate

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"sync"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// Driver reaches the climate devices. Temperatures cross it in Celsius whatever the
// home-automation system is configured for.
type Driver interface {
	Read(ctx context.Context, entity string) (State, error)
	SetMode(ctx context.Context, entity, mode string) error
	SetTarget(ctx context.Context, entity string, celsius float64) error
}

// State is a device as read.
type State struct {
	Reachable bool
	Mode      string // heat, cool, off, or anything else the device reports (auto, dry, ...)
	TargetC   *float64
	CurrentC  *float64
}

// Applied is what the reconciler last applied to a device, so a guest's in-range choice isn't
// overwritten on every pass. The service persists it, so a restart doesn't either.
type Applied struct {
	Phase   Phase    `json:"phase"`
	TargetC *float64 `json:"target_c,omitempty"`
}

// Limits are a device's own hard limits, held on the device: it keeps any target, whoever sets
// it and whether or not the hub is running, within MinC..MaxC.
type Limits struct {
	MinC float64 `json:"min_c"`
	MaxC float64 `json:"max_c"`
}

func (l Limits) near(o Limits) bool {
	return math.Abs(l.MinC-o.MinC) <= Tolerance && math.Abs(l.MaxC-o.MaxC) <= Tolerance
}

// LimitSetter is a Driver whose devices can hold limits of their own. It is optional: when the
// Driver has it, the reconciler writes each unit's hard limits to its devices once and reads them
// back at every audit, rewriting them if they changed. Without it the hard limits are enforced
// only by putting targets back on each pass.
type LimitSetter interface {
	ReadLimits(ctx context.Context, entity string) (Limits, error)
	SetLimits(ctx context.Context, entity string, l Limits) error
}

// DefaultAuditEvery is how often device-held limits are read back when nothing changed.
const DefaultAuditEvery = 6 * time.Hour

// Reconciler applies plans through a Driver.
type Reconciler struct {
	Driver         Driver
	Log            *slog.Logger
	CommandTimeout time.Duration
	// AuditEvery is how often device-held limits are read back (LimitSetter only).
	AuditEvery time.Duration

	mu      sync.Mutex
	applied map[int64]Applied
	limits  map[int64]limitMemory
}

type limitMemory struct {
	want    Limits
	checked time.Time
	ok      bool // read back as want at checked
}

// SetApplied restores what was applied before a restart.
func (r *Reconciler) SetApplied(a map[int64]Applied) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applied = map[int64]Applied{}
	for k, v := range a {
		r.applied[k] = v
	}
}

// Applied returns a copy of what has been applied, to persist.
func (r *Reconciler) Applied() map[int64]Applied {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[int64]Applied{}
	for k, v := range r.applied {
		out[k] = v
	}
	return out
}

func (r *Reconciler) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (r *Reconciler) call(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.CommandTimeout, 30*time.Second))
	defer cancel()
	return f(ctx)
}

func (r *Reconciler) read(ctx context.Context, entity string) (State, bool) {
	var s State
	err := r.call(ctx, func(ctx context.Context) error {
		var err error
		s, err = r.Driver.Read(ctx, entity)
		return err
	})
	if err != nil || !s.Reachable {
		return State{}, false
	}
	return s, true
}

func managedMode(d Desired) bool { return d.Mode != "" && d.Phase != Hold && d.Phase != Unmanaged }

// Pass applies ds and reports every device. Mode changes go first, and within a group every
// device leaving a mode is turned off before any device enters a new one, so a group never runs
// opposing modes, not even for a moment. Each device's report says why it is not as its unit's
// settings want it, when it isn't.
func (r *Reconciler) Pass(ctx context.Context, ds []Desired, now time.Time) []v1.ClimateStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied == nil {
		r.applied = map[int64]Applied{}
	}
	log := r.log()
	obs := make([]State, len(ds))
	ok := make([]bool, len(ds))
	blocked := make([]bool, len(ds))
	failed := make([]bool, len(ds)) // a change was wanted and didn't take
	for i, d := range ds {
		obs[i], ok[i] = r.read(ctx, d.Entity)
	}
	setMode := func(i int, mode string) {
		d := ds[i]
		err := r.call(ctx, func(ctx context.Context) error { return r.Driver.SetMode(ctx, d.Entity, mode) })
		if err != nil {
			log.WarnContext(ctx, "climate mode not set", "device_id", d.DeviceID, "mode", mode, "err", err)
		} else {
			log.InfoContext(ctx, "climate mode set", "device_id", d.DeviceID, "mode", mode, "was", obs[i].Mode)
		}
		obs[i], ok[i] = r.read(ctx, d.Entity)
	}

	// 0. Device-held limits, where the driver has them.
	if ls, has := r.Driver.(LimitSetter); has {
		for i, d := range ds {
			if ok[i] && d.Limited && !r.limitsHeld(ctx, ls, d, now) {
				failed[i] = true
			}
		}
	}
	// 1. Turn off every device whose mode is wrong (and on), so nothing opposing is left running.
	for i, d := range ds {
		if ok[i] && managedMode(d) && obs[i].Mode != d.Mode && obs[i].Mode != v1.ClimateOff {
			setMode(i, v1.ClimateOff)
		}
	}
	// 2. Enter the wanted mode, only if nothing else in the group runs a different one.
	for i, d := range ds {
		if !ok[i] || !managedMode(d) || obs[i].Mode == d.Mode {
			continue
		}
		for j, o := range ds {
			if j != i && d.Group != "" && o.Group == d.Group && ok[j] && obs[j].Mode != v1.ClimateOff && obs[j].Mode != d.Mode {
				blocked[i] = true
			}
		}
		if blocked[i] {
			log.WarnContext(ctx, "climate mode held: another device on the same outdoor unit runs a different mode",
				"device_id", d.DeviceID, "group", d.Group, "want", d.Mode)
			continue
		}
		setMode(i, d.Mode)
	}
	// 3. Targets.
	for i, d := range ds {
		if !ok[i] {
			continue
		}
		if managedMode(d) && obs[i].Mode != d.Mode {
			failed[i] = failed[i] || !blocked[i]
			continue // the mode didn't take; a target now would land on the wrong mode
		}
		prev, seen := r.applied[d.DeviceID]
		entered := !seen || prev.Phase != entryPhase(d.Phase) || !sameTarget(prev.TargetC, d.TargetC)
		t := TargetAction(d, obs[i].TargetC, entered)
		if t != nil {
			err := r.call(ctx, func(ctx context.Context) error { return r.Driver.SetTarget(ctx, d.Entity, *t) })
			if err != nil {
				log.WarnContext(ctx, "climate target not set", "device_id", d.DeviceID, "err", err)
			} else {
				log.InfoContext(ctx, "climate target set", "device_id", d.DeviceID, "target_c", *t, "phase", string(d.Phase))
			}
			obs[i], ok[i] = r.read(ctx, d.Entity)
			if !ok[i] {
				continue
			}
			if TargetAction(d, obs[i].TargetC, entered) != nil {
				failed[i] = true
			}
		}
		// Applied only once the device reads back as wanted; until then the next pass enters again.
		if managedMode(d) && obs[i].Mode == d.Mode && TargetAction(d, obs[i].TargetC, entered) == nil {
			r.applied[d.DeviceID] = Applied{Phase: entryPhase(d.Phase), TargetC: d.TargetC}
		}
	}

	out := make([]v1.ClimateStatus, 0, len(ds))
	for i, d := range ds {
		cs := v1.ClimateStatus{DeviceID: d.DeviceID, Reachable: ok[i], ObservedAt: now}
		if ok[i] {
			cs.Mode, cs.TargetC, cs.CurrentC = obs[i].Mode, obs[i].TargetC, obs[i].CurrentC
		}
		switch {
		case !ok[i]:
			cs.Reason = v1.ReasonDeviceUnreach
		case d.Reason != "":
			cs.Reason = d.Reason
		case d.Phase == Hold:
			cs.Reason = v1.ReasonClockUntrusted
		case blocked[i]:
			cs.Reason = v1.ReasonGroupConflict
		case failed[i]:
			cs.Reason = v1.ReasonChangeNotApplied
		}
		out = append(out, cs)
	}
	return out
}

// limitsHeld makes the device hold d's hard limits: read back when they are new or an audit is
// due, written when they differ, read back again. It reports whether the device holds them.
func (r *Reconciler) limitsHeld(ctx context.Context, ls LimitSetter, d Desired, now time.Time) bool {
	if r.limits == nil {
		r.limits = map[int64]limitMemory{}
	}
	want := Limits{MinC: d.HardMinC, MaxC: d.HardMaxC}
	m, seen := r.limits[d.DeviceID]
	if seen && m.ok && m.want == want && now.Sub(m.checked) < cmp.Or(r.AuditEvery, DefaultAuditEvery) {
		return true
	}
	readBack := func() bool {
		var got Limits
		err := r.call(ctx, func(ctx context.Context) error {
			var err error
			got, err = ls.ReadLimits(ctx, d.Entity)
			return err
		})
		return err == nil && got.near(want)
	}
	held := readBack()
	if !held {
		err := r.call(ctx, func(ctx context.Context) error { return ls.SetLimits(ctx, d.Entity, want) })
		if err != nil {
			r.log().WarnContext(ctx, "climate limits not set", "device_id", d.DeviceID, "err", err)
		}
		held = err == nil && readBack()
		if held {
			r.log().InfoContext(ctx, "climate limits set on the device", "device_id", d.DeviceID,
				"min_c", want.MinC, "max_c", want.MaxC)
		}
	}
	r.limits[d.DeviceID] = limitMemory{want: want, checked: now, ok: held}
	return held
}

// entryPhase is the phase as far as entering goes: preconditioning and occupied share a target,
// so a guest who arrived early (access opens before check-in) keeps their choice at check-in.
func entryPhase(p Phase) Phase {
	if p == Precondition {
		return Occupied
	}
	return p
}

func sameTarget(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return math.Abs(*a-*b) < 1e-9
}
