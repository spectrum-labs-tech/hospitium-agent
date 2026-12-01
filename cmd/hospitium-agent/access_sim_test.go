// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/service"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

// The access subcommand with --simulate runs the whole service against simulated devices: from
// a stored credential it pulls the schedule, stores the stay's code on a simulated lock, reads it
// back and reports it confirmed. This is what a control plane's end-to-end demo runs.
func TestAccessSimulateEndToEnd(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	sched := v1.AccessSchedule{
		ControllerID: 4, Version: 1, ServerTime: now,
		Units: []v1.AccessUnit{{UnitID: 1}},
		Locks: []v1.AccessLock{{LockID: 10, Entity: "lock.front", UnitIDs: []int64{1}, CodeLength: 6,
			StaySlotFirst: 11, StaySlotLast: 12}},
		Stays: []v1.AccessStay{{StayID: 100, UnitIDs: []int64{1}, CheckIn: now, CheckOut: now.Add(48 * time.Hour),
			AccessFrom: now.Add(-time.Hour), AccessUntil: now.Add(48 * time.Hour), Code: "482913",
			Slots: []v1.StaySlot{{LockID: 10, Slot: 11}}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var mu sync.Mutex
	var got *v1.AccessReport
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer hsa_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case v1.PathAccessSchedule:
			_ = json.NewEncoder(w).Encode(v1.AccessScheduleResponse{PollIntervalSeconds: 60, ServerTime: time.Now().UTC(), Schedule: &sched})
		case v1.PathAccessReport:
			var rep v1.AccessReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			mu.Lock()
			got = &rep
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			cancel()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := state.Dir(dir).Save(service.CredentialsFile, service.Credentials{ServerURL: srv.URL, ControllerID: 4,
		PropertyID: 1, AccessToken: "hsa_test"}); err != nil {
		t.Fatal(err)
	}
	err := access(ctx, []string{"--simulate", "--state-dir", dir, "--claim-secret-file", dir + "/none"})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got == nil {
		t.Fatal("no report was sent")
	}
	if !got.ClockTrusted || got.ScheduleVersion != 1 || len(got.Codes) == 0 {
		t.Fatalf("report %+v", got)
	}
	for _, c := range got.Codes {
		if c.StayID == 100 && (c.State != v1.CodeConfirmed || c.Slot != 11) {
			t.Fatalf("stay 100: %+v, want confirmed in slot 11", c)
		}
	}
}
