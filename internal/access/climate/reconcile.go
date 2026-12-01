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

// Reconciler applies plans through a Driver.
type Reconciler struct {
	Driver         Driver
	Log            *slog.Logger
	CommandTimeout time.Duration

	mu      sync.Mutex
	applied map[int64]Applied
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
// opposing modes, not even for a moment.
func (r *Reconciler) Pass(ctx context.Context, ds []Desired, now time.Time) []v1.ClimateStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied == nil {
		r.applied = map[int64]Applied{}
	}
	log := r.log()
	obs := make([]State, len(ds))
	ok := make([]bool, len(ds))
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
		blocked := false
		for j, o := range ds {
			if j != i && d.Group != "" && o.Group == d.Group && ok[j] && obs[j].Mode != v1.ClimateOff && obs[j].Mode != d.Mode {
				blocked = true
			}
		}
		if blocked {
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
		out = append(out, cs)
	}
	return out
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
