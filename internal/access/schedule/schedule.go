// SPDX-License-Identifier: Apache-2.0

// Package schedule keeps the access service's newest schedule on disk. The service enforces what
// is stored here, with or without the control plane, and never goes back to an older version.
package schedule

import (
	"errors"
	"fmt"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

// File is the schedule's name in the access state directory (mode 0600, like every state file).
const File = "schedule.json"

// ErrOlder: the offered schedule's version is below the stored one. It is refused.
var ErrOlder = errors.New("schedule is older than the one stored")

// ErrWrongController: the schedule names a different controller than the service's credential.
var ErrWrongController = errors.New("schedule is for another controller")

// Store is the schedule file in one state directory.
type Store struct {
	Dir state.Dir
}

type file struct {
	Schedule v1.AccessSchedule `json:"schedule"`
}

// Load returns the stored schedule, or (nil, nil) when there is none.
func (s Store) Load() (*v1.AccessSchedule, error) {
	var f file
	ok, err := s.Dir.Load(File, &f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", File, err)
	}
	if !ok {
		return nil, nil
	}
	return &f.Schedule, nil
}

// Version is the stored schedule's version, 0 when there is none.
func (s Store) Version() (int64, error) {
	cur, err := s.Load()
	if err != nil || cur == nil {
		return 0, err
	}
	return cur.Version, nil
}

// Save stores next unless it is older than the stored schedule (ErrOlder) or names another
// controller than controllerID (ErrWrongController; 0 skips that check). The same version again
// is accepted and not rewritten. It returns the schedule now in force.
func (s Store) Save(next v1.AccessSchedule, controllerID int64) (*v1.AccessSchedule, error) {
	if controllerID != 0 && next.ControllerID != controllerID {
		return nil, fmt.Errorf("%w: got %d, credential is %d", ErrWrongController, next.ControllerID, controllerID)
	}
	cur, err := s.Load()
	if err != nil {
		return nil, err
	}
	if cur != nil {
		switch {
		case next.Version < cur.Version:
			return cur, fmt.Errorf("%w: offered %d, holding %d", ErrOlder, next.Version, cur.Version)
		case next.Version == cur.Version:
			return cur, nil
		}
	}
	if err := s.Dir.Save(File, file{Schedule: next}); err != nil {
		return cur, fmt.Errorf("write %s: %w", File, err)
	}
	return &next, nil
}

// Forget removes the stored schedule (the hub was removed from its organization).
func (s Store) Forget() error { return s.Dir.Remove(File) }
