// SPDX-License-Identifier: Apache-2.0

// Package sim simulates door locks and climate devices for tests, including the ways real ones
// misbehave: a lock that silently ignores a write, a cache that shows what was asked for until the
// slot is refreshed from the lock, a slow or unreachable lock, a lock that refuses a duplicate
// code, a code someone put in a slot by hand, and a guest changing a thermostat with its remote.
//
// Everything here is modeled on documented behavior. It is not evidence of how any real device
// behaves.
package sim

import (
	"context"
	"errors"
	"fmt"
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

// Locks is a set of simulated locks; it implements locks.Driver. An entity it has never seen is
// created empty on first use.
type Locks struct {
	mu    sync.Mutex
	locks map[string]*Lock
}

func NewLocks() *Locks { return &Locks{locks: map[string]*Lock{}} }

func (s *Locks) get(entity string) *Lock {
	l := s.locks[entity]
	if l == nil {
		l = &Lock{Slots: map[int]locks.Slot{}, Cache: map[int]locks.Slot{}}
		s.locks[entity] = l
	}
	return l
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
	defer s.mu.Unlock()
	return f(s.get(entity))
}

func (s *Locks) Status(ctx context.Context, entity string) (locks.Info, error) {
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
		if l.IgnoreAllWrites {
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
		if l.IgnoreAllWrites {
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
		l.Cache[slot] = l.Slots[slot]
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
	Log          []string
}

// Climate is a set of simulated climate devices; it implements climate.Driver.
type Climate struct {
	mu      sync.Mutex
	devices map[string]*Device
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
	c.Update(entity, func(d *Device) { d.Mode, d.TargetC = mode, &targetC })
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
	defer c.mu.Unlock()
	d := c.get(entity)
	d.Log = append(d.Log, what)
	if d.Unreachable {
		return ErrUnreachable
	}
	if d.IgnoreWrites > 0 {
		d.IgnoreWrites--
		return nil
	}
	f(d)
	return nil
}

func (c *Climate) SetMode(_ context.Context, entity, mode string) error {
	return c.write(entity, "mode "+mode, func(d *Device) { d.Mode = mode })
}

func (c *Climate) SetTarget(_ context.Context, entity string, celsius float64) error {
	return c.write(entity, fmt.Sprintf("target %.1f", celsius), func(d *Device) { d.TargetC = &celsius })
}
