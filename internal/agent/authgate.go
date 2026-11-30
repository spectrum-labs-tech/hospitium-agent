// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/tv"
)

// authGate keeps the agent from putting a TV's "Allow debugging?" prompt in front of whoever is
// watching it. A connection from a key the TV doesn't hold shows that prompt, so:
//
//   - once a TV answers "unauthorized", the agent doesn't connect to it again, and drops the
//     connection so adb doesn't retry on its own;
//   - unless the control plane says a person is at the TV to accept it (an approval window,
//     DeviceAssignment.AuthorizeUntil), during which the agent keeps trying and holds the
//     connection so the prompt stays up until it's answered.
//
// Refusals are remembered across restarts: a hub that reboots must not ask again either.
type authGate struct {
	mu      sync.Mutex
	dir     state.Dir
	loaded  bool
	refused map[string]bool // by ADB address: the TV has refused this hub's key
	open    map[string]bool // by ADB address: an approval window is open
	held    map[string]bool // by ADB address: an unauthorized connection is being held open
}

const authGateFile = "adb-refused.json"

type authGateState struct {
	Refused []string `json:"refused"`
}

// errNotAsking wraps tv.ErrUnauthorized for a TV the agent is leaving alone.
var errNotAsking = fmt.Errorf("%w: not connecting, so the TV doesn't show a prompt to whoever is watching", tv.ErrUnauthorized)

func (g *authGate) load() {
	if g.loaded {
		return
	}
	g.loaded = true
	g.refused, g.open, g.held = map[string]bool{}, map[string]bool{}, map[string]bool{}
	var st authGateState
	if ok, err := g.dir.Load(authGateFile, &st); err == nil && ok {
		for _, addr := range st.Refused {
			g.refused[addr] = true
		}
	}
}

// save is called with mu held.
func (g *authGate) save() error {
	st := authGateState{Refused: make([]string, 0, len(g.refused))}
	for addr := range g.refused {
		st.Refused = append(st.Refused, addr)
	}
	sort.Strings(st.Refused)
	return g.dir.Save(authGateFile, st)
}

// setWindows takes the approval windows from the latest desired state. current is false when the
// desired state is a cached copy: its ServerTime is stale, so no window counts as open. TVs no
// longer assigned are forgotten.
func (g *authGate) setWindows(devices []v1.DeviceAssignment, serverTime time.Time, current bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.load()
	g.open = map[string]bool{}
	assigned := map[string]bool{}
	for _, d := range devices {
		assigned[d.ADBAddress] = true
		if current && d.AuthorizeOpen(serverTime) {
			g.open[d.ADBAddress] = true
		}
	}
	changed := false
	for addr := range g.refused {
		if !assigned[addr] {
			delete(g.refused, addr)
			changed = true
		}
	}
	if changed {
		_ = g.save()
	}
}

// waiting reports whether addr has refused this hub and has an approval window open: the agent
// should try it on every pass, without backing off.
func (g *authGate) waiting(addr string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.load()
	return g.refused[addr] && g.open[addr]
}

// dial wraps a TV so that connecting to it goes through the gate.
func (g *authGate) dial(dev tv.Device) tv.Device {
	return gatedDevice{Device: dev, gate: g}
}

type gatedDevice struct {
	tv.Device
	gate *authGate
}

func (d gatedDevice) Connect(ctx context.Context) error {
	g, addr := d.gate, d.Address()
	g.mu.Lock()
	g.load()
	blocked := g.refused[addr] && !g.open[addr]
	drop := blocked && g.held[addr]
	if drop {
		delete(g.held, addr)
	}
	g.mu.Unlock()
	if blocked {
		if drop { // the window closed with the prompt unanswered
			_ = d.Disconnect(ctx)
		}
		return errNotAsking
	}

	err := d.Device.Connect(ctx)
	unauthorized := errors.Is(err, tv.ErrUnauthorized)
	g.mu.Lock()
	open := g.open[addr]
	switch {
	case unauthorized:
		if !g.refused[addr] {
			g.refused[addr] = true
			_ = g.save()
		}
		if open {
			g.held[addr] = true
		}
	case err == nil:
		delete(g.held, addr)
		if g.refused[addr] {
			delete(g.refused, addr)
			_ = g.save()
		}
	}
	g.mu.Unlock()
	if unauthorized && !open {
		// Nobody is there to accept it: take the prompt down and stop adb reconnecting.
		_ = d.Disconnect(ctx)
	}
	return err
}
