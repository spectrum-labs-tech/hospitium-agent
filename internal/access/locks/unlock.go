// SPDX-License-Identifier: Apache-2.0

package locks

import (
	"context"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// Unlock is a door opened at its keypad, with the user-code slot whose code opened it.
type Unlock struct {
	Entity string
	Slot   int
	At     time.Time
}

// UnlockSource is a Driver that can tell which slot opened a door. It is optional: without it
// the service reports no events.
type UnlockSource interface {
	// Unlocks returns the keypad unlocks seen on the given lock entities since the last call.
	// Unlocks that happened while the driver couldn't hear them are lost, not queued.
	Unlocks(ctx context.Context, entities []string) ([]Unlock, error)
}

// Attribute says whose code opened the door: the code the schedule had in that slot at the
// unlock's time. ok is false for a slot the service doesn't own, or one that held no code the
// schedule names then (such unlocks are never reported).
func Attribute(s *v1.AccessSchedule, u Unlock) (lockID int64, ref Ref, ok bool) {
	for _, lp := range PlanLocks(s, u.At, true).Locks {
		if lp.Entity != u.Entity {
			continue
		}
		for _, sp := range lp.Slots {
			if sp.Slot == u.Slot && sp.Want == Code && !sp.Ref.IsZero() {
				return lp.LockID, sp.Ref, true
			}
		}
	}
	return 0, Ref{}, false
}
