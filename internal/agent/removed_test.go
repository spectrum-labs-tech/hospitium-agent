// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"os"
	"testing"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/claim"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

// statusErr is what the HTTP client returns for a non-2xx answer, as far as the agent can tell.
type statusErr int

func (e statusErr) Error() string   { return "http status" }
func (e statusErr) HTTPStatus() int { return int(e) }

// The owner removes the hub: it stops at once, without touching its TVs from the cached desired
// state, and Run reports it. A 401 is not that: the hub carries on from its cache as before.
func TestRemovedHubStopsManagingItsTVs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		status      int
		wantRemoved bool
	}{
		{"removed", v1.StatusHubRemoved, true},
		{"unauthorized", 401, false},
		{"server error", 503, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.agent.Tick(context.Background()) // enrolled and working; caches the desired state
			h.tv.Calls = nil

			h.api.mu.Lock()
			h.api.pollErr = statusErr(c.status)
			h.api.mu.Unlock()
			h.now = h.now.Add(h.agent.Interval + 1)
			h.agent.Tick(context.Background())

			if h.agent.removed != c.wantRemoved {
				t.Fatalf("removed = %v, want %v", h.agent.removed, c.wantRemoved)
			}
			if c.wantRemoved && len(h.tv.Calls) != 0 {
				t.Fatalf("a removed hub touched its TV: %v", h.tv.Calls)
			}
			if !c.wantRemoved && len(h.tv.Calls) == 0 {
				t.Fatal("a hub that only lost contact stopped reconciling from its cache")
			}
			if c.wantRemoved {
				if err := h.agent.Run(context.Background()); !errors.Is(err, ErrRemoved) {
					t.Fatalf("Run: %v, want ErrRemoved", err)
				}
			}
		})
	}
}

// Forgetting clears the credential and the caches, and keeps who the hub is: the same claim code
// claims it again.
func TestForgetKeepsTheHubsIdentity(t *testing.T) {
	t.Parallel()
	dir := state.Dir(t.TempDir())
	code, err := claim.Code(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{state.CredentialsFile, desiredCacheFile, opLogFile, authGateFile} {
		if err := dir.Save(f, map[string]string{"k": "v"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := Forget(dir); err != nil {
		t.Fatal(err)
	}
	if err := Forget(dir); err != nil { // nothing left to forget is fine
		t.Fatalf("second Forget: %v", err)
	}
	left, err := os.ReadDir(string(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != claim.SecretFile {
		t.Fatalf("left behind: %v, want only %s", left, claim.SecretFile)
	}
	if again, _ := claim.Code(dir); again != code {
		t.Fatalf("claim code changed from %s to %s", code, again)
	}
}
