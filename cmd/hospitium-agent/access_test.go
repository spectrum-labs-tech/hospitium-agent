// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/clock"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/service"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/sim"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

func TestParseAccessFlags(t *testing.T) {
	t.Parallel()
	ok := []string{"--server", "https://hospitium.example", "--state-dir", "/var/lib/hospitium-access",
		"--ha-url", "ws://10.0.50.2:8123/api/websocket", "--ha-token-file", "/etc/hospitium-access/ha-token"}
	with := func(kv ...string) []string {
		out := append([]string(nil), ok...)
		for i := 0; i < len(kv); i += 2 {
			for j := range out {
				if out[j] == kv[i] {
					out[j+1] = kv[i+1]
				}
			}
		}
		return out
	}
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"valid", ok, ""},
		{"no Home Assistant URL", with("--ha-url", ""), "--ha-url"},
		{"Home Assistant over http", with("--ha-url", "http://10.0.50.2:8123"), "ws://"},
		{"plain-HTTP control plane", with("--server", "http://hospitium.example"), "non-HTTPS"},
		{"the TV agent's state directory", with("--state-dir", defaultStateDir()), "TV agent"},
		{"simulated: no Home Assistant needed", []string{"--server", "https://hospitium.example", "--simulate"}, ""},
		{"simulated with faults", []string{"--simulate", "--simulate-fault", "ignore-set, ignore-clear, stale-read,unreachable"}, ""},
		{"simulated, but given Home Assistant too", append(with(), "--simulate"), "drop --ha-url"},
		{"an unknown fault", []string{"--simulate", "--simulate-fault", "ignore-set,on-fire"}, "on-fire"},
		{"a fault without --simulate", append(with(), "--simulate-fault", "unreachable"), "needs --simulate"},
		{"simulated with a fixed interval", []string{"--simulate", "--simulate-interval", "2s"}, ""},
		{"a fixed interval without --simulate", append(with(), "--simulate-interval", "2s"), "needs --simulate"},
		{"a fixed interval too short", []string{"--simulate", "--simulate-interval", "1ms"}, "at least"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseAccessFlags(c.args)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}

func TestReadTokenNeverShowsIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "ha-token")
	if err := os.WriteFile(p, []byte("  abc.def.ghi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := readToken(p); err != nil || tok != "abc.def.ghi" {
		t.Fatalf("got %q %v", tok, err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(empty); err == nil {
		t.Fatal("an empty token file must be refused")
	}
	if _, err := readToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing token file must be refused")
	}
}

// --simulate drives simulated devices, made as the schedule names them, with every fault asked
// for on every lock, and a clock taken as synchronized.
func TestSimulatedWiring(t *testing.T) {
	t.Parallel()
	c, err := parseAccessFlags([]string{"--simulate", "--simulate-fault", "ignore-set,unreachable"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &service.Service{Dir: state.Dir(t.TempDir()), Locks: &locks.Reconciler{}, Climate: &climate.Reconciler{}, Clock: clock.System{}}
	if err := simulated(context.Background(), svc, c.faults); err != nil {
		t.Fatal(err)
	}
	sl, ok := svc.Locks.Driver.(*sim.Locks)
	if !ok {
		t.Fatalf("lock driver %T", svc.Locks.Driver)
	}
	for _, e := range []string{"lock.front", "lock.any"} {
		if l := sl.Get(e); !l.IgnoreSets || !l.Unreachable || l.StaleRefresh {
			t.Fatalf("%s: %+v, want ignore-set and unreachable only", e, l)
		}
	}
	if _, ok := svc.Climate.Driver.(*sim.Climate); !ok {
		t.Fatalf("climate driver %T", svc.Climate.Driver)
	}
	if svc.Clock != (clock.Fixed{Sync: clock.SyncYes}) {
		t.Fatalf("clock %+v", svc.Clock)
	}
}

// What the simulated devices hold is kept in the state directory and comes back after a restart,
// as a real lock keeps its codes while the hub restarts: on the lock and in what a read returns,
// with the run's faults on the restored locks too. Empty slots aren't written.
func TestSimulatedDevicesSurviveARestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := state.Dir(t.TempDir())
	start := func(faults ...string) (*sim.Locks, *sim.Climate) {
		t.Helper()
		svc := &service.Service{Dir: dir, Locks: &locks.Reconciler{}, Climate: &climate.Reconciler{}}
		if err := simulated(ctx, svc, faults); err != nil {
			t.Fatal(err)
		}
		return svc.Locks.Driver.(*sim.Locks), svc.Climate.Driver.(*sim.Climate)
	}
	sl, sc := start()
	if err := sl.SetCode(ctx, "lock.front", 11, "482913"); err != nil {
		t.Fatal(err)
	}
	if err := sl.SetCode(ctx, "lock.front", 12, "551200"); err != nil {
		t.Fatal(err)
	}
	if err := sl.ClearCode(ctx, "lock.front", 12); err != nil {
		t.Fatal(err)
	}
	if err := sc.SetMode(ctx, "climate.head1", "heat"); err != nil {
		t.Fatal(err)
	}
	if err := sc.SetTarget(ctx, "climate.head1", 21); err != nil {
		t.Fatal(err)
	}

	var file simulatedDevices
	if ok, err := dir.Load(simulatedDevicesFile, &file); err != nil || !ok {
		t.Fatalf("devices file: ok=%v err=%v", ok, err)
	}
	if got := file.Locks["lock.front"]; len(got) != 1 || got[11] != (simSlot{InUse: true, Code: "482913"}) {
		t.Fatalf("lock.front in the file: %+v, want slot 11 only", got)
	}

	sl2, sc2 := start("ignore-set")
	l := sl2.Get("lock.front")
	if l.Slots[11].Code != "482913" || l.Cache[11].Code != "482913" || l.Slots[12].InUse {
		t.Fatalf("restored lock: slots %+v cache %+v", l.Slots, l.Cache)
	}
	if !l.IgnoreSets {
		t.Fatal("a restored lock must carry the run's faults")
	}
	if got, _ := sl2.Read(ctx, "lock.front", 11); got.Code != "482913" {
		t.Fatalf("read after restart: %+v", got)
	}
	if d := sc2.Get("climate.head1"); d.Mode != "heat" || d.TargetC == nil || *d.TargetC != 21 {
		t.Fatalf("restored climate device: %+v", d)
	}
}

// A damaged devices file stops the simulated service rather than starting with empty locks.
func TestSimulatedDevicesFileDamaged(t *testing.T) {
	t.Parallel()
	dir := state.Dir(t.TempDir())
	if err := os.WriteFile(dir.Path(simulatedDevicesFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &service.Service{Dir: dir, Locks: &locks.Reconciler{}, Climate: &climate.Reconciler{}}
	if err := simulated(context.Background(), svc, nil); err == nil {
		t.Fatal("a damaged devices file must be refused")
	}
}
