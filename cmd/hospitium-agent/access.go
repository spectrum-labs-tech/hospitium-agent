// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/clock"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/hass"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/service"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/sim"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/claim"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/client"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

// accessConfig is the access subcommand's flags, parsed and checked.
type accessConfig struct {
	server, stateDir, haURL, haTokenFile, claimSecretFile string
	debug, simulate                                       bool
	faults                                                []string
	simInterval                                           time.Duration
}

// Faults --simulate-fault can put on every simulated lock.
var simulateFaults = map[string]func(*sim.Lock){
	"ignore-set":   func(l *sim.Lock) { l.IgnoreSets = true },   // stores are sent, never kept
	"ignore-clear": func(l *sim.Lock) { l.IgnoreClears = true }, // clears are sent, never done
	"stale-read":   func(l *sim.Lock) { l.StaleRefresh = true }, // a refresh never reaches the lock
	"unreachable":  func(l *sim.Lock) { l.Unreachable = true },  // the lock never answers
}

func faultNames() string {
	names := slices.Sorted(maps.Keys(simulateFaults))
	return strings.Join(names, ", ")
}

func parseAccessFlags(args []string) (accessConfig, error) {
	fs := flag.NewFlagSet("access", flag.ContinueOnError)
	var c accessConfig
	fs.StringVar(&c.server, "server", os.Getenv("HOSPITIUM_SERVER"), "control plane URL (https://...)")
	fs.StringVar(&c.stateDir, "state-dir", envOr("HOSPITIUM_ACCESS_STATE_DIR", "/var/lib/hospitium-access"),
		"the access service's own state directory (never the TV agent's)")
	fs.StringVar(&c.haURL, "ha-url", os.Getenv("HOSPITIUM_ACCESS_HA_URL"), "Home Assistant WebSocket URL (ws://host:8123/api/websocket)")
	fs.StringVar(&c.haTokenFile, "ha-token-file", os.Getenv("HOSPITIUM_ACCESS_HA_TOKEN_FILE"),
		"file holding a Home Assistant long-lived access token (mode 0600)")
	fs.StringVar(&c.claimSecretFile, "claim-secret-file", "/var/lib/hospitium-agent/"+claim.SecretFile,
		"the hub's claim secret, made by the TV agent (read only)")
	fs.BoolVar(&c.debug, "debug", false, "debug logging")
	fs.BoolVar(&c.simulate, "simulate", false,
		"drive in-memory simulated locks and climate devices instead of Home Assistant (demos and tests)")
	faults := fs.String("simulate-fault", "", "with --simulate, comma-separated faults for every simulated lock: "+faultNames())
	fs.DurationVar(&c.simInterval, "simulate-interval", 0,
		"with --simulate, pass this often whatever the control plane suggests (demos)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	for f := range strings.SplitSeq(*faults, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		if _, ok := simulateFaults[f]; !ok {
			return c, fmt.Errorf("--simulate-fault: unknown fault %q (known: %s)", f, faultNames())
		}
		c.faults = append(c.faults, f)
	}
	switch {
	case len(c.faults) > 0 && !c.simulate:
		return c, fmt.Errorf("--simulate-fault needs --simulate")
	case c.simInterval != 0 && !c.simulate:
		return c, fmt.Errorf("--simulate-interval needs --simulate")
	case c.simInterval < 0 || (c.simInterval > 0 && c.simInterval < 100*time.Millisecond):
		return c, fmt.Errorf("--simulate-interval is at least 100ms")
	case c.simulate && (c.haURL != "" || c.haTokenFile != ""):
		return c, fmt.Errorf("--simulate drives no Home Assistant: drop --ha-url and --ha-token-file")
	case c.simulate:
	case c.haURL == "" || c.haTokenFile == "":
		return c, fmt.Errorf("--ha-url and --ha-token-file are required")
	case !strings.HasPrefix(c.haURL, "ws://") && !strings.HasPrefix(c.haURL, "wss://"):
		return c, fmt.Errorf("--ha-url must be a ws:// or wss:// URL")
	case c.server != "" && !strings.HasPrefix(c.server, "https://") && !isLocal(c.server):
		return c, fmt.Errorf("refusing non-HTTPS control plane %q", c.server)
	case c.stateDir == defaultStateDir():
		return c, fmt.Errorf("--state-dir must not be the TV agent's state directory")
	}
	return c, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// readToken reads a token file; the token itself never reaches a log or an error.
func readToken(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the operator's flag
	if err != nil {
		return "", fmt.Errorf("read --ha-token-file: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("--ha-token-file %s is empty", path)
	}
	return t, nil
}

// access runs the access service: door codes and climate from stays, through Home Assistant.
func access(ctx context.Context, args []string) error {
	c, err := parseAccessFlags(args)
	if err != nil {
		return err
	}
	lvl := slog.LevelInfo
	if c.debug {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})).With("service", "access")
	sd := state.Dir(c.stateDir)
	var creds service.Credentials
	claimed, err := sd.Load(service.CredentialsFile, &creds)
	if err != nil {
		return err
	}
	// The secret is needed to claim, now or after a removal. Already claimed, a missing secret
	// only matters later, and the service says so then.
	secret, err := claim.ReadSecret(c.claimSecretFile)
	if err != nil && !claimed {
		return err
	} else if err != nil {
		log.WarnContext(ctx, "the hub's claim secret is unreadable; it is needed to claim again after a removal", "err", err)
	}
	host, _ := os.Hostname()
	svc := &service.Service{
		Dir: sd, Server: c.server, ClaimSecret: secret, Version: version, Hostname: host, Log: log,
		NewAPI: func(base, tok string) service.API { return client.New(base, tok, version) },
		Locks: &locks.Reconciler{Log: log, Settle: locks.DefaultSettle, VerifyReads: locks.DefaultVerifyReads,
			Attempts: locks.DefaultAttempts, CommandTimeout: locks.DefaultCommandTimeout, AuditEvery: locks.DefaultAuditEvery, Now: time.Now},
		Climate: &climate.Reconciler{Log: log},
		Clock:   clock.System{},
	}
	if c.simulate {
		if err := simulated(ctx, svc, c.faults); err != nil {
			return err
		}
		svc.FixedInterval = c.simInterval
		log.WarnContext(ctx, "SIMULATED: no Home Assistant, no real lock or climate device; the clock is taken as synchronized",
			"faults", strings.Join(c.faults, ","), "devices_file", sd.Path(simulatedDevicesFile))
	} else {
		token, err := readToken(c.haTokenFile)
		if err != nil {
			return err
		}
		ha := &hass.Client{URL: c.haURL, Token: token, Log: log}
		defer ha.Close()
		svc.Locks.Driver, svc.Climate.Driver = ha, hass.Climate{Client: ha}
	}
	log.InfoContext(ctx, "hospitium access service starting", "version", version, "state_dir", c.stateDir,
		"simulated", c.simulate)
	return svc.Run(ctx)
}

// simulatedDevicesFile keeps what the simulated locks and climate devices hold, in the access
// state directory, so they keep it across a restart as real ones do, and so a demo can look at
// them from outside the process. Simulated codes only: never a real door's.
const simulatedDevicesFile = "simulated-devices.json"

type simSlot struct {
	InUse bool   `json:"in_use"`
	Code  string `json:"code,omitempty"`
}

// simulatedDevices is simulatedDevicesFile's content.
type simulatedDevices struct {
	// Locks is entity -> slot -> what the lock itself holds.
	Locks   map[string]map[int]simSlot `json:"locks"`
	Climate map[string]sim.DeviceState `json:"climate"`
}

// simulated points svc at in-memory simulated locks and climate devices, made for whatever
// entities the schedule names as it first touches them, with faults on every lock. What they hold
// is loaded from, and kept in, simulatedDevicesFile. Simulated devices answer at once, so the
// reconciler waits only briefly after a write; and since a demo runs wherever it runs, the clock
// is taken as synchronized rather than judged.
func simulated(ctx context.Context, svc *service.Service, faults []string) error {
	sl := sim.NewLocks()
	sl.Template = func(l *sim.Lock) {
		for _, f := range faults {
			simulateFaults[f](l)
		}
	}
	sc := sim.NewClimate()
	var held simulatedDevices
	if _, err := svc.Dir.Load(simulatedDevicesFile, &held); err != nil {
		return fmt.Errorf("read %s: %w", simulatedDevicesFile, err)
	}
	for e, slots := range held.Locks {
		m := make(map[int]locks.Slot, len(slots))
		for n, s := range slots {
			m[n] = locks.Slot{InUse: s.InUse, Code: s.Code}
		}
		sl.Hold(e, m)
	}
	for e, d := range held.Climate {
		sc.Hold(e, d)
	}
	var mu sync.Mutex
	save := func() {
		mu.Lock()
		defer mu.Unlock()
		out := simulatedDevices{Locks: map[string]map[int]simSlot{}, Climate: sc.Held()}
		for e, slots := range sl.Held() {
			m := make(map[int]simSlot, len(slots))
			for n, s := range slots {
				if s.InUse {
					m[n] = simSlot{InUse: true, Code: s.Code}
				}
			}
			out.Locks[e] = m
		}
		if err := svc.Dir.Save(simulatedDevicesFile, out); err != nil {
			svc.Log.WarnContext(ctx, "couldn't record the simulated devices", "err", err)
		}
	}
	sl.OnChange, sc.OnChange = save, save
	svc.Locks.Driver, svc.Locks.Settle = sl, 100*time.Millisecond
	svc.Locks.CommandTimeout = 5 * time.Second
	svc.Climate.Driver = sc
	svc.Clock = clock.Fixed{Sync: clock.SyncYes}
	return nil
}
