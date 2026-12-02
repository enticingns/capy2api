package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Device enrollment ("binding code") flow.
//
// A Capy device only becomes usable once something is connected to its tunnel;
// the record existing is not enough. The record itself is created through three
// calls, all authenticated with the same session JWT the gateway already holds,
// so no human has to approve anything in the Capy UI:
//
//	POST /app/devices/code                       {hostname, os, arch}
//	POST /app/orgs/{org}/devices/code/approve    {userCode, name}
//	POST /app/devices/code/poll                  {deviceCode}
//
// The last call yields the device id and a long-lived capyd_ token, which is
// what a device runtime would present when connecting to the tunnel.

// DeviceCode is a freshly requested binding code.
type DeviceCode struct {
	UserCode            string `json:"userCode"`
	DeviceCode          string `json:"deviceCode"`
	VerificationURL     string `json:"verificationUrl"`
	ExpiresInSeconds    int    `json:"expiresInSeconds"`
	PollIntervalSeconds int    `json:"pollIntervalSeconds"`
}

// StartDeviceCode asks Capy for a binding code for this host.
func (c *Client) StartDeviceCode(ctx context.Context, jwt, hostname, os, arch string) (*DeviceCode, error) {
	if hostname == "" {
		hostname = "capy2api"
	}
	if os == "" {
		os = "linux"
	}
	if arch == "" {
		arch = "x86_64"
	}
	st, body, err := c.do(ctx, http.MethodPost, "/devices/code", jwt, map[string]string{
		"hostname": hostname, "os": os, "arch": arch,
	})
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("POST /app/devices/code", st, body)
	}
	out := &DeviceCode{}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, fmt.Errorf("parse device code: %w", err)
	}
	if out.UserCode == "" || out.DeviceCode == "" {
		return nil, fmt.Errorf("device code endpoint returned no userCode/deviceCode")
	}
	if out.PollIntervalSeconds <= 0 {
		out.PollIntervalSeconds = 5
	}
	return out, nil
}

// ApproveDeviceCode binds a pending code to an organization.
func (c *Client) ApproveDeviceCode(ctx context.Context, jwt, orgID, userCode, name string) error {
	if orgID == "" {
		return fmt.Errorf("org id required")
	}
	st, body, err := c.do(ctx, http.MethodPost, "/orgs/"+orgID+"/devices/code/approve", jwt,
		map[string]string{"userCode": userCode, "name": name})
	if err != nil {
		return err
	}
	if st != http.StatusOK {
		return statusErr("POST /app/orgs/{org}/devices/code/approve", st, body)
	}
	return nil
}

// DeviceEnrollment is the result of a completed approval.
type DeviceEnrollment struct {
	DeviceID string
	Name     string
	OrgID    string
	// Token is the capyd_ credential a device runtime presents to the tunnel.
	// It is a secret: store it, never log it.
	Token string
	// Status is the poll status; only "approved" carries an enrollment.
	Status string
}

// PollDeviceCode asks whether the pending code was approved.
//
// Returns Status "pending" while waiting; callers poll until approved, denied
// or expired. A non-approved status has DeviceID empty and no error.
func (c *Client) PollDeviceCode(ctx context.Context, jwt, deviceCode string) (*DeviceEnrollment, error) {
	st, body, err := c.do(ctx, http.MethodPost, "/devices/code/poll", jwt,
		map[string]string{"deviceCode": deviceCode})
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("POST /app/devices/code/poll", st, body)
	}
	var resp struct {
		Status   string `json:"status"`
		Enrolled *struct {
			OrgID  string `json:"orgId"`
			Token  string `json:"token"`
			Device struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"device"`
		} `json:"enrolled"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse device poll: %w", err)
	}
	out := &DeviceEnrollment{Status: resp.Status}
	if resp.Status != "approved" {
		return out, nil
	}
	if resp.Enrolled == nil || resp.Enrolled.Device.ID == "" {
		return nil, fmt.Errorf("code approved but no device was enrolled")
	}
	out.DeviceID = resp.Enrolled.Device.ID
	out.Name = resp.Enrolled.Device.Name
	out.OrgID = resp.Enrolled.OrgID
	out.Token = strings.TrimSpace(resp.Enrolled.Token)
	return out, nil
}
