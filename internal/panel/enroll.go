package panel

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	"capy2api/internal/devicetunnel"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

const (
	deviceEnrollPollTimeout = 60 * time.Second
	deviceEnrollHTTPTimeout = 120 * time.Second
)

type enrollError struct {
	status int
	code   string
	msg    string
}

func (e *enrollError) Error() string { return e.msg }

func enrollErr(status int, code, msg string) *enrollError {
	return &enrollError{status: status, code: code, msg: msg}
}

type deviceEnrollInfo struct {
	Enrollment      *upstream.DeviceEnrollment
	UserCode        string
	VerificationURL string
}

// enrollDevice resolves the account's session JWT and performs the device
// binding-code flow.
func (p *Panel) enrollDevice(ctx context.Context, acc *store.Account, requestedName string) (*deviceEnrollInfo, error) {
	if acc == nil {
		return nil, enrollErr(http.StatusBadRequest, "no_account", "account is required")
	}
	if acc.DefaultOrg() == "" {
		return nil, enrollErr(http.StatusBadRequest, "no_org", "account has no organization")
	}
	jwt, err := p.d.Auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		return nil, enrollErr(http.StatusBadGateway, "token_failed", err.Error())
	}
	return p.enrollDeviceWithJWT(ctx, acc, jwt, requestedName)
}

// enrollDeviceWithJWT runs the device binding-code flow end to end:
// request a code, approve it for the account's org, poll until enrolled, and
// update the account in memory. Persistence and tunnel startup are the
// caller's responsibility.
func (p *Panel) enrollDeviceWithJWT(ctx context.Context, acc *store.Account, jwt, requestedName string) (*deviceEnrollInfo, error) {
	org := acc.DefaultOrg()
	if org == "" {
		return nil, enrollErr(http.StatusBadRequest, "no_org", "account has no organization")
	}
	// Prefer a random hostname when configured so every account does not share
	// the server's hostname in Capy's device list.
	requestedName = strings.TrimSpace(requestedName)
	host := devicetunnel.SanitizeName(requestedName)
	if requestedName == "" && !p.d.Cfg.DeviceTunnel.RandomizeName {
		if h, herr := os.Hostname(); herr == nil {
			host = devicetunnel.SanitizeName(h)
		}
	}
	code, err := p.d.Client.StartDeviceCode(ctx, jwt, host, "linux", "x86_64")
	if err != nil {
		return nil, enrollErr(http.StatusBadGateway, "code_failed", err.Error())
	}
	if err := p.d.Client.ApproveDeviceCode(ctx, jwt, org, code.UserCode, host); err != nil {
		return nil, enrollErr(http.StatusBadGateway, "approve_failed", err.Error())
	}
	info := &deviceEnrollInfo{UserCode: code.UserCode, VerificationURL: code.VerificationURL}

	interval := time.Duration(code.PollIntervalSeconds) * time.Second
	if interval < time.Second {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(deviceEnrollPollTimeout)
	var enrolled *upstream.DeviceEnrollment
	for time.Now().Before(deadline) {
		res, perr := p.d.Client.PollDeviceCode(ctx, jwt, code.DeviceCode)
		if perr != nil {
			return nil, enrollErr(http.StatusBadGateway, "poll_failed", perr.Error())
		}
		switch res.Status {
		case "approved":
			enrolled = res
		case "denied", "expired":
			return nil, enrollErr(http.StatusBadGateway, "code_"+res.Status, "绑定码被拒绝或已过期，请重试")
		}
		if enrolled != nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, enrollErr(http.StatusGatewayTimeout, "poll_timeout", "等待设备批准超时")
		case <-time.After(interval):
		}
	}
	if enrolled == nil {
		return nil, enrollErr(http.StatusGatewayTimeout, "poll_timeout", "等待设备批准超时")
	}
	info.Enrollment = enrolled
	acc.DeviceID = enrolled.DeviceID
	acc.DeviceName = enrolled.Name
	acc.DeviceToken = enrolled.Token
	acc.DeviceOnline = false
	acc.DeviceCheckedAt = time.Now().UTC()
	return info, nil
}

// autoEnrollOnLogin binds a device when sign-in found none in the org. It is
// best-effort: a failed bind returns a warning but never fails the login.
func (p *Panel) autoEnrollOnLogin(ctx context.Context, acc *store.Account) (bool, bool, []string) {
	warnings := []string{}
	if acc == nil || acc.DeviceID != "" {
		return false, false, warnings
	}
	oldDeviceID, oldDeviceName, oldDeviceToken := acc.DeviceID, acc.DeviceName, acc.DeviceToken
	oldOnline, oldChecked := acc.DeviceOnline, acc.DeviceCheckedAt
	restore := func() {
		acc.DeviceID, acc.DeviceName, acc.DeviceToken = oldDeviceID, oldDeviceName, oldDeviceToken
		acc.DeviceOnline, acc.DeviceCheckedAt = oldOnline, oldChecked
	}
	// The caller's login context may already be deep into its budget. Give the
	// enrollment flow its own bounded budget so it cannot leave a half-approved
	// binding attempt.
	enrollCtx, cancel := context.WithTimeout(ctx, deviceEnrollHTTPTimeout)
	defer cancel()
	info, err := p.enrollDevice(enrollCtx, acc, "")
	if err != nil {
		restore()
		warnings = append(warnings, "自动绑定设备失败: "+err.Error())
		return false, false, warnings
	}
	if info == nil || info.Enrollment == nil {
		restore()
		warnings = append(warnings, "自动绑定设备失败: 未返回设备信息")
		return false, false, warnings
	}
	if err := p.d.Store.Save(acc); err != nil {
		restore()
		warnings = append(warnings, "设备已绑定但保存失败: "+err.Error())
		return false, false, warnings
	}
	if err := p.d.Pool.Sync(p.d.Store); err != nil {
		restore()
		warnings = append(warnings, "设备已绑定但刷新账号池失败: "+err.Error())
		return false, false, warnings
	}
	tunnelStarted := false
	if p.d.Tunnels != nil && p.d.Tunnels.Enabled() && acc.DeviceToken != "" {
		p.d.Tunnels.Ensure(acc)
		tunnelStarted = true
	}
	return true, tunnelStarted, warnings
}
