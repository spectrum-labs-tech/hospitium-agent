// SPDX-License-Identifier: Apache-2.0

package locks

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// Driver reaches the locks. It is the only way the service touches one, and it is only ever asked
// about owned slots. Implementations must be safe for concurrent use on different entities; the
// reconciler never sends two commands to one entity at once.
type Driver interface {
	// Status reports whether the lock answers, and its battery when known: read from
	// batteryEntity when that is set, otherwise from the lock entity itself.
	Status(ctx context.Context, entity, batteryEntity string) (Info, error)
	// SetCode sends code to slot. Returning nil means sent, not stored.
	SetCode(ctx context.Context, entity string, slot int, code string) error
	// ClearCode sends a clear of slot. Returning nil means sent, not cleared.
	ClearCode(ctx context.Context, entity string, slot int) error
	// Refresh asks the lock itself for slot's content, so that the next Read reflects the lock
	// rather than a cache.
	Refresh(ctx context.Context, entity string, slot int) error
	// Read returns slot's content as the driver last knew it, which may be a cache.
	Read(ctx context.Context, entity string, slot int) (Slot, error)
}

// Info is a lock's own state.
type Info struct {
	Reachable      bool
	BatteryPercent *int
}

// Slot is one user-code slot's content.
type Slot struct {
	InUse bool
	Code  string
}

func (s Slot) matches(sp SlotPlan) bool {
	switch sp.Want {
	case Code:
		return s.InUse && s.Code == sp.Code
	case Empty:
		return !s.InUse
	default:
		return true
	}
}

// Reconciler drives a Driver to a Plan. It remembers what it last read back from each slot (in
// memory only: after a restart it reads every owned slot again before trusting anything).
type Reconciler struct {
	Driver Driver
	Log    *slog.Logger
	// Settle is how long to wait after a write, and between read-backs, before asking the lock.
	Settle time.Duration
	// VerifyReads is how many refresh-and-read rounds follow each write before it counts as failed.
	VerifyReads int
	// Attempts is how many writes one slot gets per pass; the next pass tries again.
	Attempts int
	// CommandTimeout bounds each driver call; a lock that answers later counts as no answer.
	CommandTimeout time.Duration
	// AuditEvery is how often every owned slot is refreshed from the lock, to find a code someone
	// put there by hand. Between audits a slot is refreshed when the driver's cached value differs
	// from what was last read back.
	AuditEvery time.Duration
	// Sleep waits (tests replace it); nil means a real, context-aware wait.
	Sleep func(context.Context, time.Duration) error
	// Now stamps each read-back from a lock, which is what a code's ObservedAt reports; nil means
	// the time the pass was given.
	Now func() time.Time

	mu    sync.Mutex
	locks map[string]*lockMemory // by entity
	last  map[statusKey]v1.CodeStatus
	// unsent are removals no accepted report has carried yet (see Delivered). A report is a
	// snapshot, and a closed stay leaves the schedule v1.ClosedStayDays after its access ends, so
	// without this a code removed while the control plane was unreachable for longer than that
	// would never be reported removed. While the stay is still in the schedule its intent reports
	// the removal on every pass, and this only repeats the same row.
	unsent map[statusKey]v1.CodeStatus
}

// maxUnsentAge bounds how long a removal waits for an accepted report before it is dropped.
const maxUnsentAge = 7 * 24 * time.Hour

// Defaults for a real lock. A BE469ZP can take ten seconds or more to answer (see the README).
const (
	DefaultSettle         = 3 * time.Second
	DefaultVerifyReads    = 3
	DefaultAttempts       = 2
	DefaultCommandTimeout = 30 * time.Second
	DefaultAuditEvery     = 6 * time.Hour
)

type slotMemory struct {
	Read     bool      // a read-back after a refresh has been seen for this slot
	ReadAt   time.Time // when the slot was last read back from the lock
	Content  Slot
	Ref      Ref    // whose code Content is, when known
	Reason   string // why the last write didn't take
	Attempts int    // writes tried in the current pass
}

type orphan struct {
	Ref  Ref
	Code string
}

type lockMemory struct {
	mu        sync.Mutex // one command at a time per lock
	slots     map[int]*slotMemory
	lastAudit time.Time
	reachable bool
	battery   *int
	orphans   map[int]orphan // slot -> a code being removed that no current intent reports
}

type statusKey struct {
	LockID int64
	Slot   int
	Ref    Ref
}

// Result is one pass's report material.
type Result struct {
	Locks []v1.LockStatus
	Codes []v1.CodeStatus
}

func (r *Reconciler) memory(entity string) *lockMemory {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.locks == nil {
		r.locks = map[string]*lockMemory{}
		r.last = map[statusKey]v1.CodeStatus{}
	}
	m := r.locks[entity]
	if m == nil {
		m = &lockMemory{slots: map[int]*slotMemory{}, orphans: map[int]orphan{}}
		r.locks[entity] = m
	}
	return m
}

// Forget drops what is remembered about the given locks (every lock when none is given), so the
// next pass reads each of their slots from the lock again.
func (r *Reconciler) Forget(entities ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(entities) == 0 {
		r.locks, r.last, r.unsent = nil, nil, nil
		return
	}
	for _, e := range entities {
		delete(r.locks, e)
	}
}

func (r *Reconciler) settle(ctx context.Context) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, r.Settle)
	}
	if r.Settle <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(r.Settle)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *Reconciler) call(ctx context.Context, f func(context.Context) error) error {
	d := cmp.Or(r.CommandTimeout, DefaultCommandTimeout)
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return f(ctx)
}

// readTime is when a read-back during a pass at now happened.
func (r *Reconciler) readTime(now time.Time) time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return now
}

func (r *Reconciler) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Pass makes every lock in p match it, as far as it can in one pass, and reports. Locks are
// driven concurrently, each strictly one command at a time.
func (r *Reconciler) Pass(ctx context.Context, p Plan, now time.Time) Result {
	byEntity := map[string][]LockPlan{}
	var entities []string
	for _, lp := range p.Locks {
		if _, ok := byEntity[lp.Entity]; !ok {
			entities = append(entities, lp.Entity)
		}
		byEntity[lp.Entity] = append(byEntity[lp.Entity], lp)
	}
	var wg sync.WaitGroup
	for _, e := range entities {
		m := r.memory(e)
		wg.Go(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			for _, lp := range byEntity[e] {
				r.passLock(ctx, m, lp, p, now)
			}
		})
	}
	wg.Wait()
	return r.report(p, now)
}

func (r *Reconciler) passLock(ctx context.Context, m *lockMemory, lp LockPlan, p Plan, now time.Time) {
	log := r.log().With("lock_id", lp.LockID, "entity", lp.Entity)
	var info Info
	err := r.call(ctx, func(ctx context.Context) error {
		var err error
		info, err = r.Driver.Status(ctx, lp.Entity, lp.BatteryEntity)
		return err
	})
	m.reachable = err == nil && info.Reachable
	m.battery = info.BatteryPercent
	if !m.reachable {
		log.WarnContext(ctx, "lock unreachable", "err", err)
		for _, sp := range lp.Slots {
			if sm := m.slot(sp.Slot); !sm.holds(sp) {
				sm.Reason = v1.ReasonLockUnreachable
			}
		}
		return
	}
	if !p.Trusted {
		return // read-only: reachability is all an untrusted pass learns
	}

	// Learn what is in every owned slot: all of them from the lock at an audit, otherwise only
	// those whose cached value differs from what was last read back.
	audit := m.lastAudit.IsZero() || now.Sub(m.lastAudit) >= cmp.Or(r.AuditEvery, DefaultAuditEvery)
	allRead := true
	for _, sp := range lp.Slots {
		sm := m.slot(sp.Slot)
		sm.Attempts = 0
		if !audit && sm.Read {
			var cached Slot
			err := r.call(ctx, func(ctx context.Context) error {
				var err error
				cached, err = r.Driver.Read(ctx, lp.Entity, sp.Slot)
				return err
			})
			if err == nil && cached == sm.Content {
				continue
			}
		}
		if s, ok := r.refreshRead(ctx, lp.Entity, sp.Slot); ok {
			r.learn(sm, s, sp, r.readTime(now))
		} else {
			sm.Read = false
			allRead = false
		}
	}
	if audit && allRead {
		m.lastAudit = now
	}

	for _, sp := range lp.Slots {
		sm := m.slot(sp.Slot)
		if sp.Want == Empty && sm.Content.InUse && !p.coveredBy(lp.LockID, sp.Slot, sm.Ref, sm.Content.Code) {
			if _, ok := m.orphans[sp.Slot]; !ok {
				m.orphans[sp.Slot] = orphan{Ref: sm.Ref, Code: sm.Content.Code}
				if sm.Ref.IsZero() {
					log.WarnContext(ctx, "removing a code the schedule doesn't account for", "slot", sp.Slot)
				} else {
					// An emergency code past its period, or a stay no longer in the schedule.
					log.InfoContext(ctx, "removing an expired code", refAttrs(sp.Slot, sm.Ref)...)
				}
			}
		}
		for sm.Attempts < cmp.Or(r.Attempts, DefaultAttempts) && !sm.holds(sp) {
			if ctx.Err() != nil {
				return
			}
			sm.Attempts++
			r.write(ctx, log, lp.Entity, sm, sp, now)
		}
		if sm.holds(sp) {
			sm.Reason = ""
		}
	}
}

// holds reports whether the slot was read back from the lock holding what sp wants.
func (sm *slotMemory) holds(sp SlotPlan) bool { return sm.Read && sm.Content.matches(sp) }

func (m *lockMemory) slot(n int) *slotMemory {
	sm := m.slots[n]
	if sm == nil {
		sm = &slotMemory{}
		m.slots[n] = sm
	}
	return sm
}

// learn records a read-back made at at, keeping track of whose code it is.
func (r *Reconciler) learn(sm *slotMemory, s Slot, sp SlotPlan, at time.Time) {
	switch {
	case !s.InUse:
		sm.Ref = Ref{}
	case sp.Want == Code && s.Code == sp.Code:
		sm.Ref = sp.Ref
	case sm.Read && sm.Content.InUse && s.Code == sm.Content.Code:
		// unchanged: keep whose it was
	default:
		sm.Ref = Ref{}
	}
	sm.Read, sm.Content, sm.ReadAt = true, s, at
}

// refreshRead asks the lock for slot and reads the answer.
func (r *Reconciler) refreshRead(ctx context.Context, entity string, slot int) (Slot, bool) {
	if err := r.call(ctx, func(ctx context.Context) error { return r.Driver.Refresh(ctx, entity, slot) }); err != nil {
		return Slot{}, false
	}
	var s Slot
	err := r.call(ctx, func(ctx context.Context) error {
		var err error
		s, err = r.Driver.Read(ctx, entity, slot)
		return err
	})
	return s, err == nil
}

// write sends one store or clear and verifies it: wait, refresh from the lock, read, compare, a
// few times. An unchanged slot or no answer is a failure.
func (r *Reconciler) write(ctx context.Context, log *slog.Logger, entity string, sm *slotMemory, sp SlotPlan, now time.Time) {
	// A clear names whose code it removes, as far as is known (an empty plan names nobody).
	ref := sp.Ref
	if sp.Want == Empty && sm.Content.InUse {
		ref = sm.Ref
	}
	log = log.With(refAttrs(sp.Slot, ref)...)
	if sp.Want == Code && sp.Code == "" {
		// The planner never asks for this; an empty code must reach no lock, where it could
		// read as a clear.
		sm.Reason = ReasonNoCode
		return
	}
	var err error
	if sp.Want == Code {
		err = r.call(ctx, func(ctx context.Context) error { return r.Driver.SetCode(ctx, entity, sp.Slot, sp.Code) })
	} else {
		err = r.call(ctx, func(ctx context.Context) error { return r.Driver.ClearCode(ctx, entity, sp.Slot) })
	}
	if err != nil {
		sm.Reason = v1.ReasonNoAnswer
		log.WarnContext(ctx, "lock command failed", "err", err)
		return
	}
	if sp.Want == Code {
		log.InfoContext(ctx, "lock code set")
	} else {
		log.InfoContext(ctx, "lock code clear sent")
	}
	answered := false
	for range max(r.VerifyReads, 1) {
		if r.settle(ctx) != nil {
			break
		}
		s, ok := r.refreshRead(ctx, entity, sp.Slot)
		if !ok {
			continue
		}
		answered = true
		r.learn(sm, s, sp, r.readTime(now))
		if s.matches(sp) {
			sm.Reason = ""
			if sp.Want == Code {
				log.InfoContext(ctx, "lock code confirmed")
			} else {
				log.InfoContext(ctx, "lock code removed")
			}
			return
		}
	}
	if answered {
		sm.Reason = v1.ReasonNotConfirmed
	} else {
		sm.Reason = v1.ReasonNoAnswer
		sm.Read = false
	}
	log.WarnContext(ctx, "lock slot not verified", "reason", sm.Reason, "attempt", sm.Attempts)
}

// refAttrs names a slot and whose code it is for a log line. The code itself is never logged.
func refAttrs(slot int, ref Ref) []any {
	out := []any{"slot", slot}
	switch {
	case ref.StayID != 0:
		out = append(out, "stay_id", ref.StayID)
	case ref.EmergencyUnitID != 0:
		out = append(out, "emergency_unit_id", ref.EmergencyUnitID, "emergency_period", ref.EmergencyPeriod)
	}
	return out
}

// coveredBy reports whether an intent in the plan already reports the code in this slot (a closed
// stay being removed), so it isn't also reported as an orphan.
func (p Plan) coveredBy(lockID int64, slot int, ref Ref, code string) bool {
	for _, in := range p.Intents {
		if in.LockID == lockID && in.Slot == slot && in.Phase == Closed && (in.Ref == ref || in.Code == code) {
			return true
		}
	}
	return false
}

func (r *Reconciler) report(p Plan, now time.Time) Result {
	var res Result
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == nil {
		r.last = map[statusKey]v1.CodeStatus{}
	}
	if r.unsent == nil {
		r.unsent = map[statusKey]v1.CodeStatus{}
	}
	entityOf := map[int64]string{}
	for _, lp := range p.Locks {
		entityOf[lp.LockID] = lp.Entity
		m := r.locks[lp.Entity]
		res.Locks = append(res.Locks, v1.LockStatus{LockID: lp.LockID, Reachable: m.reachable,
			BatteryPercent: m.battery, ObservedAt: now})
	}
	slotOf := func(lockID int64, slot int) *slotMemory {
		m := r.locks[entityOf[lockID]]
		if m == nil {
			return nil
		}
		return m.slots[slot]
	}
	// A code's ObservedAt is when its slot was last read back from the lock, kept across passes
	// that don't read it again; the report's time only when it has never been read.
	observed := func(sm *slotMemory) time.Time {
		if sm != nil && !sm.ReadAt.IsZero() {
			return sm.ReadAt
		}
		return now
	}
	for _, in := range p.Intents {
		sm := slotOf(in.LockID, in.Slot)
		cs := v1.CodeStatus{StayID: in.Ref.StayID, EmergencyUnitID: in.Ref.EmergencyUnitID,
			EmergencyPeriod: in.Ref.EmergencyPeriod, LockID: in.LockID, Slot: in.Slot, ObservedAt: observed(sm)}
		key := statusKey{in.LockID, in.Slot, in.Ref}
		switch in.Phase {
		case Invalid:
			cs.State, cs.Reason = v1.CodeFailed, in.Reason
		case Waiting:
			cs.State = v1.CodeWaiting
		case Unknown:
			cs.State = v1.CodeWaiting
			if prev, ok := r.last[key]; ok {
				cs.State, cs.ObservedAt = prev.State, prev.ObservedAt
			}
			cs.Reason = v1.ReasonClockUntrusted
		case Open:
			if sm != nil && sm.Read && sm.Content.InUse && sm.Content.Code == in.Code {
				cs.State = v1.CodeConfirmed
			} else {
				cs.State, cs.Reason = v1.CodeFailed, v1.ReasonNotConfirmed
				if sm != nil && sm.Reason != "" {
					cs.Reason = sm.Reason
				}
			}
		case Closed:
			if sm != nil && sm.Read && (!sm.Content.InUse || sm.Content.Code != in.Code) {
				cs.State = v1.CodeRemoved
			} else {
				cs.State, cs.Reason = v1.CodeRemoveFailed, v1.ReasonNotConfirmed
				if sm != nil && sm.Reason != "" {
					cs.Reason = sm.Reason
				}
			}
		}
		if in.Phase != Unknown {
			r.last[key] = cs
		}
		res.Codes = append(res.Codes, cs)
	}
	// Codes being removed that no intent reports: a stay that left the schedule, or a code
	// nobody accounts for. Reported until read back as gone, then once as removed.
	for _, lp := range p.Locks {
		m := r.locks[lp.Entity]
		for slot, o := range m.orphans {
			sm := m.slots[slot]
			cs := v1.CodeStatus{StayID: o.Ref.StayID, EmergencyUnitID: o.Ref.EmergencyUnitID,
				EmergencyPeriod: o.Ref.EmergencyPeriod, LockID: lp.LockID, Slot: slot, ObservedAt: observed(sm)}
			switch {
			case !p.Trusted:
				cs.State, cs.Reason = v1.CodeRemoveFailed, v1.ReasonClockUntrusted
			case sm != nil && sm.Read && (!sm.Content.InUse || sm.Content.Code != o.Code):
				cs.State = v1.CodeRemoved
				delete(m.orphans, slot)
			default:
				cs.State = v1.CodeRemoveFailed
				if sm != nil && sm.Reason != "" {
					cs.Reason = sm.Reason
				}
			}
			if o.Ref.IsZero() {
				// Nobody's code is always reported as such: no stay, no emergency code, and this
				// reason, whatever kept it on the lock (v1.AccessSchedule).
				cs.Reason = v1.ReasonUnaccountedCode
			}
			res.Codes = append(res.Codes, cs)
		}
	}
	r.carryUnsent(&res, entityOf, now)
	slices.SortFunc(res.Locks, func(a, b v1.LockStatus) int { return cmp.Compare(a.LockID, b.LockID) })
	slices.SortFunc(res.Codes, func(a, b v1.CodeStatus) int {
		return cmp.Or(cmp.Compare(a.LockID, b.LockID), cmp.Compare(a.Slot, b.Slot),
			cmp.Compare(a.StayID, b.StayID), cmp.Compare(a.EmergencyUnitID, b.EmergencyUnitID),
			cmp.Compare(a.EmergencyPeriod, b.EmergencyPeriod))
	})
	return res
}

func keyOf(cs v1.CodeStatus) statusKey {
	return statusKey{cs.LockID, cs.Slot, Ref{StayID: cs.StayID, EmergencyUnitID: cs.EmergencyUnitID, EmergencyPeriod: cs.EmergencyPeriod}}
}

// carryUnsent records every removal in res that names a stay or an emergency code, as first read
// back gone, and adds to res each one recorded earlier that res no longer reports (its stay left
// the schedule), with the time it was read back gone. A removal is carried until a report with it
// is accepted, while its lock is still in the plan, and for at most maxUnsentAge. A code nobody
// accounts for is never carried: it names neither a stay nor a unit. Callers hold r.mu.
func (r *Reconciler) carryUnsent(res *Result, entityOf map[int64]string, now time.Time) {
	reported := map[statusKey]bool{}
	for _, cs := range res.Codes {
		k := keyOf(cs)
		reported[k] = true
		if _, ok := r.unsent[k]; !ok && cs.State == v1.CodeRemoved && !k.Ref.IsZero() {
			r.unsent[k] = cs
		}
	}
	for k, cs := range r.unsent {
		if _, ok := entityOf[k.LockID]; !ok || now.Sub(cs.ObservedAt) > maxUnsentAge {
			delete(r.unsent, k)
			continue
		}
		if !reported[k] {
			res.Codes = append(res.Codes, cs)
		}
	}
}

// Delivered tells the reconciler that a report carrying codes was accepted: the removals among
// them are no longer carried.
func (r *Reconciler) Delivered(codes []v1.CodeStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cs := range codes {
		delete(r.unsent, keyOf(cs))
	}
}

// Uncleared lists the locks in p whose owned slots are not all read back empty.
func (r *Reconciler) Uncleared(p Plan) []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []int64
	for _, lp := range p.Locks {
		m := r.locks[lp.Entity]
		ok := m != nil
		for _, sp := range lp.Slots {
			if !ok {
				break
			}
			sm := m.slots[sp.Slot]
			ok = sm != nil && sm.Read && !sm.Content.InUse
		}
		if !ok {
			out = append(out, lp.LockID)
		}
	}
	return out
}
