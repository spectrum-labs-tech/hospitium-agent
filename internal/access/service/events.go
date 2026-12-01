// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"slices"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
)

// EventsFile holds the events no accepted report has carried yet, and the stays whose first entry
// has been recorded (so it is reported once).
const EventsFile = "events.json"

// maxPendingEvents bounds the queue while the control plane is unreachable; the oldest go first.
const maxPendingEvents = 500

type eventsFile struct {
	Pending    []v1.AccessEvent `json:"pending"`
	FirstEntry []int64          `json:"first_entry"`
}

func (s *Service) loadEvents(ctx context.Context) eventsFile {
	var f eventsFile
	if _, err := s.Dir.Load(EventsFile, &f); err != nil {
		s.log().ErrorContext(ctx, "event queue unreadable; starting a new one", "err", err)
		return eventsFile{}
	}
	return f
}

func (s *Service) saveEvents(ctx context.Context, f eventsFile) {
	if err := s.Dir.Save(EventsFile, f); err != nil {
		s.log().ErrorContext(ctx, "couldn't record the event queue", "err", err)
	}
}

// collectEvents takes the keypad unlocks the lock driver heard since the last pass, turns each it
// can attribute (through the schedule, at the unlock's time) into an event, and queues it on disk
// before anything is sent. It returns the queue. A door opened by a code the schedule doesn't
// name in a slot the service owns, or by any other slot, is not reported.
//
// Whether a real lock tells which slot opened it is unverified on hardware (see the README).
func (s *Service) collectEvents(ctx context.Context, cur *v1.AccessSchedule) []v1.AccessEvent {
	f := s.loadEvents(ctx)
	src, ok := s.Locks.Driver.(locks.UnlockSource)
	if !ok || cur == nil || len(cur.Locks) == 0 {
		return f.Pending
	}
	var entities []string
	for _, l := range cur.Locks {
		if l.Entity != "" && !slices.Contains(entities, l.Entity) {
			entities = append(entities, l.Entity)
		}
	}
	unlocks, err := src.Unlocks(ctx, entities)
	if err != nil {
		s.log().WarnContext(ctx, "couldn't read keypad unlocks", "err", err)
	}
	changed := false
	for _, u := range unlocks {
		lockID, ref, ok := locks.Attribute(cur, u)
		if !ok {
			continue
		}
		ev := v1.AccessEvent{LockID: lockID, At: u.At.UTC()}
		switch {
		case ref.StayID != 0:
			if slices.Contains(f.FirstEntry, ref.StayID) {
				continue
			}
			f.FirstEntry = append(f.FirstEntry, ref.StayID)
			// One per stay, so its ID is the stay's: a resend after a lost acknowledgement or a
			// lost queue deduplicates on the control plane.
			ev.Kind, ev.StayID = v1.AccessEventFirstEntry, ref.StayID
			ev.ID = fmt.Sprintf("%s-%d", ev.Kind, ref.StayID)
		default:
			ev.Kind, ev.UnitID = v1.AccessEventEmergencyUsed, ref.EmergencyUnitID
			ev.ID = fmt.Sprintf("%s-%d-%d-%d", ev.Kind, lockID, u.Slot, u.At.UnixNano())
		}
		if slices.ContainsFunc(f.Pending, func(p v1.AccessEvent) bool { return p.ID == ev.ID }) {
			continue
		}
		s.log().InfoContext(ctx, "access event", "kind", ev.Kind, "lock_id", ev.LockID, "slot", u.Slot,
			"stay_id", ev.StayID, "unit_id", ev.UnitID)
		f.Pending = append(f.Pending, ev)
		changed = true
	}
	if n := len(f.Pending) - maxPendingEvents; n > 0 {
		s.log().WarnContext(ctx, "event queue full; dropping the oldest", "dropped", n)
		f.Pending = slices.Delete(f.Pending, 0, n)
	}
	// Only stays still in the schedule need remembering; one leaves it after its access ends.
	kept := slices.DeleteFunc(slices.Clone(f.FirstEntry), func(id int64) bool {
		return !slices.ContainsFunc(cur.Stays, func(st v1.AccessStay) bool { return st.StayID == id })
	})
	if len(kept) != len(f.FirstEntry) {
		f.FirstEntry, changed = kept, true
	}
	if changed {
		s.saveEvents(ctx, f)
	}
	return f.Pending
}

// eventsAccepted drops the events a report the control plane accepted carried.
func (s *Service) eventsAccepted(ctx context.Context, sent []v1.AccessEvent) {
	if len(sent) == 0 {
		return
	}
	f := s.loadEvents(ctx)
	f.Pending = slices.DeleteFunc(f.Pending, func(p v1.AccessEvent) bool {
		return slices.ContainsFunc(sent, func(e v1.AccessEvent) bool { return e.ID == p.ID })
	})
	s.saveEvents(ctx, f)
}
