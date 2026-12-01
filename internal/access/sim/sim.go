// SPDX-License-Identifier: Apache-2.0

// Package sim simulates door locks and climate devices for tests, including the ways real ones
// misbehave: a lock that silently ignores a write, a cache that shows what was asked for until the
// slot is refreshed from the lock, a slow or unreachable lock, a lock that refuses a duplicate
// code, a code someone put in a slot by hand, a code typed at the keypad, and a guest changing a
// thermostat with its remote.
//
// Everything here is modeled on documented behavior. It is not evidence of how any real device
// behaves.
package sim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
)

// ErrUnreachable is what an unreachable simulated device answers.
var ErrUnreachable = errors.New("sim: device unreachable")

// Lock is one simulated lock. Change its fields through Locks.Update.
type Lock struct {
	// Slots is what the lock itself holds.
	Slots map[int]locks.Slot
	// Cache is what a Read returns. Like Z-Wave JS it is updated optimistically on a write, and
	// to the lock's real content only by a Refresh.
	Cache map[int]locks.Slot
	// IgnoreWrites silently drops this many of the next writes (sent, never stored).
	IgnoreWrites int
	// IgnoreAllWrites drops every write.
	IgnoreAllWrites bool
	// IgnoreSets drops every store (clears still work).
	IgnoreSets bool
	// IgnoreClears drops every clear (stores still work).
	IgnoreClears bool
	// StaleRefresh makes a refresh change nothing: reads keep showing the cache.
	StaleRefresh bool
	// AllowDuplicates turns off refusing a code another slot already holds (on by default, like
	// many locks).
	AllowDuplicates bool
	Unreachable     bool
	// Latency delays every command; a caller whose context ends first gets its error.
	Latency time.Duration
	Battery *int
	// Log records every command, for assertions ("set 11", "clear 12", "refresh 11", "read 11").
	Log []string
}

// Locks is a set of simulated locks; it implements locks.Driver and locks.UnlockSource. An
// entity it has never seen is created empty on first use, then passed to Template.
type Locks struct {
	// Template, when set, shapes every lock as it is created (faults for a whole run).
	Template func(*Lock)
	// OnChange, when set, is called after a command may have changed what a lock holds, outside
	// the simulator's lock (access --simulate keeps a file of it with Held).
	OnChange func()

	mu      sync.Mutex
	locks   map[string]*Lock
	unlocks []locks.Unlock
}

func NewLocks() *Locks { return &Locks{locks: map[string]*Lock{}} }

func (s *Locks) get(entity string) *Lock {
	l := s.locks[entity]
	if l == nil {
		l = &Lock{Slots: map[int]locks.Slot{}, Cache: map[int]locks.Slot{}}
		if s.Template != nil {
			s.Template(l)
		}
		s.locks[entity] = l
	}
	return l
}

// Press types code at the lock's keypad at time at. When a slot on the lock itself holds the code
// the door opens and the unlock, with that slot, is reported by the next Unlocks. It reports
// whether the door opened.
func (s *Locks) Press(entity, code string, at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.get(entity)
	if l.Unreachable || code == "" {
		return false
	}
	for n, c := range l.Slots {
		if c.InUse && c.Code == code {
			s.unlocks = append(s.unlocks, locks.Unlock{Entity: entity, Slot: n, At: at})
			return true
		}
	}
	return false
}

// Unlocks returns the keypad unlocks on entities since the last call.
func (s *Locks) Unlocks(_ context.Context, entities []string) ([]locks.Unlock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out, keep []locks.Unlock
	for _, u := range s.unlocks {
		if slices.Contains(entities, u.Entity) {
			out = append(out, u)
		} else {
			keep = append(keep, u)
		}
	}
	s.unlocks = keep
	return out, nil
}

// Update changes a lock under the simulator's lock.
func (s *Locks) Update(entity string, f func(*Lock)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s.get(entity))
}

// Get returns a copy of a lock's state.
func (s *Locks) Get(entity string) Lock {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := *s.get(entity)
	l.Slots = clone(l.Slots)
	l.Cache = clone(l.Cache)
	l.Log = append([]string(nil), l.Log...)
	return l
}

// Held returns what every lock holds (entity -> slot -> content), never the cache.
func (s *Locks) Held() map[string]map[int]locks.Slot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[int]locks.Slot, len(s.locks))
	for e, l := range s.locks {
		out[e] = clone(l.Slots)
	}
	return out
}

// Hold puts slots on a lock as if they had been there all along, as a real lock keeps its codes
// while the hub restarts: the lock and its cache both hold them. The lock is shaped by Template
// as it is created.
func (s *Locks) Hold(entity string, slots map[int]locks.Slot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.get(entity)
	l.Slots, l.Cache = clone(slots), clone(slots)
}

// PutForeign puts code in slot on the lock itself, as someone at the keypad would; the cache
// doesn't see it until a refresh.
func (s *Locks) PutForeign(entity string, slot int, code string) {
	s.Update(entity, func(l *Lock) { l.Slots[slot] = locks.Slot{InUse: true, Code: code} })
}

func clone(m map[int]locks.Slot) map[int]locks.Slot {
	out := make(map[int]locks.Slot, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// do runs one command: it records it, waits out the latency (released from the simulator's lock,
// so other locks carry on), and fails if the lock is unreachable.
func (s *Locks) do(ctx context.Context, entity, what string, f func(*Lock) error) error {
	s.mu.Lock()
	l := s.get(entity)
	l.Log = append(l.Log, what)
	lat, down := l.Latency, l.Unreachable
	s.mu.Unlock()
	if lat > 0 {
		t := time.NewTimer(lat)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	if down {
		return ErrUnreachable
	}
	s.mu.Lock()
	err := f(s.get(entity))
	s.mu.Unlock()
	if s.OnChange != nil && (strings.HasPrefix(what, "set ") || strings.HasPrefix(what, "clear ")) {
		s.OnChange()
	}
	return err
}

func (s *Locks) Status(ctx context.Context, entity, _ string) (locks.Info, error) {
	var info locks.Info
	err := s.do(ctx, entity, "status", func(l *Lock) error {
		info = locks.Info{Reachable: true, BatteryPercent: l.Battery}
		return nil
	})
	return info, err
}

func (s *Locks) SetCode(ctx context.Context, entity string, slot int, code string) error {
	return s.do(ctx, entity, fmt.Sprintf("set %d", slot), func(l *Lock) error {
		l.Cache[slot] = locks.Slot{InUse: true, Code: code} // optimistic, like the real cache
		if l.IgnoreAllWrites || l.IgnoreSets {
			return nil
		}
		if l.IgnoreWrites > 0 {
			l.IgnoreWrites--
			return nil
		}
		if !l.AllowDuplicates {
			for n, c := range l.Slots {
				if n != slot && c.InUse && c.Code == code {
					return nil // refused silently, as a lock does
				}
			}
		}
		l.Slots[slot] = locks.Slot{InUse: true, Code: code}
		return nil
	})
}

func (s *Locks) ClearCode(ctx context.Context, entity string, slot int) error {
	return s.do(ctx, entity, fmt.Sprintf("clear %d", slot), func(l *Lock) error {
		l.Cache[slot] = locks.Slot{}
		if l.IgnoreAllWrites || l.IgnoreClears {
			return nil
		}
		if l.IgnoreWrites > 0 {
			l.IgnoreWrites--
			return nil
		}
		delete(l.Slots, slot)
		return nil
	})
}

func (s *Locks) Refresh(ctx context.Context, entity string, slot int) error {
	return s.do(ctx, entity, fmt.Sprintf("refresh %d", slot), func(l *Lock) error {
		if !l.StaleRefresh {
			l.Cache[slot] = l.Slots[slot]
		}
		return nil
	})
}

func (s *Locks) Read(ctx context.Context, entity string, slot int) (locks.Slot, error) {
	var out locks.Slot
	err := s.do(ctx, entity, fmt.Sprintf("read %d", slot), func(l *Lock) error {
		out = l.Cache[slot]
		return nil
	})
	return out, err
}

// Device is one simulated climate device.
type Device struct {
	Mode        string
	TargetC     *float64
	CurrentC    *float64
	Unreachable bool
	// IgnoreWrites silently drops this many of the next writes.
	IgnoreWrites int
	// Limits, once set, are held by the device: every target, the guest's included, is kept
	// inside them.
	Limits *climate.Limits
	Log    []string
}

// Climate is a set of simulated climate devices; it implements climate.Driver.
type Climate struct {
	// OnChange, when set, is called after a write that changed a device, outside the simulator's
	// lock.
	OnChange func()

	mu      sync.Mutex
	devices map[string]*Device
}

// DeviceState is what a simulated climate device keeps across a restart of the hub.
type DeviceState struct {
	Mode    string          `json:"mode"`
	TargetC *float64        `json:"target_c,omitempty"`
	Limits  *climate.Limits `json:"limits,omitempty"`
}

// Held returns every device's state.
func (c *Climate) Held() map[string]DeviceState {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]DeviceState, len(c.devices))
	for e, d := range c.devices {
		out[e] = DeviceState{Mode: d.Mode, TargetC: d.TargetC, Limits: d.Limits}
	}
	return out
}

// Hold sets a device's state as if it had been so all along.
func (c *Climate) Hold(entity string, st DeviceState) {
	c.Update(entity, func(d *Device) { d.Mode, d.TargetC, d.Limits = st.Mode, st.TargetC, st.Limits })
}

func NewClimate() *Climate { return &Climate{devices: map[string]*Device{}} }

func (c *Climate) get(entity string) *Device {
	d := c.devices[entity]
	if d == nil {
		d = &Device{Mode: "off"}
		c.devices[entity] = d
	}
	return d
}

// Update changes a device under the simulator's lock.
func (c *Climate) Update(entity string, f func(*Device)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c.get(entity))
}

// Guest changes a device with its remote: the service only finds out on its next read.
func (c *Climate) Guest(entity, mode string, targetC float64) {
	c.Update(entity, func(d *Device) { d.Mode, d.TargetC = mode, d.held(targetC) })
}

// Get returns a copy of a device's state.
func (c *Climate) Get(entity string) Device {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := *c.get(entity)
	d.Log = append([]string(nil), d.Log...)
	return d
}

func (c *Climate) Read(_ context.Context, entity string) (climate.State, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.get(entity)
	if d.Unreachable {
		return climate.State{}, ErrUnreachable
	}
	return climate.State{Reachable: true, Mode: d.Mode, TargetC: d.TargetC, CurrentC: d.CurrentC}, nil
}

func (c *Climate) write(entity, what string, f func(*Device)) error {
	c.mu.Lock()
	d := c.get(entity)
	d.Log = append(d.Log, what)
	if d.Unreachable {
		c.mu.Unlock()
		return ErrUnreachable
	}
	if d.IgnoreWrites > 0 {
		d.IgnoreWrites--
		c.mu.Unlock()
		return nil
	}
	f(d)
	c.mu.Unlock()
	if c.OnChange != nil {
		c.OnChange()
	}
	return nil
}

func (c *Climate) SetMode(_ context.Context, entity, mode string) error {
	return c.write(entity, "mode "+mode, func(d *Device) { d.Mode = mode })
}

func (c *Climate) SetTarget(_ context.Context, entity string, celsius float64) error {
	return c.write(entity, fmt.Sprintf("target %.1f", celsius), func(d *Device) { d.TargetC = d.held(celsius) })
}

// held is a target as the device keeps it: inside its own limits, when it holds any.
func (d *Device) held(c float64) *float64 {
	if d.Limits != nil {
		c = min(max(c, d.Limits.MinC), d.Limits.MaxC)
	}
	return &c
}

// ReadLimits returns the limits the device holds (zero when none).
func (c *Climate) ReadLimits(_ context.Context, entity string) (climate.Limits, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.get(entity)
	if d.Unreachable {
		return climate.Limits{}, ErrUnreachable
	}
	if d.Limits == nil {
		return climate.Limits{}, nil
	}
	return *d.Limits, nil
}

// SetLimits makes the device hold l.
func (c *Climate) SetLimits(_ context.Context, entity string, l climate.Limits) error {
	return c.write(entity, fmt.Sprintf("limits %.1f-%.1f", l.MinC, l.MaxC), func(d *Device) { d.Limits = &l })
}

var (
	_ locks.Driver        = (*Locks)(nil)
	_ locks.UnlockSource  = (*Locks)(nil)
	_ climate.Driver      = (*Climate)(nil)
	_ climate.LimitSetter = (*Climate)(nil)
)
