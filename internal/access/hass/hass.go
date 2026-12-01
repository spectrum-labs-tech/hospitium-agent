// SPDX-License-Identifier: Apache-2.0

// Package hass drives door locks and climate devices through a local Home Assistant, over its
// WebSocket API (/api/websocket). It implements locks.Driver and climate.Driver.
//
// What it relies on, none of it verified against a real Home Assistant or lock yet:
//   - Lock codes go through Z-Wave JS's slot actions: zwave_js.set_lock_usercode and
//     zwave_js.clear_lock_usercode return when the command is sent, not when it took, and raise no
//     error when the lock refuses a code.
//   - zwave_js.get_lock_usercode (called with return_response) reads Home Assistant's cached value,
//     so Refresh first asks the lock itself through zwave_js.invoke_cc_api: the User Code command
//     class (99), method "get", for the one slot.
//   - Temperatures are in Home Assistant's configured unit (get_config's
//     unit_system.temperature); they cross this package's interface in Celsius.
//
// The access token is sent once, in the auth message, and never logged or put in an error.
package hass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/climate"
	"github.com/spectrum-labs-tech/hospitium-agent/internal/access/locks"
)

// ErrAuth: Home Assistant refused the token.
var ErrAuth = errors.New("home assistant refused the access token")

// ErrMasked: Home Assistant returned a masked code, which can't verify anything.
var ErrMasked = errors.New("home assistant returned a masked user code")

// Error is an error Home Assistant answered with.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return "home assistant: " + e.Code + ": " + e.Message }

// Client is one connection to Home Assistant, made on first use and again after it drops. It is
// safe for concurrent use.
type Client struct {
	URL   string // ws://homeassistant.local:8123/api/websocket
	Token string
	Log   *slog.Logger

	mu      sync.Mutex
	conn    *websocket.Conn
	cancel  context.CancelFunc
	nextID  int64
	pending map[int64]chan reply
	unit    string // "°C" or "°F", per connection
}

type reply struct {
	msg message
	err error
}

type message struct {
	ID      int64           `json:"id,omitempty"`
	Type    string          `json:"type"`
	Success *bool           `json:"success,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
	Version string          `json:"ha_version,omitempty"`
	Message string          `json:"message,omitempty"`
}

// Close drops the connection.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked(errors.New("closed"))
}

func (c *Client) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

// dropLocked closes the connection and fails every call waiting on it.
func (c *Client) dropLocked(err error) {
	if c.conn == nil {
		return
	}
	c.cancel()
	_ = c.conn.CloseNow()
	c.conn = nil
	for id, ch := range c.pending {
		ch <- reply{err: err}
		delete(c.pending, id)
	}
	c.unit = ""
}

// connectLocked dials and authenticates. The connection outlives ctx (it serves later calls),
// so its reader runs on a context detached from ctx's cancellation and ended by Close.
func (c *Client) connectLocked(ctx context.Context) error {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(dctx, c.URL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("connect to home assistant: %w", err)
	}
	conn.SetReadLimit(64 << 20) // get_states on a large installation is megabytes
	var hello message
	if err := wsjson.Read(dctx, conn, &hello); err != nil || hello.Type != "auth_required" {
		_ = conn.CloseNow()
		return fmt.Errorf("home assistant: expected auth_required, got %q: %w", hello.Type, err)
	}
	if err := wsjson.Write(dctx, conn, map[string]string{"type": "auth", "access_token": c.Token}); err != nil {
		_ = conn.CloseNow()
		return fmt.Errorf("home assistant auth: %w", err)
	}
	var res message
	if err := wsjson.Read(dctx, conn, &res); err != nil {
		_ = conn.CloseNow()
		return fmt.Errorf("home assistant auth: %w", err)
	}
	if res.Type != "auth_ok" {
		_ = conn.CloseNow()
		return ErrAuth
	}
	rctx, rcancel := context.WithCancel(context.WithoutCancel(ctx))
	c.conn, c.cancel, c.pending = conn, rcancel, map[int64]chan reply{}
	go c.readLoop(rctx, conn)
	c.log().InfoContext(ctx, "connected to home assistant", "ha_version", res.Version)
	return nil
}

func (c *Client) readLoop(ctx context.Context, conn *websocket.Conn) {
	for {
		var m message
		err := wsjson.Read(ctx, conn, &m)
		c.mu.Lock()
		if err != nil {
			if c.conn == conn {
				c.log().WarnContext(ctx, "home assistant connection lost", "err", err)
				c.dropLocked(fmt.Errorf("home assistant connection lost: %w", err))
			}
			c.mu.Unlock()
			return
		}
		if ch, ok := c.pending[m.ID]; ok && m.Type == "result" {
			delete(c.pending, m.ID)
			ch <- reply{msg: m}
		}
		c.mu.Unlock()
	}
}

// call sends one command and waits for its result.
func (c *Client) call(ctx context.Context, cmd map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	if c.conn == nil {
		if err := c.connectLocked(ctx); err != nil {
			c.mu.Unlock()
			return nil, err
		}
	}
	c.nextID++
	id := c.nextID
	cmd["id"] = id
	ch := make(chan reply, 1)
	c.pending[id] = ch
	conn := c.conn
	c.mu.Unlock()

	if err := wsjson.Write(ctx, conn, cmd); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		if c.conn == conn {
			c.dropLocked(err)
		}
		c.mu.Unlock()
		return nil, fmt.Errorf("home assistant: send: %w", err)
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		if r.msg.Success == nil || !*r.msg.Success {
			if r.msg.Error != nil {
				return nil, r.msg.Error
			}
			return nil, errors.New("home assistant: command failed")
		}
		return r.msg.Result, nil
	}
}

// CallService calls domain.service with data. With returnResponse it returns the service's
// response (the "response" member of the result).
func (c *Client) CallService(ctx context.Context, domain, service string, data map[string]any, returnResponse bool) (json.RawMessage, error) {
	cmd := map[string]any{"type": "call_service", "domain": domain, "service": service, "service_data": data}
	if returnResponse {
		cmd["return_response"] = true
	}
	raw, err := c.call(ctx, cmd)
	if err != nil || !returnResponse {
		return nil, err
	}
	var res struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("home assistant: service response: %w", err)
	}
	return res.Response, nil
}

// EntityState is one entity from get_states.
type EntityState struct {
	EntityID   string         `json:"entity_id"`
	State      string         `json:"state"`
	Attributes map[string]any `json:"attributes"`
}

// State returns one entity, or ok=false when Home Assistant doesn't have it.
func (c *Client) State(ctx context.Context, entity string) (EntityState, bool, error) {
	raw, err := c.call(ctx, map[string]any{"type": "get_states"})
	if err != nil {
		return EntityState{}, false, err
	}
	var all []EntityState
	if err := json.Unmarshal(raw, &all); err != nil {
		return EntityState{}, false, fmt.Errorf("home assistant: states: %w", err)
	}
	for _, s := range all {
		if s.EntityID == entity {
			return s, true, nil
		}
	}
	return EntityState{}, false, nil
}

// temperatureUnit is Home Assistant's configured unit, fetched once per connection.
func (c *Client) temperatureUnit(ctx context.Context) (string, error) {
	c.mu.Lock()
	u := c.unit
	c.mu.Unlock()
	if u != "" {
		return u, nil
	}
	raw, err := c.call(ctx, map[string]any{"type": "get_config"})
	if err != nil {
		return "", err
	}
	var cfg struct {
		UnitSystem struct {
			Temperature string `json:"temperature"`
		} `json:"unit_system"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", fmt.Errorf("home assistant: config: %w", err)
	}
	u = cfg.UnitSystem.Temperature
	if u != "°C" && u != "°F" {
		return "", fmt.Errorf("home assistant: unknown temperature unit %q", u)
	}
	c.mu.Lock()
	c.unit = u
	c.mu.Unlock()
	return u, nil
}

func toCelsius(v float64, unit string) float64 {
	if unit == "°F" {
		return (v - 32) * 5 / 9
	}
	return v
}

func fromCelsius(c float64, unit string) float64 {
	if unit == "°F" {
		return math.Round((c*9/5+32)*10) / 10
	}
	return math.Round(c*10) / 10
}

func unavailable(state string) bool {
	return state == "unavailable" || state == "unknown" || state == ""
}

// ---- locks.Driver ----

func (c *Client) Status(ctx context.Context, entity string) (locks.Info, error) {
	s, ok, err := c.State(ctx, entity)
	if err != nil {
		return locks.Info{}, err
	}
	if !ok || unavailable(s.State) {
		return locks.Info{}, nil
	}
	info := locks.Info{Reachable: true}
	if b, ok := s.Attributes["battery_level"].(float64); ok {
		n := int(b)
		info.BatteryPercent = &n
	}
	return info, nil
}

func (c *Client) SetCode(ctx context.Context, entity string, slot int, code string) error {
	_, err := c.CallService(ctx, "zwave_js", "set_lock_usercode",
		map[string]any{"entity_id": entity, "code_slot": slot, "usercode": code}, false)
	return err
}

func (c *Client) ClearCode(ctx context.Context, entity string, slot int) error {
	_, err := c.CallService(ctx, "zwave_js", "clear_lock_usercode",
		map[string]any{"entity_id": entity, "code_slot": slot}, false)
	return err
}

// userCodeCC is Z-Wave's User Code command class.
const userCodeCC = 99

func (c *Client) Refresh(ctx context.Context, entity string, slot int) error {
	_, err := c.CallService(ctx, "zwave_js", "invoke_cc_api", map[string]any{
		"entity_id": entity, "command_class": userCodeCC, "method_name": "get", "parameters": []any{slot},
	}, false)
	return err
}

func (c *Client) Read(ctx context.Context, entity string, slot int) (locks.Slot, error) {
	raw, err := c.CallService(ctx, "zwave_js", "get_lock_usercode",
		map[string]any{"entity_id": entity, "code_slot": slot}, true)
	if err != nil {
		return locks.Slot{}, err
	}
	return parseUsercode(raw, entity)
}

// parseUsercode reads a get_lock_usercode response. The response is keyed by entity, as Home
// Assistant does for entity services; a bare object is accepted too. in_use decides when present;
// otherwise a non-empty code means in use.
func parseUsercode(raw json.RawMessage, entity string) (locks.Slot, error) {
	type uc struct {
		InUse    *bool   `json:"in_use"`
		Usercode *string `json:"usercode"`
	}
	var keyed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keyed); err != nil {
		return locks.Slot{}, fmt.Errorf("home assistant: user code response: %w", err)
	}
	body := raw
	if v, ok := keyed[entity]; ok {
		body = v
	}
	var u uc
	if err := json.Unmarshal(body, &u); err != nil {
		return locks.Slot{}, fmt.Errorf("home assistant: user code response: %w", err)
	}
	if u.InUse == nil && u.Usercode == nil {
		return locks.Slot{}, errors.New("home assistant: user code response has neither in_use nor usercode")
	}
	code := ""
	if u.Usercode != nil {
		code = *u.Usercode
	}
	inUse := code != ""
	if u.InUse != nil {
		inUse = *u.InUse
	}
	if !inUse {
		return locks.Slot{}, nil
	}
	if code != "" && strings.Trim(code, "*") == "" {
		return locks.Slot{}, ErrMasked
	}
	return locks.Slot{InUse: true, Code: code}, nil
}

// ---- climate.Driver ----

func (c *Client) ReadClimate(ctx context.Context, entity string) (climate.State, error) {
	s, ok, err := c.State(ctx, entity)
	if err != nil {
		return climate.State{}, err
	}
	if !ok || unavailable(s.State) {
		return climate.State{}, nil
	}
	unit, err := c.temperatureUnit(ctx)
	if err != nil {
		return climate.State{}, err
	}
	st := climate.State{Reachable: true, Mode: s.State}
	if v, ok := s.Attributes["temperature"].(float64); ok {
		t := toCelsius(v, unit)
		st.TargetC = &t
	}
	if v, ok := s.Attributes["current_temperature"].(float64); ok {
		t := toCelsius(v, unit)
		st.CurrentC = &t
	}
	return st, nil
}

func (c *Client) SetMode(ctx context.Context, entity, mode string) error {
	_, err := c.CallService(ctx, "climate", "set_hvac_mode", map[string]any{"entity_id": entity, "hvac_mode": mode}, false)
	return err
}

func (c *Client) SetTarget(ctx context.Context, entity string, celsius float64) error {
	unit, err := c.temperatureUnit(ctx)
	if err != nil {
		return err
	}
	_, err = c.CallService(ctx, "climate", "set_temperature",
		map[string]any{"entity_id": entity, "temperature": fromCelsius(celsius, unit)}, false)
	return err
}

// Climate adapts a Client to climate.Driver (its Read would otherwise clash with the lock Read).
type Climate struct{ *Client }

func (c Climate) Read(ctx context.Context, entity string) (climate.State, error) {
	return c.ReadClimate(ctx, entity)
}

var (
	_ locks.Driver   = (*Client)(nil)
	_ climate.Driver = Climate{}
)
