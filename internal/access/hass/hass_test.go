// SPDX-License-Identifier: Apache-2.0

package hass

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
)

const token = "test-token-not-a-secret"

// fakeHA speaks enough of Home Assistant's WebSocket API for the driver: auth, get_config,
// get_states and the service calls the driver makes. Its lock keeps a cache that a write updates
// optimistically and only a User Code CC get refreshes, like Z-Wave JS.
type fakeHA struct {
	mu        sync.Mutex
	unit      string
	slots     map[int]string // what the lock holds
	cache     map[int]string // what get_lock_usercode answers
	ignore    bool           // the lock drops writes
	lockState string
	climate   map[string]any // attributes of climate.head
	hvac      string
	calls     []string
	conns     int
	dropNext  bool             // close the connection instead of answering the next command
	battery   string           // state of sensor.front_battery
	subID     any              // the zwave_js_notification subscription's id, once subscribed
	events    []map[string]any // sent to the subscription after the next answer
}

func newFakeHA() *fakeHA {
	return &fakeHA{unit: "°C", slots: map[int]string{}, cache: map[int]string{}, lockState: "locked", battery: "57",
		hvac: "off", climate: map[string]any{"temperature": 20.0, "current_temperature": 19.5}}
}

func (f *fakeHA) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/websocket" {
			http.NotFound(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		f.mu.Lock()
		f.conns++
		f.mu.Unlock()
		_ = wsjson.Write(ctx, c, map[string]string{"type": "auth_required", "ha_version": "2026.11.0"})
		var auth map[string]string
		if wsjson.Read(ctx, c, &auth) != nil {
			return
		}
		if auth["type"] != "auth" || auth["access_token"] != token {
			_ = wsjson.Write(ctx, c, map[string]string{"type": "auth_invalid", "message": "Invalid access token"})
			return
		}
		_ = wsjson.Write(ctx, c, map[string]string{"type": "auth_ok", "ha_version": "2026.11.0"})
		for {
			var m map[string]any
			if wsjson.Read(ctx, c, &m) != nil {
				return
			}
			f.mu.Lock()
			if f.dropNext {
				f.dropNext = false
				f.mu.Unlock()
				return
			}
			res, herr := f.handle(m)
			var events []map[string]any
			if f.subID != nil {
				events, f.events = f.events, nil
			}
			sub := f.subID
			f.mu.Unlock()
			out := map[string]any{"id": m["id"], "type": "result", "success": herr == nil}
			if herr != nil {
				out["error"] = herr
			} else {
				out["result"] = res
			}
			if wsjson.Write(ctx, c, out) != nil {
				return
			}
			for _, ev := range events {
				if wsjson.Write(ctx, c, map[string]any{"id": sub, "type": "event", "event": ev}) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeHA) handle(m map[string]any) (any, *Error) {
	switch m["type"] {
	case "get_config":
		return map[string]any{"unit_system": map[string]any{"temperature": f.unit}}, nil
	case "get_states":
		return []any{
			map[string]any{"entity_id": "lock.front", "state": f.lockState, "attributes": map[string]any{"battery_level": 80.0}},
			map[string]any{"entity_id": "climate.head", "state": f.hvac, "attributes": f.climate},
			map[string]any{"entity_id": "sensor.front_battery", "state": f.battery, "attributes": map[string]any{"unit_of_measurement": "%"}},
		}, nil
	case "subscribe_events":
		if m["event_type"] != "zwave_js_notification" {
			return nil, &Error{Code: "invalid", Message: "unexpected subscription"}
		}
		f.subID = m["id"]
		return nil, nil
	case "config/entity_registry/get":
		switch m["entity_id"] {
		case "lock.front":
			return map[string]any{"entity_id": "lock.front", "device_id": "dev-front"}, nil
		case "lock.back":
			return map[string]any{"entity_id": "lock.back", "device_id": "dev-back"}, nil
		}
		return nil, &Error{Code: "not_found", Message: "Entity not found"}
	case "call_service":
		d, _ := m["service_data"].(map[string]any)
		svc := m["domain"].(string) + "." + m["service"].(string)
		f.calls = append(f.calls, svc)
		slot := 0
		if v, ok := d["code_slot"].(float64); ok {
			slot = int(v)
		}
		switch svc {
		case "zwave_js.set_lock_usercode":
			code := d["usercode"].(string)
			if code == "" {
				delete(f.slots, slot) // what an empty code could do to a real lock
			}
			f.cache[slot] = code
			if !f.ignore {
				f.slots[slot] = code
			}
			return map[string]any{"context": map[string]any{}}, nil
		case "zwave_js.clear_lock_usercode":
			delete(f.cache, slot)
			if !f.ignore {
				delete(f.slots, slot)
			}
			return map[string]any{"context": map[string]any{}}, nil
		case "zwave_js.invoke_cc_api":
			if d["command_class"].(float64) != 99 || d["method_name"] != "get" {
				return nil, &Error{Code: "invalid", Message: "unexpected cc call"}
			}
			s := int(d["parameters"].([]any)[0].(float64))
			if code, ok := f.slots[s]; ok {
				f.cache[s] = code
			} else {
				delete(f.cache, s)
			}
			return map[string]any{"context": map[string]any{}}, nil
		case "zwave_js.get_lock_usercode":
			if m["return_response"] != true {
				return nil, &Error{Code: "invalid", Message: "needs return_response"}
			}
			code, ok := f.cache[slot]
			return map[string]any{"context": map[string]any{}, "response": map[string]any{
				d["entity_id"].(string): map[string]any{"code_slot": slot, "usercode": code, "in_use": ok},
			}}, nil
		case "climate.set_hvac_mode":
			f.hvac = d["hvac_mode"].(string)
			return map[string]any{"context": map[string]any{}}, nil
		case "climate.set_temperature":
			f.climate["temperature"] = d["temperature"]
			return map[string]any{"context": map[string]any{}}, nil
		}
		return nil, &Error{Code: "service_not_found", Message: svc}
	}
	return nil, &Error{Code: "unknown_command", Message: "unknown command"}
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/websocket"
}

func TestAuthRefusedNeverShowsTheToken(t *testing.T) {
	t.Parallel()
	srv := newFakeHA().serve(t)
	secret := "wrong-token-must-not-leak"
	c := &Client{URL: wsURL(srv), Token: secret}
	defer c.Close()
	_, err := c.Status(context.Background(), "lock.front", "")
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("the token appears in an error")
	}
}

// The lock reconciler, over this driver, against the fake: a store is confirmed only after the
// slot is refreshed from the lock, and a lock that drops writes is caught even though Home
// Assistant's cache shows the code.
func TestLockReconcileOverWebSocket(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		ignore bool
		want   string
	}{
		{"stored and confirmed", false, v1.CodeConfirmed},
		{"lock drops the write; the cache would lie", true, v1.CodeFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ha := newFakeHA()
			ha.ignore = c.ignore
			srv := ha.serve(t)
			cl := &Client{URL: wsURL(srv), Token: token}
			defer cl.Close()
			now := time.Date(2027, 1, 8, 12, 0, 0, 0, time.UTC)
			s := &v1.AccessSchedule{
				Locks: []v1.AccessLock{{LockID: 1, Entity: "lock.front", UnitIDs: []int64{1}, CodeLength: 6, StaySlotFirst: 11, StaySlotLast: 12}},
				Stays: []v1.AccessStay{{StayID: 5, UnitIDs: []int64{1}, AccessFrom: now.Add(-time.Hour), AccessUntil: now.Add(time.Hour),
					Code: "482913", Slots: []v1.StaySlot{{LockID: 1, Slot: 11}}}},
			}
			r := &locks.Reconciler{Driver: cl, VerifyReads: 2, Attempts: 1, CommandTimeout: 5 * time.Second}
			res := r.Pass(context.Background(), locks.PlanLocks(s, now, true), now)
			var got string
			for _, cs := range res.Codes {
				if cs.StayID == 5 {
					got = cs.State
				}
			}
			if got != c.want {
				t.Fatalf("state %s, want %s", got, c.want)
			}
			if len(res.Locks) != 1 || !res.Locks[0].Reachable || res.Locks[0].BatteryPercent == nil || *res.Locks[0].BatteryPercent != 80 {
				t.Fatalf("lock status %+v", res.Locks)
			}
			ha.mu.Lock()
			defer ha.mu.Unlock()
			for _, call := range ha.calls {
				if !strings.HasPrefix(call, "zwave_js.") {
					t.Fatalf("unexpected call %s", call)
				}
			}
		})
	}
}

func TestClimateConvertsFahrenheit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		unit     string
		reported float64
		wantC    float64
		setC     float64
		wantSent float64
	}{
		{"°C", 21.5, 21.5, 22, 22},
		{"°F", 69.8, 21, 24, 75.2},
	}
	for _, c := range cases {
		t.Run(c.unit, func(t *testing.T) {
			t.Parallel()
			ha := newFakeHA()
			ha.unit = c.unit
			ha.climate["temperature"] = c.reported
			srv := ha.serve(t)
			cl := Climate{&Client{URL: wsURL(srv), Token: token}}
			defer cl.Close()
			st, err := cl.Read(context.Background(), "climate.head")
			if err != nil || !st.Reachable || st.TargetC == nil || math.Abs(*st.TargetC-c.wantC) > 0.01 {
				t.Fatalf("read %+v %v", st, err)
			}
			if err := cl.SetTarget(context.Background(), "climate.head", c.setC); err != nil {
				t.Fatal(err)
			}
			if err := cl.SetMode(context.Background(), "climate.head", "heat"); err != nil {
				t.Fatal(err)
			}
			ha.mu.Lock()
			sent := ha.climate["temperature"].(float64)
			mode := ha.hvac
			ha.mu.Unlock()
			if math.Abs(sent-c.wantSent) > 0.01 || mode != "heat" {
				t.Fatalf("sent %v mode %s, want %v heat", sent, mode, c.wantSent)
			}
		})
	}
}

func TestUnavailableEntitiesAreUnreachable(t *testing.T) {
	t.Parallel()
	ha := newFakeHA()
	ha.lockState = "unavailable"
	ha.hvac = "unavailable"
	srv := ha.serve(t)
	cl := &Client{URL: wsURL(srv), Token: token}
	defer cl.Close()
	if info, err := cl.Status(context.Background(), "lock.front", ""); err != nil || info.Reachable {
		t.Fatalf("lock: %+v %v", info, err)
	}
	if info, err := cl.Status(context.Background(), "lock.missing", ""); err != nil || info.Reachable {
		t.Fatalf("missing lock: %+v %v", info, err)
	}
	var d climate.Driver = Climate{cl}
	if st, err := d.Read(context.Background(), "climate.head"); err != nil || st.Reachable {
		t.Fatalf("climate: %+v %v", st, err)
	}
}

func TestReconnectsAfterTheConnectionDrops(t *testing.T) {
	t.Parallel()
	ha := newFakeHA()
	srv := ha.serve(t)
	cl := &Client{URL: wsURL(srv), Token: token}
	defer cl.Close()
	ctx := context.Background()
	if _, err := cl.Status(ctx, "lock.front", ""); err != nil {
		t.Fatal(err)
	}
	ha.mu.Lock()
	ha.dropNext = true
	ha.mu.Unlock()
	if _, err := cl.Status(ctx, "lock.front", ""); err == nil {
		t.Fatal("a dropped connection must fail the call in flight")
	}
	if _, err := cl.Status(ctx, "lock.front", ""); err != nil {
		t.Fatalf("no reconnect: %v", err)
	}
	ha.mu.Lock()
	defer ha.mu.Unlock()
	if ha.conns != 2 {
		t.Fatalf("%d connections, want 2", ha.conns)
	}
}

func TestServiceErrorIsReturned(t *testing.T) {
	t.Parallel()
	srv := newFakeHA().serve(t)
	cl := &Client{URL: wsURL(srv), Token: token}
	defer cl.Close()
	_, err := cl.CallService(context.Background(), "nope", "nothing", map[string]any{}, false)
	var he *Error
	if !errors.As(err, &he) || he.Code != "service_not_found" {
		t.Fatalf("err = %v", err)
	}
}

func TestParseUsercode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		want    locks.Slot
		wantErr bool
	}{
		{"keyed by entity, in use", `{"lock.front":{"code_slot":11,"usercode":"482913","in_use":true}}`, locks.Slot{InUse: true, Code: "482913"}, false},
		{"keyed, empty", `{"lock.front":{"code_slot":11,"usercode":"","in_use":false}}`, locks.Slot{}, false},
		{"bare object", `{"code_slot":11,"usercode":"482913","in_use":true}`, locks.Slot{InUse: true, Code: "482913"}, false},
		{"no in_use: a code means in use", `{"usercode":"135790"}`, locks.Slot{InUse: true, Code: "135790"}, false},
		{"masked code can't verify", `{"usercode":"******","in_use":true}`, locks.Slot{}, true},
		{"nothing useful", `{"lock.front":{"code_slot":11}}`, locks.Slot{}, true},
		{"not an object", `[1,2]`, locks.Slot{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseUsercode(json.RawMessage(c.raw), "lock.front")
			if (err != nil) != c.wantErr || got != c.want {
				t.Fatalf("got %+v %v, want %+v err=%v", got, err, c.want, c.wantErr)
			}
		})
	}
}

func TestBatteryFromTheLockOrItsOwnEntity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		entity  string
		battery string
		want    *int
	}{
		{"on the lock", "", "57", intp(80)},
		{"a separate sensor", "sensor.front_battery", "57", intp(57)},
		{"a separate sensor with a fraction", "sensor.front_battery", "56.6", intp(57)},
		{"a sensor that is unavailable", "sensor.front_battery", "unavailable", nil},
		{"a sensor Home Assistant doesn't have", "sensor.missing", "57", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ha := newFakeHA()
			ha.battery = c.battery
			cl := &Client{URL: wsURL(ha.serve(t)), Token: token}
			defer cl.Close()
			info, err := cl.Status(context.Background(), "lock.front", c.entity)
			if err != nil || !info.Reachable {
				t.Fatalf("status %+v %v", info, err)
			}
			if (info.BatteryPercent == nil) != (c.want == nil) || (c.want != nil && *info.BatteryPercent != *c.want) {
				t.Fatalf("battery %v, want %v", derefInt(info.BatteryPercent), derefInt(c.want))
			}
		})
	}
}

func intp(v int) *int { return &v }

func derefInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestEmptyCodeNeverReachesHomeAssistant(t *testing.T) {
	t.Parallel()
	ha := newFakeHA()
	ha.slots[11], ha.cache[11] = "482913", "482913"
	cl := &Client{URL: wsURL(ha.serve(t)), Token: token}
	defer cl.Close()
	if err := cl.SetCode(context.Background(), "lock.front", 11, ""); !errors.Is(err, ErrEmptyCode) {
		t.Fatalf("err = %v, want ErrEmptyCode", err)
	}
	ha.mu.Lock()
	defer ha.mu.Unlock()
	if len(ha.calls) != 0 || ha.slots[11] != "482913" {
		t.Fatalf("calls %v, slot 11 %q", ha.calls, ha.slots[11])
	}
}

func notification(device string, event int, label string, params map[string]any) map[string]any {
	return map[string]any{
		"event_type": "zwave_js_notification", "time_fired": "2027-01-08T19:04:05.123456+00:00", "origin": "LOCAL",
		"data": map[string]any{"domain": "zwave_js", "node_id": 7, "device_id": device, "command_class": 113.0,
			"command_class_name": "Notification", "label": "Access Control", "type": 6.0, "event": float64(event),
			"event_label": label, "parameters": params},
	}
}

// Keypad unlocks come from zwave_js_notification events, mapped to the lock entity through the
// entity registry. Everything else on the bus is ignored. (The event's shape follows Home
// Assistant's documentation; no real lock has been seen sending it.)
func TestKeypadUnlocksFromNotifications(t *testing.T) {
	t.Parallel()
	ha := newFakeHA()
	ha.events = []map[string]any{
		notification("dev-front", 6, "Keypad unlock operation", map[string]any{"userId": 12.0}),
		notification("dev-front", 5, "Keypad lock operation", map[string]any{"userId": 12.0}),
		notification("dev-front", 6, "Keypad unlock operation", map[string]any{}), // no slot named
		notification("dev-back", 6, "Keypad unlock operation", map[string]any{"userId": 3.0}),
		notification("dev-other", 6, "Keypad unlock operation", map[string]any{"userId": 4.0}),
		{"event_type": "state_changed", "data": map[string]any{}},
	}
	cl := &Client{URL: wsURL(ha.serve(t)), Token: token}
	defer cl.Close()
	ctx := context.Background()
	var got []locks.Unlock
	deadline := time.Now().Add(5 * time.Second)
	for len(got) < 2 && time.Now().Before(deadline) {
		u, err := cl.Unlocks(ctx, []string{"lock.front", "lock.back", "lock.gone"})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, u...)
		if len(got) < 2 {
			// Another command lets the fake send what it holds; events arrive after its answer.
			if _, err := cl.States(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	at := time.Date(2027, 1, 8, 19, 4, 5, 123456000, time.UTC)
	want := []locks.Unlock{{Entity: "lock.front", Slot: 12, At: at}, {Entity: "lock.back", Slot: 3, At: at}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Entity != want[i].Entity || got[i].Slot != want[i].Slot || !got[i].At.Equal(want[i].At) {
			t.Fatalf("unlock %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// Taken once: the next call has nothing.
	if u, err := cl.Unlocks(ctx, []string{"lock.front"}); err != nil || len(u) != 0 {
		t.Fatalf("again: %+v %v", u, err)
	}
	// After a reconnect it subscribes again.
	ha.mu.Lock()
	ha.dropNext, ha.subID = true, nil
	ha.mu.Unlock()
	_, _ = cl.States(ctx) // dropped
	if _, err := cl.Unlocks(ctx, []string{"lock.front"}); err != nil {
		t.Fatal(err)
	}
	ha.mu.Lock()
	defer ha.mu.Unlock()
	if ha.subID == nil {
		t.Fatal("did not subscribe again after reconnecting")
	}
}
