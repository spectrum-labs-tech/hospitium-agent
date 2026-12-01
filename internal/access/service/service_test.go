// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/clock"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/schedule"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/sim"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/client"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

const (
	accessToken = "hsa_test_token"
	lockEntity  = "lock.front"
	headEntity  = "climate.head"
	stayCode    = "482913"
	week        = 7 * 24 * 60 * 60
)

var (
	// Check-in at t0, access two hours before, checkout two days later plus 30 minutes' grace.
	t0          = time.Date(2027, 1, 8, 16, 0, 0, 0, time.UTC)
	accessFrom  = t0.Add(-2 * time.Hour)
	accessUntil = t0.Add(48*time.Hour + 30*time.Minute)
	emSecret    = []byte("0123456789abcdef0123456789abcdef")
)

func f(v float64) *float64 { return &v }

func testSchedule(version int64) *v1.AccessSchedule {
	return &v1.AccessSchedule{
		ControllerID: 7, Version: version, ServerTime: t0.Add(-24 * time.Hour), HorizonUntil: t0.Add(8 * 7 * 24 * time.Hour),
		Units: []v1.AccessUnit{{UnitID: 1, EmergencySecret: base64.RawURLEncoding.EncodeToString(emSecret), EmergencyPeriodSeconds: week,
			Climate: &v1.ClimateSettings{Mode: v1.ClimateHeat, PreconditionSeconds: 6 * 3600,
				Heat: v1.ClimateTargets{OccupiedC: 21, VacantC: f(16)}, Cool: v1.ClimateTargets{OccupiedC: 24},
				GuestMinC: 18, GuestMaxC: 25, HardMinC: 10, HardMaxC: 27}}},
		Locks: []v1.AccessLock{{LockID: 10, Entity: lockEntity, UnitIDs: []int64{1}, CodeLength: 6,
			EmergencySlots: []int{9, 10}, StaySlotFirst: 11, StaySlotLast: 30}},
		Climate: []v1.ClimateDevice{{DeviceID: 20, Entity: headEntity, UnitID: 1}},
		Stays: []v1.AccessStay{{StayID: 100, UnitIDs: []int64{1}, CheckIn: t0, CheckOut: t0.Add(48 * time.Hour),
			AccessFrom: accessFrom, AccessUntil: accessUntil, Code: stayCode, Slots: []v1.StaySlot{{LockID: 10, Slot: 11}}}},
	}
}

// fakeCP is the control plane's access endpoints.
type fakeCP struct {
	mu         sync.Mutex
	secret     string
	claimed    bool
	claimPolls int
	removed    bool
	down       bool
	schedule   *v1.AccessSchedule
	serverTime time.Time
	haves      []int64
	reports    []v1.AccessReport
}

func (c *fakeCP) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.down {
			panic(http.ErrAbortHandler) // the connection drops: unreachable, not an answer
		}
		write := func(status int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		}
		if r.URL.Path == v1.PathAccessClaim {
			var req v1.ClaimRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			c.claimPolls++
			if r.Header.Get("Authorization") != "" {
				t.Error("a claim carried a token")
			}
			if req.ClaimSecret != c.secret || !c.claimed {
				write(http.StatusAccepted, v1.ClaimPending{Status: "waiting", RetryAfterSeconds: 1, ServerTime: c.serverTime})
				return
			}
			c.removed = false
			write(http.StatusOK, v1.AccessEnrollResponse{ControllerID: 7, AccessToken: accessToken, PropertyID: 3})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+accessToken {
			write(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if c.removed {
			write(v1.StatusHubRemoved, map[string]string{"error": "hub removed"})
			return
		}
		switch r.URL.Path {
		case v1.PathAccessSchedule:
			have, _ := strconv.ParseInt(r.URL.Query().Get(v1.QueryAccessHave), 10, 64)
			c.haves = append(c.haves, have)
			res := v1.AccessScheduleResponse{PollIntervalSeconds: 60, ServerTime: c.serverTime}
			if c.schedule == nil || c.schedule.Version == have {
				res.Unchanged = true
			} else {
				sc := *c.schedule
				sc.ServerTime = c.serverTime
				res.Schedule = &sc
			}
			write(http.StatusOK, res)
		case v1.PathAccessReport:
			var rep v1.AccessReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			c.reports = append(c.reports, rep)
			write(http.StatusNoContent, nil)
		default:
			http.NotFound(w, r)
		}
	})
}

func (c *fakeCP) set(f func(*fakeCP)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

type harness struct {
	t     *testing.T
	cp    *fakeCP
	srv   *httptest.Server
	dir   state.Dir
	locks *sim.Locks
	clim  *sim.Climate
	now   time.Time
	clk   clock.Fixed
	svc   *Service
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	secret := make([]byte, v1.ClaimSecretBytes)
	for i := range secret {
		secret[i] = byte(i)
	}
	h := &harness{t: t, dir: state.Dir(t.TempDir()), locks: sim.NewLocks(), clim: sim.NewClimate(),
		now: t0.Add(-24 * time.Hour), clk: clock.Fixed{Sync: clock.SyncYes}}
	h.cp = &fakeCP{secret: base64.RawURLEncoding.EncodeToString(secret), serverTime: h.now, schedule: testSchedule(1)}
	h.srv = httptest.NewServer(h.cp.handler(t))
	t.Cleanup(h.srv.Close)
	h.svc = h.newService(secret)
	return h
}

// newService builds a service over the harness's state directory, as a restart would.
func (h *harness) newService(secret []byte) *Service {
	return &Service{
		Dir: h.dir, Server: h.srv.URL, ClaimSecret: secret, Version: "test", Hostname: "hub",
		NewAPI:  func(base, token string) API { return client.New(base, token, "test") },
		Locks:   &locks.Reconciler{Driver: h.locks, VerifyReads: 2, Attempts: 2, CommandTimeout: time.Second},
		Climate: &climate.Reconciler{Driver: h.clim},
		Clock:   clockFunc{h},
		Now:     func() time.Time { return h.now },
		Sleep:   func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
}

type clockFunc struct{ h *harness }

func (c clockFunc) Synchronized(ctx context.Context) clock.Sync { return c.h.clk.Synchronized(ctx) }
func (c clockFunc) HasHardwareClock(ctx context.Context) bool   { return c.h.clk.HasHardwareClock(ctx) }
func (h *harness) at(t time.Time)                               { h.now = t; h.cp.set(func(c *fakeCP) { c.serverTime = t }) }
func (h *harness) slot(n int) locks.Slot                        { return h.locks.Get(lockEntity).Slots[n] }
func (h *harness) step() error                                  { h.t.Helper(); return h.svc.Step(context.Background()) }
func (h *harness) mustStep()                                    { h.t.Helper(); must(h.t, h.step()) }
func (h *harness) claimNow()                                    { h.cp.set(func(c *fakeCP) { c.claimed = true }) }
func (h *harness) ensureClaimed() error                         { return h.svc.EnsureClaimed(context.Background()) }
func (h *harness) reports() []v1.AccessReport {
	h.cp.mu.Lock()
	defer h.cp.mu.Unlock()
	return append([]v1.AccessReport(nil), h.cp.reports...)
}
func (h *harness) down(d bool) { h.cp.set(func(c *fakeCP) { c.down = d }) }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func codeState(r v1.AccessReport, stay int64) (string, string) {
	for _, c := range r.Codes {
		if c.StayID == stay {
			return c.State, c.Reason
		}
	}
	return "", ""
}

func (h *harness) claimAndStart() {
	h.t.Helper()
	h.claimNow()
	must(h.t, h.ensureClaimed())
	h.mustStep()
}

func TestClaimWaitsForTheOwnerThenEnforces(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Not yet turned on: the service polls with the hub's claim secret and gives up only with ctx.
	ctx, cancel := context.WithCancel(context.Background())
	polls := 0
	h.svc.Sleep = func(ctx context.Context, _ time.Duration) error {
		polls++
		if polls == 3 {
			h.claimNow()
		}
		return ctx.Err()
	}
	must(t, h.svc.EnsureClaimed(ctx))
	cancel()
	var creds Credentials
	if ok, err := h.dir.Load(CredentialsFile, &creds); !ok || err != nil || creds.AccessToken != accessToken {
		t.Fatalf("credential not saved: %+v %v", creds, err)
	}

	// A day ahead: the schedule arrives, the stay waits, the emergency code goes on.
	h.mustStep()
	if h.slot(11).InUse {
		t.Fatal("a code went on before access opened")
	}
	rep := h.reports()[0]
	if rep.ScheduleVersion != 1 || !rep.ClockTrusted {
		t.Fatalf("report %+v", rep)
	}
	if st, _ := codeState(rep, 100); st != v1.CodeWaiting {
		t.Fatalf("stay before access: %s", st)
	}
	per := v1.EmergencyPeriod(h.now, week)
	if got := h.slot([]int{9, 10}[per%2]); !got.InUse || got.Code != v1.EmergencyCode(emSecret, per, 6) {
		t.Fatalf("emergency code not on the lock: %+v", got)
	}
	// Access opens: on the lock, read back, reported confirmed; climate preconditioned.
	h.at(accessFrom)
	h.mustStep()
	if got := h.slot(11); !got.InUse || got.Code != stayCode {
		t.Fatalf("slot 11 %+v", got)
	}
	rep = h.reports()[len(h.reports())-1]
	if st, _ := codeState(rep, 100); st != v1.CodeConfirmed {
		t.Fatalf("stay at access: %s", st)
	}
	if d := h.clim.Get(headEntity); d.Mode != "heat" || *d.TargetC != 21 {
		t.Fatalf("head %+v", d)
	}
	for _, c := range rep.Codes {
		if c.Slot < 9 {
			t.Fatalf("reported an owner slot: %+v", c)
		}
	}
}

func TestOfflineArrivalAndDeparture(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.claimAndStart() // schedule stored a day ahead
	h.down(true)

	h.at(accessFrom.Add(time.Minute))
	h.mustStep()
	if got := h.slot(11); got.Code != stayCode {
		t.Fatalf("offline arrival: code not stored (%+v)", got)
	}
	if st, _ := codeState(h.svc.LastReport, 100); st != v1.CodeConfirmed {
		t.Fatalf("offline arrival: %s", st)
	}
	h.at(accessUntil.Add(-time.Minute))
	h.mustStep()
	if !h.slot(11).InUse {
		t.Fatal("removed before access closed")
	}
	h.at(accessUntil)
	h.mustStep()
	if h.slot(11).InUse {
		t.Fatal("offline departure: code still on the lock")
	}
	if st, _ := codeState(h.svc.LastReport, 100); st != v1.CodeRemoved {
		t.Fatalf("offline departure: %s", st)
	}
	if d := h.clim.Get(headEntity); *d.TargetC != 16 {
		t.Fatalf("offline departure: no setback (%v)", *d.TargetC)
	}
	// Back online: the report reaches the control plane.
	n := len(h.reports())
	h.down(false)
	h.mustStep()
	if len(h.reports()) != n+1 {
		t.Fatal("no report once back online")
	}
}

// A restart with no control plane carries on from the stored schedule and credential.
func TestRestartOfflineUsesTheStoredSchedule(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.claimAndStart()
	h.down(true)
	h.svc = h.newService(nil) // no claim secret needed: the credential is on disk
	must(t, h.ensureClaimed())
	must(t, h.svc.restoreClimate())
	h.at(accessFrom)
	h.mustStep()
	if h.slot(11).Code != stayCode {
		t.Fatal("restarted offline and didn't enforce the stored schedule")
	}
}

func TestUntrustedClockChangesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		clk  clock.Fixed
		// back moves the hub's clock this far behind the last trusted time before the pass.
		back time.Duration
	}{
		{"no sync and no hardware clock", clock.Fixed{Sync: clock.SyncNo}, 0},
		{"hardware clock gone back in time", clock.Fixed{Sync: clock.SyncUnknown, RTC: true}, time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.at(accessFrom.Add(time.Hour))
			h.claimAndStart() // trusted: code confirmed, climate set
			if h.slot(11).Code != stayCode {
				t.Fatal("setup: code not stored")
			}
			h.clim.Guest(headEntity, "heat", 30) // above the hard limit (27)
			before := len(h.locks.Get(lockEntity).Log)
			h.clk = c.clk
			// Past checkout by the hub's clock, but it can't be trusted.
			when := accessUntil.Add(time.Hour)
			if c.back > 0 {
				when = h.now.Add(-c.back)
			}
			h.now = when
			h.down(true) // no fresh server time to vouch for it either
			h.mustStep()
			if h.slot(11).Code != stayCode {
				t.Fatal("removed a code with an untrusted clock")
			}
			for _, cmd := range h.locks.Get(lockEntity).Log[before:] {
				if cmd != "status" {
					t.Fatalf("an untrusted clock sent %q to the lock", cmd)
				}
			}
			rep := h.svc.LastReport
			if rep.ClockTrusted {
				t.Fatal("reported clock_trusted")
			}
			if st, reason := codeState(rep, 100); st != v1.CodeConfirmed || reason != locks.ReasonClockUntrusted {
				t.Fatalf("stay: %s/%s", st, reason)
			}
			if d := h.clim.Get(headEntity); d.Mode != "heat" || *d.TargetC != 27 {
				t.Fatalf("climate on an untrusted clock: %+v (want held, clamped to the hard limit)", d)
			}
		})
	}
}

func TestLowerVersionedScheduleIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.cp.set(func(c *fakeCP) { c.schedule = testSchedule(5) })
	h.claimAndStart()
	// The control plane now offers version 3, which moves the stay into slot 12 with another code.
	old := testSchedule(3)
	old.Stays[0].Code, old.Stays[0].Slots[0].Slot = "135790", 12
	h.cp.set(func(c *fakeCP) { c.schedule = old })
	h.at(accessFrom)
	h.mustStep()
	if v, _ := (schedule.Store{Dir: h.dir}).Version(); v != 5 {
		t.Fatalf("stored version %d, want 5", v)
	}
	if h.slot(11).Code != stayCode || h.slot(12).InUse {
		t.Fatal("enforced the older schedule")
	}
	if h.svc.LastReport.ScheduleVersion != 5 {
		t.Fatalf("reported version %d", h.svc.LastReport.ScheduleVersion)
	}
	h.cp.mu.Lock()
	defer h.cp.mu.Unlock()
	if last := h.cp.haves[len(h.cp.haves)-1]; last != 5 {
		t.Fatalf("polled with have=%d, want 5", last)
	}
}

func TestRemovedHubClearsEveryCodeAndClaimsAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.at(accessFrom)
	h.claimAndStart()
	h.locks.PutForeign(lockEntity, 20, "777777") // in an owned slot
	h.locks.PutForeign(lockEntity, 3, "123456")  // the owner's
	h.cp.set(func(c *fakeCP) { c.removed = true; c.claimed = false })

	if err := h.step(); !errors.Is(err, ErrRemoved) {
		t.Fatalf("step: %v, want ErrRemoved", err)
	}
	h.svc.HandleRemoved(context.Background())
	l := h.locks.Get(lockEntity)
	for slot := 9; slot <= 30; slot++ {
		if l.Slots[slot].InUse {
			t.Fatalf("slot %d still holds a code after removal", slot)
		}
	}
	if !l.Slots[3].InUse {
		t.Fatal("the owner's code was removed")
	}
	for _, f := range []string{CredentialsFile, schedule.File, ClimateFile, PendingClearFile} {
		if ok, _ := h.dir.Load(f, new(json.RawMessage)); ok {
			t.Fatalf("%s survived the removal", f)
		}
	}
	// Back to claiming, with the same secret; the owner turns access on again.
	polls := 0
	h.svc.Sleep = func(ctx context.Context, _ time.Duration) error {
		polls++
		if polls == 2 {
			h.claimNow()
		}
		return ctx.Err()
	}
	must(t, h.ensureClaimed())
	if polls < 2 {
		t.Fatal("didn't wait to be claimed again")
	}
}

// A lock that can't be cleared at removal is retried on every claim poll until it is.
func TestRemovalRetriesALockItCouldNotClear(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.at(accessFrom)
	h.claimAndStart()
	h.locks.Update(lockEntity, func(l *sim.Lock) { l.Unreachable = true })
	h.cp.set(func(c *fakeCP) { c.removed = true; c.claimed = false })
	if err := h.step(); !errors.Is(err, ErrRemoved) {
		t.Fatalf("step: %v", err)
	}
	h.svc.HandleRemoved(context.Background())
	var pending []v1.AccessLock
	if ok, _ := h.dir.Load(PendingClearFile, &pending); !ok || len(pending) != 1 {
		t.Fatalf("pending clears %+v", pending)
	}
	polls := 0
	h.svc.Sleep = func(ctx context.Context, _ time.Duration) error {
		polls++
		switch polls {
		case 2:
			h.locks.Update(lockEntity, func(l *sim.Lock) { l.Unreachable = false })
		case 4:
			h.claimNow()
		}
		return ctx.Err()
	}
	must(t, h.ensureClaimed())
	if h.slot(11).InUse {
		t.Fatal("the code stayed on a lock that came back")
	}
	if ok, _ := h.dir.Load(PendingClearFile, &pending); ok {
		t.Fatal("pending clear not dropped once the lock was clear")
	}
}

// Run, end to end: claim, pass, removed, claim again, pass; stopped by its context.
func TestRunCyclesThroughRemoval(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.at(accessFrom)
	h.claimNow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleeps := 0
	h.svc.Sleep = func(ctx context.Context, _ time.Duration) error {
		sleeps++
		switch sleeps {
		case 1: // after the first pass
			if h.slot(11).Code != stayCode {
				t.Error("first pass didn't store the code")
			}
			h.cp.set(func(c *fakeCP) { c.removed = true; c.claimed = false })
		case 3: // waiting to be claimed again
			if h.slot(11).InUse {
				t.Error("the code stayed after removal")
			}
			h.claimNow()
		case 4: // after the first pass of the new claim
			cancel()
		}
		return ctx.Err()
	}
	if err := h.svc.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if h.slot(11).Code != stayCode {
		t.Fatal("after claiming again, the stay's code isn't back")
	}
}
