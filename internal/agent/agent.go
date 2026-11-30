// SPDX-License-Identifier: Apache-2.0

// Package agent implements the Hospitium management agent: a pull-based
// reconciliation loop that keeps assigned Google TVs at their desired state
// and executes one-time operations at least once, deduplicated by ID.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"runtime"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/tv"
)

// API is the subset of the control-plane client the loop needs.
type API interface {
	DesiredState(ctx context.Context) (v1.DesiredStateResponse, error)
	ReportStatus(ctx context.Context, r v1.StatusReport) error
	ReportOperation(ctx context.Context, id string, r v1.OperationResult) error
}

type Agent struct {
	API       API
	Dial      tv.Dialer
	Artifacts Artifacts
	State     state.Dir
	Version   string
	Hostname  string
	// Interval is used until the server suggests one. 30-60s is typical.
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger
	// AfterTick is called after each tick (used by --simulate to persist TVs).
	AfterTick func()
	// Discover finds TVs on the network to propose to the owner (nil: don't). It runs at most every
	// DiscoverEvery (default 5 minutes), and its latest result goes into every status report.
	Discover      func(ctx context.Context) ([]v1.DiscoveredTV, error)
	DiscoverEvery time.Duration
	// WakePoll is how often TVs that want the guestbook on wake are checked (default 3s), and
	// WakeSettle how long a wake is given before looking at the screen (default 2s; negative: none).
	WakePoll   time.Duration
	WakeSettle time.Duration

	ops          opLog
	devs         map[int64]*deviceState
	pollFailures int
	started      time.Time
	discovered   []v1.DiscoveredTV
	discoveredAt time.Time
	wake         wakeWatch
	auth         authGate
	removed      bool
}

// ErrRemoved: the hub's owner removed it from their organization (v1.StatusHubRemoved). Run
// returns it once the hub has stopped managing its TVs; Forget then clears what it knew.
var ErrRemoved = errors.New("this hub was removed from its organization")

// isRemoved reports whether err is the control plane's final answer to a removed hub.
func isRemoved(err error) bool {
	var s interface{ HTTPStatus() int }
	return errors.As(err, &s) && s.HTTPStatus() == v1.StatusHubRemoved
}

// Forget deletes the credential and everything cached under it, so the hub starts over unclaimed.
// The claim secret (its identity, and so its claim code) and the ADB key stay.
func Forget(dir state.Dir) error {
	var first error
	for _, f := range []string{state.CredentialsFile, desiredCacheFile, opLogFile, authGateFile} {
		if err := dir.Remove(f); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// dial reaches a TV through the gate that keeps the agent from showing its approval prompt to
// whoever is watching (authgate.go). Everything that connects to a TV goes through it.
func (a *Agent) dial(addr string) tv.Device {
	return a.auth.dial(a.Dial(addr))
}

type deviceState struct {
	failures int
	next     time.Time
	last     v1.DeviceStatus
	// rebooted: the agent rebooted this TV while the launcher was active, and
	// no pass has reached it since.
	rebooted bool
}

func launcherActive(st v1.DeviceStatus) bool {
	for _, c := range st.Conditions {
		if c.Type == "LauncherActive" {
			return c.Status == "True"
		}
	}
	return false
}

const desiredCacheFile = "desired-state.json"

func (a *Agent) init() error {
	if a.Now == nil {
		a.Now = time.Now
	}
	if a.Log == nil {
		a.Log = slog.Default()
	}
	if a.Interval == 0 {
		a.Interval = 45 * time.Second
	}
	if a.devs == nil {
		a.devs = map[int64]*deviceState{}
	}
	if a.started.IsZero() {
		a.started = a.Now()
	}
	if a.ops == nil {
		a.ops = opLog{}
		if _, err := a.State.Load(opLogFile, &a.ops); err != nil {
			return err
		}
	}
	return nil
}

// Run loops until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.init(); err != nil {
		return err
	}
	go a.watchWake(ctx)
	for {
		wait := a.Tick(ctx)
		if a.removed {
			return ErrRemoved
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// Tick performs one poll/reconcile/report cycle and returns how long to wait
// before the next one.
func (a *Agent) Tick(ctx context.Context) time.Duration {
	if err := a.init(); err != nil {
		a.Log.ErrorContext(ctx, "load state", "err", err)
		return a.Interval
	}
	defer func() {
		if a.AfterTick != nil {
			a.AfterTick()
		}
	}()

	desired, err := a.API.DesiredState(ctx)
	online := err == nil
	if isRemoved(err) {
		// Final: stop here, without reconciling from the cache. These TVs are no longer this hub's.
		a.Log.WarnContext(ctx, "removed from its organization by the control plane; no longer managing TVs")
		a.removed = true
		return 0
	}
	if err != nil {
		a.pollFailures++
		a.Log.WarnContext(ctx, "poll failed; reconciling from cached desired state", "err", err, "failures", a.pollFailures)
		if ok, lerr := a.State.Load(desiredCacheFile, &desired); lerr != nil || !ok {
			return backoff(a.pollFailures)
		}
		desired.Operations = nil // never act on stale one-time operations
	} else {
		a.pollFailures = 0
		if err := a.State.Save(desiredCacheFile, desired); err != nil {
			a.Log.ErrorContext(ctx, "cache desired state", "err", err)
		}
	}

	byID := map[int64]v1.DeviceAssignment{}
	for _, d := range desired.Devices {
		byID[d.DeviceID] = d
	}
	a.setWakeTargets(desired.Devices)
	a.auth.dir = a.State
	a.auth.setWindows(desired.Devices, desired.ServerTime, online)

	skip := map[int64]bool{}
	if online {
		skip = a.processOperations(ctx, desired.Operations, byID)
	}

	statuses := make([]v1.DeviceStatus, 0, len(desired.Devices))
	now := a.Now()
	for _, d := range desired.Devices {
		ds := a.devs[d.DeviceID]
		if ds == nil {
			ds = &deviceState{}
			a.devs[d.DeviceID] = ds
		}
		// With someone at the TV to accept its prompt, try on every pass instead of backing off.
		if skip[d.DeviceID] || (now.Before(ds.next) && !a.auth.waiting(d.ADBAddress)) {
			st := ds.last
			st.DeviceID = d.DeviceID
			if !ds.next.IsZero() && now.Before(ds.next) {
				n := ds.next
				st.NextAttemptAt = &n
			}
			statuses = append(statuses, st)
			continue
		}
		st := reconcileDevice(ctx, a.dial(d.ADBAddress), d, a.Artifacts, now, ds.rebooted)
		if st.Reachable && st.Authorized {
			ds.rebooted = false
		}
		if st.LastError != "" || !st.Reachable {
			ds.failures++
			ds.next = now.Add(backoff(ds.failures))
			n := ds.next
			st.NextAttemptAt = &n
			a.Log.WarnContext(ctx, "reconcile failed", "device", d.DeviceID, "err", st.LastError, "retry_in", ds.next.Sub(now).Round(time.Second))
		} else {
			if ds.failures > 0 || ds.last.ObservedGeneration != st.ObservedGeneration {
				a.Log.InfoContext(ctx, "device reconciled", "device", d.DeviceID, "generation", st.ObservedGeneration, "compliant", st.Compliant)
			}
			ds.failures, ds.next = 0, time.Time{}
		}
		ds.last = st
		statuses = append(statuses, st)
	}

	if online {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		rep := v1.StatusReport{
			AgentVersion: a.Version, Hostname: a.Hostname,
			UptimeSeconds: int64(a.Now().Sub(a.started).Seconds()),
			MemAllocBytes: ms.Alloc, Devices: statuses,
			Discovered: a.discover(ctx),
		}
		if err := a.API.ReportStatus(ctx, rep); err != nil {
			a.Log.WarnContext(ctx, "report status", "err", err)
		}
	}

	if !online {
		return backoff(a.pollFailures)
	}
	interval := a.Interval
	if desired.PollIntervalSeconds > 0 {
		interval = time.Duration(desired.PollIntervalSeconds) * time.Second
	}
	return jitter(interval)
}

// processOperations executes new operations and (re-)reports results. It
// returns devices that should skip reconciliation this tick (e.g. rebooting).
func (a *Agent) processOperations(ctx context.Context, ops []v1.Operation, devices map[int64]v1.DeviceAssignment) map[int64]bool {
	skip := map[int64]bool{}
	for _, op := range ops {
		rec := a.ops[op.ID]
		if rec != nil && rec.State == "done" && rec.Result != nil && rec.Attempt >= op.Attempt {
			// Already executed this attempt; the server did not get (or
			// lost) our report. A higher attempt number means the server
			// wants a retry after a reported failure.
			a.Log.InfoContext(ctx, "operation already executed; re-reporting", "op", op.ID, "type", op.Type)
		} else {
			if rec != nil && rec.State == "running" {
				a.Log.WarnContext(ctx, "operation was interrupted; re-executing", "op", op.ID, "type", op.Type)
			}
			rec = &opRecord{ID: op.ID, DeviceID: op.DeviceID, Type: op.Type, Attempt: op.Attempt, State: "running", UpdatedAt: a.Now()}
			a.ops[op.ID] = rec
			a.saveOps(ctx)

			var dev tv.Device
			assign, assigned := devices[op.DeviceID]
			if assigned {
				dev = a.dial(assign.ADBAddress)
			}
			var res v1.OperationResult
			if op.Type == v1.OpReinstallLauncher && dev != nil {
				res = v1.OperationResult{Attempt: op.Attempt, StartedAt: a.Now()}
				if !op.ExpiresAt.IsZero() && a.Now().After(op.ExpiresAt) {
					res.Status, res.Message = v1.OpStatusRejected, "operation expired before execution"
				} else if err := dev.Connect(ctx); err != nil {
					res.Status, res.Message, res.Retryable = v1.OpStatusFailed, err.Error(), true
				} else if err := reinstallLauncher(ctx, dev, assign.Spec, a.Artifacts); err != nil {
					// A newer launcher on the TV won't change by retrying.
					res.Status, res.Message, res.Retryable = v1.OpStatusFailed, err.Error(), !errors.Is(err, ErrNewerInstalled)
				} else {
					res.Status, res.Message = v1.OpStatusSucceeded, "launcher reinstalled"
				}
				res.FinishedAt = a.Now()
			} else {
				res = executeOperation(ctx, dev, op, a.Now)
			}
			if op.Type == v1.OpReboot && res.Status == v1.OpStatusSucceeded {
				skip[op.DeviceID] = true
				if ds := a.devs[op.DeviceID]; ds != nil && launcherActive(ds.last) {
					ds.rebooted = true
				}
			}
			a.Log.InfoContext(ctx, "operation executed", "op", op.ID, "type", op.Type, "device", op.DeviceID, "status", res.Status, "msg", res.Message)
			rec.State, rec.Result, rec.UpdatedAt = "done", &res, a.Now()
			a.saveOps(ctx)
		}
		a.report(ctx, rec)
	}
	// Retry reports that previously failed to send.
	for _, rec := range a.ops {
		if rec.State == "done" && !rec.Reported {
			a.report(ctx, rec)
		}
	}
	a.ops.prune(a.Now())
	a.saveOps(ctx)
	return skip
}

func (a *Agent) report(ctx context.Context, rec *opRecord) {
	if err := a.API.ReportOperation(ctx, rec.ID, *rec.Result); err != nil {
		a.Log.WarnContext(ctx, "report operation result", "op", rec.ID, "err", err)
		rec.Reported = false
		return
	}
	rec.Reported = true
}

func (a *Agent) saveOps(ctx context.Context) {
	if err := a.State.Save(opLogFile, a.ops); err != nil {
		a.Log.ErrorContext(ctx, "persist operation log", "err", err)
	}
}

// backoff: 15s, 30s, 60s ... capped at 10 minutes, with ±20% jitter.
func backoff(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	d := 15 * time.Second * time.Duration(math.Pow(2, float64(min(failures-1, 10))))
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return jitter(d)
}

func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // jitter, not security
}

// discover refreshes the TVs seen on the network when they're older than DiscoverEvery. A failed
// browse keeps the previous result rather than reporting that every TV vanished.
func (a *Agent) discover(ctx context.Context) []v1.DiscoveredTV {
	if a.Discover == nil {
		return nil
	}
	every := a.DiscoverEvery
	if every == 0 {
		every = 5 * time.Minute
	}
	now := a.Now()
	if !a.discoveredAt.IsZero() && now.Sub(a.discoveredAt) < every {
		return a.discovered
	}
	a.discoveredAt = now
	found, err := a.Discover(ctx)
	if err != nil {
		a.Log.WarnContext(ctx, "discover tvs", "err", err)
		return a.discovered
	}
	if len(found) != len(a.discovered) {
		a.Log.InfoContext(ctx, "tvs seen on the network", "count", len(found))
	}
	a.discovered = found
	return found
}
