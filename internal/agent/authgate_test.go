// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"testing"
	"time"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// calls counts the simulated TV's calls by name.
func (h *harness) calls(name string) int {
	n := 0
	for _, c := range h.tv.Calls {
		if c == name {
			n++
		}
	}
	return n
}

// serve sets what the control plane answers: its clock, and the TV's approval window (zero: none).
func (h *harness) serve(window time.Duration) {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	h.api.desired.ServerTime = h.now
	h.api.desired.Devices[0].AuthorizeUntil = nil
	if window != 0 {
		until := h.now.Add(window)
		h.api.desired.Devices[0].AuthorizeUntil = &until
	}
}

// tickAfter moves the clock on and runs one pass.
func (h *harness) tickAfter(d time.Duration, window time.Duration) {
	h.now = h.now.Add(d)
	h.serve(window)
	h.agent.Tick(context.Background())
}

func (h *harness) lastStatus() v1.DeviceStatus {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return h.api.statuses[len(h.api.statuses)-1].Devices[0]
}

// The rule this file exists for: a TV that has forgotten the hub is asked once, then left alone for
// as long as nobody says they're there to answer, however long that is and across a hub restart.
func TestRefusedTVIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tv.Authorized = false

	h.tickAfter(0, 0)
	if h.calls("connect") != 1 || h.calls("disconnect") != 1 {
		t.Fatalf("first pass: %d connects, %d disconnects; want one of each (ask once, take the prompt down)", h.calls("connect"), h.calls("disconnect"))
	}
	st := h.lastStatus()
	if !st.Reachable || st.Authorized {
		t.Fatalf("reported %+v, want reachable and unauthorized", st)
	}

	for range 20 { // well past every backoff
		h.tickAfter(time.Hour, 0)
	}
	h.agent = h.newAgent() // the hub restarts
	h.tickAfter(time.Hour, 0)
	if h.calls("connect") != 1 {
		t.Fatalf("%d connects to a TV that refused the hub; want 1", h.calls("connect"))
	}
	if st := h.lastStatus(); !st.Reachable || st.Authorized {
		t.Fatalf("still reported as %+v, want reachable and unauthorized", st)
	}
}

// With someone at the TV, the hub keeps asking on every pass and holds the prompt up; once it's
// accepted, the TV is managed again and later passes behave normally.
func TestApprovalWindowLetsTheHubAsk(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tv.Authorized = false
	h.tickAfter(0, 0)

	// "Fix this TV": a 10-minute window. Passes 30 seconds apart all try, backoff or not.
	h.tickAfter(30*time.Second, 10*time.Minute)
	h.tickAfter(30*time.Second, 9*time.Minute+30*time.Second)
	if h.calls("connect") != 3 {
		t.Fatalf("%d connects with the window open, want 3 (one per pass)", h.calls("connect"))
	}
	if h.calls("disconnect") != 1 {
		t.Fatalf("%d disconnects; the prompt must stay up while the window is open", h.calls("disconnect"))
	}

	h.tv.Authorized = true // the person presses Allow
	h.tickAfter(30*time.Second, 9*time.Minute)
	if st := h.lastStatus(); !st.Authorized || !st.Compliant {
		t.Fatalf("after Allow: %+v, want authorized and compliant", st)
	}
	// The window ends; the TV stays managed.
	h.tickAfter(time.Hour, 0)
	if st := h.lastStatus(); !st.Authorized {
		t.Fatalf("after the window: %+v", st)
	}
}

func TestWindowClosingUnansweredTakesThePromptDown(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tv.Authorized = false
	h.tickAfter(0, 10*time.Minute) // asked with the window open: the connection is held
	if h.calls("disconnect") != 0 {
		t.Fatalf("disconnected with the window open")
	}
	h.tickAfter(11*time.Minute, 0)
	h.tickAfter(time.Hour, 0)
	if h.calls("connect") != 1 || h.calls("disconnect") != 1 {
		t.Fatalf("%d connects, %d disconnects; want 1 and 1 (dropped once when the window closed)", h.calls("connect"), h.calls("disconnect"))
	}
}

// A window in a cached desired state proves nothing: the control plane's clock in it is stale.
func TestCachedWindowDoesNotCount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tv.Authorized = false
	h.tickAfter(0, 10*time.Minute) // caches a desired state whose window is open
	h.api.mu.Lock()
	h.api.pollErr = context.DeadlineExceeded // the control plane is unreachable from here on
	h.api.mu.Unlock()
	for range 5 {
		h.now = h.now.Add(time.Hour)
		h.agent.Tick(context.Background())
	}
	if h.calls("connect") != 1 {
		t.Fatalf("%d connects from a cached window, want 1", h.calls("connect"))
	}
}

// Operations go through the same gate: a cleanup for a TV that refused the hub fails without
// touching it, and says so.
func TestOperationDoesNotAskEither(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tv.Authorized = false
	h.tickAfter(0, 0)

	h.api.mu.Lock()
	h.api.desired.Operations = []v1.Operation{{ID: "op-1", DeviceID: 7, Type: v1.OpReboot, Attempt: 1}}
	h.api.mu.Unlock()
	h.tickAfter(time.Hour, 0)
	if h.calls("connect") != 1 || h.calls("reboot") != 0 {
		t.Fatalf("an operation reached a TV that refused the hub: %v", h.tv.Calls)
	}
	h.api.mu.Lock()
	res := h.api.opResults["op-1"]
	h.api.mu.Unlock()
	if len(res) == 0 || res[len(res)-1].Status != v1.OpStatusFailed {
		t.Fatalf("operation result: %+v, want failed", res)
	}
}

// A TV that was only unreachable (off, rebooting) is retried as before: that shows nothing.
func TestUnreachableTVIsStillRetried(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tv.Reachable = false
	h.tickAfter(0, 0)
	h.tickAfter(time.Hour, 0)
	h.tickAfter(time.Hour, 0)
	if h.calls("connect") != 3 || h.calls("disconnect") != 0 {
		t.Fatalf("%d connects, %d disconnects to an unreachable TV; want 3 and 0", h.calls("connect"), h.calls("disconnect"))
	}
}
