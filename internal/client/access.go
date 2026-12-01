// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"
)

// The access service's endpoints (protocol v0.11.0). A Client made with an access token uses
// these; the control plane refuses an access token on agent endpoints and the reverse.

// AccessClaim asks whether the hub's owner has turned access on for it: the access credential
// once (200), or pending with when to ask again (202).
func (c *Client) AccessClaim(ctx context.Context, req v1.ClaimRequest) (v1.AccessEnrollResponse, *v1.ClaimPending, error) {
	var res v1.AccessEnrollResponse
	pending, err := c.claim(ctx, v1.PathAccessClaim, req, &res)
	return res, pending, err
}

// AccessSchedule polls for a schedule newer than have (0 when the hub holds none).
func (c *Client) AccessSchedule(ctx context.Context, have int64) (v1.AccessScheduleResponse, error) {
	var res v1.AccessScheduleResponse
	q := url.Values{v1.QueryAccessHave: {strconv.FormatInt(have, 10)}}
	err := c.do(ctx, http.MethodGet, v1.PathAccessSchedule+"?"+q.Encode(), nil, &res)
	return res, err
}

// AccessReportResult is what the control plane may say about an accepted report: how many rows
// it stored, and how many it dropped because they named a lock, stay, unit or climate device that
// isn't this hub's (one it no longer knows, say). Any 2xx means accepted, with or without it.
type AccessReportResult struct {
	Accepted int `json:"accepted"`
	Dropped  int `json:"dropped"`
}

// AccessReport posts the access service's whole view. Any 2xx is accepted: an empty or
// unreadable body only means the result's counts are unknown (zero).
func (c *Client) AccessReport(ctx context.Context, r v1.AccessReport) (AccessReportResult, error) {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodPost, v1.PathAccessReport, r, &raw); err != nil {
		return AccessReportResult{}, err
	}
	var res AccessReportResult
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &res) // accepted either way
	}
	return res, nil
}
