// SPDX-License-Identifier: Apache-2.0

// Package access is the hub's access service: a process separate from the TV agent, with its own
// state directory and credential, that keeps door-lock codes and heating and cooling in step with
// stays by driving a local home-automation system. It enforces the newest schedule it has stored,
// so it keeps working with no internet.
//
// Layout:
//
//   - schedule: the stored schedule (atomic file, refuses a lower version).
//   - clock: whether the hub may act on its clock (a pure decision over facts a Source gathers).
//   - locks: the lock planner (schedule, time, trust -> every owned slot's content) and the
//     reconciler that makes it so through a Driver, verifying every write.
//   - climate: the climate planner and reconciler over a Driver.
//   - sim: simulated locks and climate devices that misbehave the ways real ones do, for tests and
//     for `access --simulate`.
//   - hass: a Driver for both, over Home Assistant's WebSocket API.
//   - service: the loop (claim, pull, judge the clock, reconcile, queue events, report).
//
// Nothing here touches a TV, and the TV agent imports none of it (imports_test.go).
package access
