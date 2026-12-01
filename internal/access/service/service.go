// SPDX-License-Identifier: Apache-2.0

// Package service is the access service's loop: claim a credential with the hub's claim secret,
// then on every pass pull the schedule, store it, judge the clock, reconcile locks and climate,
// and report. With the control plane unreachable it carries on from the stored schedule. A hub its
// owner removed (v1.StatusHubRemoved) removes every code it owns from every lock, forgets its
// credential and schedule, and goes back to claiming.
package service

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/clock"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/schedule"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/client"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

// Files in the access state directory (all mode 0600 through internal/state).
const (
	CredentialsFile  = "credentials.json"   // the access credential
	ClockFile        = "clock.json"         // the last time saved while the clock was trusted
	ClimateFile      = "climate.json"       // what was last applied to each climate device
	PendingClearFile = "pending-clear.json" // locks still to be cleared after the hub was removed
	// EventsFile (events.go): events not yet accepted, and the stays whose first entry was seen.
)

// Credentials are the access service's own; never the TV agent's.
type Credentials struct {
	ServerURL    string `json:"server_url"`
	ControllerID int64  `json:"controller_id"`
	PropertyID   int64  `json:"property_id"`
	AccessToken  string `json:"access_token"`
}

// API is the control plane's access endpoints (internal/client implements it).
type API interface {
	AccessClaim(ctx context.Context, req v1.ClaimRequest) (v1.AccessEnrollResponse, *v1.ClaimPending, error)
	AccessSchedule(ctx context.Context, have int64) (v1.AccessScheduleResponse, error)
	// AccessReport sends a report. A nil error is any 2xx: the report was accepted, even if some
	// of its rows were dropped.
	AccessReport(ctx context.Context, r v1.AccessReport) (client.AccessReportResult, error)
}

// ErrRemoved: the control plane said this hub was removed from its organization.
var ErrRemoved = errors.New("this hub was removed from its organization")

func isRemoved(err error) bool {
	var s interface{ HTTPStatus() int }
	return errors.As(err, &s) && s.HTTPStatus() == v1.StatusHubRemoved
}

// Service is one access service.
type Service struct {
	Dir         state.Dir
	Server      string // control plane to claim at
	ClaimSecret []byte
	// NewAPI makes a client for baseURL with token ("" while claiming).
	NewAPI   func(baseURL, token string) API
	Locks    *locks.Reconciler
	Climate  *climate.Reconciler
	Clock    clock.Source
	Version  string
	Hostname string
	Log      *slog.Logger
	// Interval between passes until the control plane suggests one.
	Interval time.Duration
	// FixedInterval, when set, is the interval between passes whatever the control plane
	// suggests (access --simulate-interval, for demos).
	FixedInterval time.Duration
	Now           func() time.Time
	Sleep         func(context.Context, time.Duration) error

	creds    *Credentials
	api      API
	interval time.Duration
	// dropped is how many rows the last accepted report had dropped, so a change is logged once.
	dropped int
	// LastReport is the last report built (sent or not), for tests and logs.
	LastReport v1.AccessReport
}

type clockFile struct {
	LastTrusted time.Time `json:"last_trusted"`
}

// clockSaveEvery limits how often the clock floor is written (an SD card wears out).
const clockSaveEvery = 10 * time.Minute

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (s *Service) store() schedule.Store { return schedule.Store{Dir: s.Dir} }

// Run claims if needed and passes until ctx ends. A removed hub is handled and claims again.
func (s *Service) Run(ctx context.Context) error {
	if err := s.restoreClimate(); err != nil {
		return err
	}
	for {
		if err := s.EnsureClaimed(ctx); err != nil {
			return err
		}
		err := s.Step(ctx)
		if errors.Is(err, ErrRemoved) {
			s.HandleRemoved(ctx)
			continue
		}
		if err != nil {
			s.log().ErrorContext(ctx, "access pass failed", "err", err)
		}
		if err := s.sleep(ctx, cmp.Or(s.FixedInterval, s.interval, s.Interval, time.Minute)); err != nil {
			return err
		}
	}
}

func (s *Service) restoreClimate() error {
	var applied map[int64]climate.Applied
	if _, err := s.Dir.Load(ClimateFile, &applied); err != nil {
		return fmt.Errorf("read %s: %w", ClimateFile, err)
	}
	s.Climate.SetApplied(applied)
	return nil
}

// EnsureClaimed loads the credential, or waits until the hub's owner turns access on. While it
// waits it keeps clearing locks left from a removal.
func (s *Service) EnsureClaimed(ctx context.Context) error {
	if s.creds != nil {
		return nil
	}
	var c Credentials
	ok, err := s.Dir.Load(CredentialsFile, &c)
	if err != nil {
		return fmt.Errorf("read %s: %w", CredentialsFile, err)
	}
	if !ok {
		if c, err = s.claim(ctx); err != nil {
			return err
		}
	}
	s.creds = &c
	s.api = s.NewAPI(c.ServerURL, c.AccessToken)
	return nil
}

const (
	claimMinWait = 5 * time.Second
	claimMaxWait = 5 * time.Minute
)

func (s *Service) claim(ctx context.Context) (Credentials, error) {
	if s.Server == "" {
		return Credentials{}, errors.New("no credential and no control plane address: set --server")
	}
	if len(s.ClaimSecret) != v1.ClaimSecretBytes {
		return Credentials{}, errors.New("no claim secret: point --claim-secret-file at the hub's claim secret")
	}
	api := s.NewAPI(s.Server, "")
	req := v1.ClaimRequest{ClaimSecret: base64.RawURLEncoding.EncodeToString(s.ClaimSecret),
		Hostname: s.Hostname, AgentVersion: s.Version}
	backoff, logged := claimMinWait, false
	for {
		s.retryPendingClears(ctx)
		res, pending, err := api.AccessClaim(ctx, req)
		var wait time.Duration
		switch {
		case err == nil && pending == nil:
			c := Credentials{ServerURL: s.Server, ControllerID: res.ControllerID, PropertyID: res.PropertyID, AccessToken: res.AccessToken}
			if err := s.Dir.Save(CredentialsFile, c); err != nil {
				return Credentials{}, err
			}
			s.log().InfoContext(ctx, "access turned on for this hub", "controller", c.ControllerID, "property", c.PropertyID)
			return c, nil
		case err == nil:
			if !logged {
				s.log().InfoContext(ctx, "waiting for the hub's owner to turn access on", "claim_code", v1.ClaimCode(s.ClaimSecret))
				logged = true
			}
			wait, backoff = time.Duration(pending.RetryAfterSeconds)*time.Second, claimMinWait
		default:
			if ctx.Err() != nil {
				return Credentials{}, ctx.Err()
			}
			s.log().WarnContext(ctx, "access claim check failed; retrying", "err", err, "retry_in", backoff)
			wait, backoff = backoff, min(backoff*2, claimMaxWait)
		}
		if err := s.sleep(ctx, max(min(wait, claimMaxWait), claimMinWait)); err != nil {
			return Credentials{}, err
		}
	}
}

// Step is one pass. It returns ErrRemoved when the control plane says the hub was removed, and
// otherwise carries on whatever fails, from the stored schedule.
func (s *Service) Step(ctx context.Context) error {
	log := s.log()
	now := s.now()
	st := s.store()
	cur, err := st.Load()
	if err != nil {
		// A damaged schedule is enforced as no schedule would be: nothing added. Codes already on
		// the locks stay until a good schedule says otherwise (removing them needs a schedule).
		log.ErrorContext(ctx, "stored schedule unreadable", "err", err)
	}
	have := int64(0)
	if cur != nil {
		have = cur.Version
	}

	var fresh time.Time
	problem := ""
	resp, err := s.api.AccessSchedule(ctx, have)
	switch {
	case isRemoved(err):
		return ErrRemoved
	case err != nil:
		log.WarnContext(ctx, "control plane unreachable; enforcing the stored schedule", "err", err, "schedule_version", have)
	default:
		fresh = resp.ServerTime
		if resp.PollIntervalSeconds > 0 {
			s.interval = min(max(time.Duration(resp.PollIntervalSeconds)*time.Second, 15*time.Second), 10*time.Minute)
		}
		if resp.Schedule != nil {
			next, err := st.Save(*resp.Schedule, s.creds.ControllerID)
			switch {
			case errors.Is(err, schedule.ErrOlder):
				problem = v1.ScheduleOlder
				log.ErrorContext(ctx, "refused a schedule; enforcing the one held", "err", err)
			case errors.Is(err, schedule.ErrWrongController):
				problem = v1.ScheduleWrongController
				log.ErrorContext(ctx, "refused a schedule; enforcing the one held", "err", err)
			case err != nil:
				log.ErrorContext(ctx, "couldn't store the schedule; enforcing it from memory", "err", err)
				next = resp.Schedule
			}
			if next != nil && (cur == nil || next.Version != cur.Version) {
				log.InfoContext(ctx, "schedule updated", "version", next.Version)
			}
			if next != nil {
				cur = next
			}
		}
	}

	verdict := s.judgeClock(ctx, now, cur, fresh)
	if !verdict.Trusted {
		log.WarnContext(ctx, "clock not trusted: adding and removing nothing, holding climate", "reason", verdict.Reason)
	}

	s.retryPendingClears(ctx)

	lres := s.Locks.Pass(ctx, locks.PlanLocks(cur, now, verdict.Trusted), now)
	cres := s.Climate.Pass(ctx, climate.PlanClimate(cur, now, verdict.Trusted), now)
	s.saveClimate(ctx)
	events := s.collectEvents(ctx, cur)

	rep := v1.AccessReport{
		ServiceVersion: s.Version, ScheduleProblem: problem, ClockTrusted: verdict.Trusted, HubTime: now,
		Locks: lres.Locks, Codes: lres.Codes, Climate: cres, Events: events,
	}
	if cur != nil {
		rep.ScheduleVersion = cur.Version
	}
	s.LastReport = rep
	res, err := s.api.AccessReport(ctx, rep)
	if err != nil {
		if isRemoved(err) {
			return ErrRemoved
		}
		log.WarnContext(ctx, "report not delivered", "err", err)
		return nil
	}
	if res.Dropped != s.dropped {
		// The control plane no longer knows some of what this hub reports on (a lock deleted, a
		// stay moved to another unit): those rows are dropped, and the rest of the report stands.
		if res.Dropped > 0 {
			log.WarnContext(ctx, "the control plane dropped rows of the report that aren't this hub's", "dropped", res.Dropped,
				"accepted", res.Accepted)
		} else {
			log.InfoContext(ctx, "the control plane accepts every row of the report again")
		}
		s.dropped = res.Dropped
	}
	s.Locks.Delivered(rep.Codes)
	s.eventsAccepted(ctx, events)
	return nil
}

func (s *Service) judgeClock(ctx context.Context, now time.Time, cur *v1.AccessSchedule, fresh time.Time) clock.Verdict {
	var cf clockFile
	if _, err := s.Dir.Load(ClockFile, &cf); err != nil {
		s.log().WarnContext(ctx, "clock record unreadable", "err", err)
	}
	f := clock.Facts{Now: now, Synchronized: s.Clock.Synchronized(ctx), HardwareRTC: s.Clock.HasHardwareClock(ctx),
		LastSaved: cf.LastTrusted, FreshServerTime: fresh}
	if cur != nil {
		f.ScheduleServerTime = cur.ServerTime
	}
	v := clock.Judge(f)
	// Only a trusted time is recorded, so a clock that ran fast never raises the floor.
	if v.Trusted && (cf.LastTrusted.IsZero() || now.Sub(cf.LastTrusted) >= clockSaveEvery) {
		if err := s.Dir.Save(ClockFile, clockFile{LastTrusted: now}); err != nil {
			s.log().WarnContext(ctx, "couldn't record the time", "err", err)
		}
	}
	return v
}

func (s *Service) saveClimate(ctx context.Context) {
	applied := s.Climate.Applied()
	var prev map[int64]climate.Applied
	_, _ = s.Dir.Load(ClimateFile, &prev)
	if equalApplied(prev, applied) {
		return
	}
	if err := s.Dir.Save(ClimateFile, applied); err != nil {
		s.log().WarnContext(ctx, "couldn't record climate state", "err", err)
	}
}

func equalApplied(a, b map[int64]climate.Applied) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || v.Phase != w.Phase || (v.TargetC == nil) != (w.TargetC == nil) || (v.TargetC != nil && *v.TargetC != *w.TargetC) {
			return false
		}
	}
	return true
}

// HandleRemoved removes every code the service owns from every lock it knows, forgets its
// credential, schedule, climate record and undelivered events, and leaves the next Run iteration to claim again.
// Locks it couldn't clear are kept in PendingClearFile and retried on every claim poll and pass,
// for ever, until read back empty or a new schedule takes the lock over.
func (s *Service) HandleRemoved(ctx context.Context) {
	log := s.log()
	log.WarnContext(ctx, "this hub was removed from its organization: removing every code it owns, then waiting to be claimed again")
	pending := s.loadPending(ctx)
	if cur, err := s.store().Load(); err == nil && cur != nil {
		for _, l := range cur.Locks {
			if !slices.ContainsFunc(pending, func(p v1.AccessLock) bool { return p.Entity == l.Entity }) {
				pending = append(pending, l)
			}
		}
	}
	s.savePending(ctx, s.clear(ctx, pending))
	for _, f := range []string{CredentialsFile, schedule.File, ClimateFile, EventsFile} {
		if err := s.Dir.Remove(f); err != nil {
			log.ErrorContext(ctx, "couldn't forget", "file", f, "err", err)
		}
	}
	s.Climate.SetApplied(nil)
	s.Locks.Forget() // nothing carried over to whoever claims the hub next
	s.creds, s.api, s.interval = nil, nil, 0
}

// clear empties every owned slot on ls and returns the locks not read back empty.
func (s *Service) clear(ctx context.Context, ls []v1.AccessLock) []v1.AccessLock {
	if len(ls) == 0 {
		return nil
	}
	p := locks.WipePlan(ls)
	var entities []string
	for _, l := range ls {
		entities = append(entities, l.Entity)
	}
	s.Locks.Forget(entities...) // read every slot from the lock, trust nothing remembered
	s.Locks.Pass(ctx, p, s.now())
	left := s.Locks.Uncleared(p)
	s.Locks.Forget(entities...) // a later schedule's pass reads them all again
	var out []v1.AccessLock
	for _, l := range ls {
		if slices.Contains(left, l.LockID) || locks.OwnedSlots(l) == nil {
			out = append(out, l)
		}
	}
	if len(out) > 0 {
		s.log().ErrorContext(ctx, "codes could not be removed from some locks after the hub was removed; retrying", "locks", len(out))
	}
	return out
}

// retryPendingClears keeps clearing locks left from a removal. A lock the current schedule
// covers is the planner's from then on: it removes whatever that schedule doesn't account for.
func (s *Service) retryPendingClears(ctx context.Context) {
	pending := s.loadPending(ctx)
	if len(pending) == 0 {
		return
	}
	if cur, err := s.store().Load(); err == nil && cur != nil {
		pending = slices.DeleteFunc(pending, func(p v1.AccessLock) bool {
			return slices.ContainsFunc(cur.Locks, func(l v1.AccessLock) bool { return l.Entity == p.Entity })
		})
	}
	s.savePending(ctx, s.clear(ctx, pending))
}

func (s *Service) loadPending(ctx context.Context) []v1.AccessLock {
	var p []v1.AccessLock
	if _, err := s.Dir.Load(PendingClearFile, &p); err != nil {
		s.log().ErrorContext(ctx, "pending clears unreadable", "err", err)
	}
	return p
}

func (s *Service) savePending(ctx context.Context, p []v1.AccessLock) {
	var err error
	if len(p) == 0 {
		err = s.Dir.Remove(PendingClearFile)
	} else {
		err = s.Dir.Save(PendingClearFile, p)
	}
	if err != nil {
		s.log().ErrorContext(ctx, "couldn't record pending clears", "err", err)
	}
}
