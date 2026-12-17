// Package upstream talks to Capy's business API and translates its NDJSON
// event stream into OpenAI-compatible chat completion chunks.
//
// Every path below was confirmed against a live capture of Capy desktop
// 0.10.0 on 2026-12-01:
//
//	GET  /app/me
//	GET  /app/models                                   (63 models)
//	GET  /app/orgs/{org}/jams?limit=N
//	POST /app/orgs/{org}/threads                       (thread list query)
//	POST /app/orgs/{org}/jams/{jam}/message
//	POST /app/orgs/{org}/jams/{jam}/interrupt
//	GET  /app/orgs/{org}/jams/{jam}/events?limit=N
//	GET  /app/orgs/{org}/jams/{jam}/events/stream      (NDJSON)
//
// The "/app" prefix is mandatory: without it every route answers 404 with an
// empty body, which is what made the first round of probing look like the API
// was unreachable.
package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"capy2api/internal/config"
	"capy2api/internal/netutil"
)

// Client dials api.capy.ai with a bearer session JWT.
type Client struct {
	cfg  *config.Config
	http *http.Client
	// clientID is what we send as x-capy-client-id. It comes from config when
	// set, otherwise a random id is minted once per process so no single
	// machine's identifier ends up baked into a shared configuration.
	clientID string
}

// NewClient builds a Client.
func NewClient(cfg *config.Config) *Client {
	id := cfg.API.ClientID
	if id == "" {
		id = randomHex(16)
	}
	return &Client{
		cfg:      cfg,
		clientID: id,
		http: &http.Client{
			Timeout:   0, // stream responses are long-lived; per-request ctx governs
			Transport: netutil.NewTransport(cfg.Upstream.HeaderTimeout.Std()),
		},
	}
}

// randomHex returns n random bytes hex-encoded (2n characters).
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// url builds a business API URL, applying the mandatory /app prefix.
func (c *Client) url(path string) string {
	prefix := c.cfg.API.Prefix
	if prefix != "" && !strings.HasPrefix(path, prefix) {
		path = prefix + path
	}
	return strings.TrimRight(c.cfg.API.Base, "/") + path
}

// traceIDs generates a W3C traceparent + b3 pair, mirroring what the desktop
// renderer sends on every request.
func traceIDs() (traceparent, b3 string) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", ""
	}
	trace := hex.EncodeToString(b)
	sb := make([]byte, 8)
	if _, err := rand.Read(sb); err != nil {
		return "", ""
	}
	span := hex.EncodeToString(sb)
	return fmt.Sprintf("00-%s-%s-01", trace, span), fmt.Sprintf("%s-%s-1", trace, span)
}

// newRequest builds an authenticated request carrying the full desktop header
// family recovered from capture.
func (c *Client) newRequest(ctx context.Context, method, path, jwt string, body any) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(path), rdr)
	if err != nil {
		return nil, err
	}
	tp, b3 := traceIDs()
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("User-Agent", c.cfg.API.UserAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Origin", c.cfg.Clerk.Origin)
	req.Header.Set("x-capy-client-surface", c.cfg.API.ClientSurface)
	req.Header.Set("x-capy-client-features", c.cfg.API.ClientFeatures)
	req.Header.Set("x-capy-client-timezone", c.cfg.API.Timezone)
	req.Header.Set("x-capy-client-id", c.clientID)
	if tp != "" {
		req.Header.Set("traceparent", tp)
	}
	if b3 != "" {
		req.Header.Set("b3", b3)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// do issues a JSON request and returns the decoded status + body.
func (c *Client) do(ctx context.Context, method, path, jwt string, body any) (int, []byte, error) {
	req, err := c.newRequest(ctx, method, path, jwt, body)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, raw, nil
}

// Me is the authenticated user profile from GET /app/me.
type Me struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

// GetMe validates the token and returns the caller's profile.
func (c *Client) GetMe(ctx context.Context, jwt string) (*Me, error) {
	st, body, err := c.do(ctx, http.MethodGet, "/me", jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET /app/me", st, body)
	}
	out := &Me{}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, fmt.Errorf("parse me: %w", err)
	}
	return out, nil
}

// Organization is one entry of GET /app/organizations.
type Organization struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	AccessLevel string `json:"accessLevel"`
}

// ListOrganizations returns the orgs this account can route through.
//
// The first entry is what the account routes by default, which is why imports
// store the whole list rather than a single id.
func (c *Client) ListOrganizations(ctx context.Context, jwt string) ([]Organization, error) {
	st, body, err := c.do(ctx, http.MethodGet, "/organizations", jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET /app/organizations", st, body)
	}
	var out []Organization
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse organizations: %w", err)
	}
	return out, nil
}

// Device is one entry of GET /app/orgs/{org}/devices.
//
// Threads carry a deviceId, and Capy rejects a thread with no device
// ("A thread without a project runs in a new folder on a device"), so the
// gateway needs one per account before it can start anything.
type Device struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Hostname        string `json:"hostname"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	Connected       bool   `json:"connected"`
	RevokedAt       string `json:"revokedAt"`
	LastConnectedAt string `json:"lastConnectedAt"`
}

// ListDevices returns the devices enrolled in an org.
func (c *Client) ListDevices(ctx context.Context, jwt, orgID string) ([]Device, error) {
	if orgID == "" {
		return nil, fmt.Errorf("org id required")
	}
	st, body, err := c.do(ctx, http.MethodGet, "/orgs/"+orgID+"/devices", jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET /app/orgs/{org}/devices", st, body)
	}
	var out []Device
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse devices: %w", err)
	}
	return out, nil
}

// MintAPIKey creates an org API key for the public API and returns its
// plaintext. Capy only ever returns the secret once, so the caller must store
// it; a lost key has to be minted again.
//
// The public API authenticates with this key rather than the rotating Clerk
// session JWT, which is what makes native SSE streaming practical.
func (c *Client) MintAPIKey(ctx context.Context, jwt, orgID, name string) (string, error) {
	if orgID == "" {
		return "", fmt.Errorf("org id required")
	}
	if name == "" {
		name = "capy2api"
	}
	st, body, err := c.do(ctx, http.MethodPost, "/orgs/"+orgID+"/api-keys", jwt,
		map[string]string{"name": name})
	if err != nil {
		return "", err
	}
	if st != http.StatusOK && st != http.StatusCreated {
		return "", statusErr("POST /app/orgs/{org}/api-keys", st, body)
	}
	var out struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse api key: %w", err)
	}
	if !strings.HasPrefix(out.Plaintext, "capy_") {
		return "", fmt.Errorf("upstream returned no capy_ api key")
	}
	return out.Plaintext, nil
}

// Pricing is a model's per-million-token cost, in Capy credits.
type Pricing struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	CacheRead float64 `json:"cacheRead"`
}

// Model is one entry of GET /app/models.
type Model struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Auth     string `json:"auth"`
	// Pricing is a pointer because the catalog legally sends null for models
	// with no credit pricing (e.g. openai/gpt-6-cyber). Decoding null into a
	// value struct would leave {0,0,0}, which is indistinguishable from a
	// genuinely zero-priced free model and would misclassify it as free. The
	// desktop client avoids this with optional chaining (pricing?.input === 0),
	// which is false when pricing is null.
	Pricing *Pricing `json:"pricing"`
	// Ads is the ad-supported flag. The flat catalogue reports null for every
	// model on the account under test; the -ads tiers only show up in the
	// routing table.
	Ads *bool `json:"ads"`
	// Unavailable is set to e.g. "region" when the model cannot be used here.
	Unavailable *string `json:"unavailable"`
}

// IsFree reports whether the model is usable without spending credits, using
// the same rule as the desktop client: a credit-routed model priced 0/0.
func (m Model) IsFree() bool {
	return m.Auth == "capy" &&
		m.Pricing != nil &&
		m.Pricing.Input == 0 &&
		m.Pricing.Output == 0
}

// ListModels fetches the model catalog.
func (c *Client) ListModels(ctx context.Context, jwt string) ([]Model, error) {
	st, body, err := c.do(ctx, http.MethodGet, "/models", jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET /app/models", st, body)
	}
	// The catalog shape is either a bare array or an object wrapping one.
	var arr []Model
	if err := json.Unmarshal(body, &arr); err == nil && len(arr) > 0 {
		return arr, nil
	}
	var wrap struct {
		Models []Model `json:"models"`
		Items  []Model `json:"items"`
		Data   []Model `json:"data"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("parse models: %w", err)
	}
	switch {
	case len(wrap.Models) > 0:
		return wrap.Models, nil
	case len(wrap.Items) > 0:
		return wrap.Items, nil
	default:
		return wrap.Data, nil
	}
}

// Jam is a Capy thread.
type Jam struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// ListJams returns the org's threads (GET /app/orgs/{org}/jams).
func (c *Client) ListJams(ctx context.Context, jwt, orgID string, limit int) ([]Jam, error) {
	if limit <= 0 {
		limit = 20
	}
	path := fmt.Sprintf("/orgs/%s/jams?limit=%d", orgID, limit)
	st, body, err := c.do(ctx, http.MethodGet, path, jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET "+path, st, body)
	}
	var wrap struct {
		Items []Jam `json:"items"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("parse jams: %w", err)
	}
	return wrap.Items, nil
}

// JamStatus is the subset of a jam's state the gateway needs.
type JamStatus struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	RunStatus string `json:"runStatus"`
	Title     string `json:"title"`
}

// Status values observed on a jam.
const (
	JamIdle    = "idle"
	JamWorking = "working"
	JamFailed  = "failed"
)

// GetJam reads a jam's current state.
func (c *Client) GetJam(ctx context.Context, jwt, orgID, jamID string) (*JamStatus, error) {
	path := fmt.Sprintf("/orgs/%s/jams/%s", orgID, jamID)
	st, body, err := c.do(ctx, http.MethodGet, path, jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET "+path, st, body)
	}
	out := &JamStatus{}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, fmt.Errorf("parse jam: %w", err)
	}
	return out, nil
}

// ListEvents reads a page of a jam's events, oldest first.
func (c *Client) ListEvents(ctx context.Context, jwt, orgID, jamID string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 50
	}
	path := fmt.Sprintf("/orgs/%s/jams/%s/events?limit=%d", orgID, jamID, limit)
	st, body, err := c.do(ctx, http.MethodGet, path, jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET "+path, st, body)
	}
	var wrap struct {
		Items []Event `json:"items"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("parse events: %w", err)
	}
	return wrap.Items, nil
}

// FreeModel is a model the account can use without spending credits.
type FreeModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Ads is true when Capy serves this tier supported by ads. The client
	// labels these "Free, supported by ads"; the rest are "Free on Capy".
	Ads bool `json:"ads"`
	// Provider is the routing tick label (deepseek, zai, particle, ...).
	Provider string `json:"provider,omitempty"`
}

// AdsModelSuffix marks the ad-supported free tier of a model, as it appears in
// the org routing table.
const AdsModelSuffix = "-ads"

// ListFreeModels returns every model the account can use for free.
//
// The desktop client decides this in the renderer with two predicates:
//
//	free := route.kind === "credits" &&
//	        route.entry.pricing.input === 0 && route.entry.pricing.output === 0
//	ads  := route.entry.ads === true
//	note := ads ? "Free, supported by ads" : "Free on Capy"
//
// Neither source alone is sufficient, which is why this merges two endpoints:
//
//   - GET /app/models gives pricing. Exactly one entry in the 63-model
//     catalogue is priced 0/0: particle/particle-1, reported with ads:null.
//     Suffix matching would miss it entirely.
//
//   - GET /app/orgs/{org}/models/routing gives the -ads variants. They do not
//     appear in /app/models at all (its 63 ids contain no "ads" substring),
//     and the routing tick entries carry no pricing field, so pricing matching
//     would miss these.
//
// On the account under test the union is exactly three models:
//
//	particle/particle-1               Free on Capy
//	deepseek/deepseek-v4.1-flash-ads  Free, supported by ads
//	zai/glm-5.3-flash-ads             Free, supported by ads
//
// The set is per account and per region, so it is read at runtime.
func (c *Client) ListFreeModels(ctx context.Context, jwt, orgID string) ([]FreeModel, error) {
	out := make([]FreeModel, 0, 4)
	seen := map[string]bool{}

	// Source 1: zero-priced models from the flat catalogue.
	catalog, catErr := c.ListModels(ctx, jwt)
	for _, m := range catalog {
		if !m.IsFree() {
			continue
		}
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, FreeModel{ID: m.ID, Name: m.Name, Ads: false, Provider: m.Provider})
	}

	// Source 2: -ads entries from the org routing table.
	ads, routeErr := c.listRoutingAds(ctx, jwt, orgID)
	for _, a := range ads {
		if seen[a.ID] {
			// Already listed via pricing; upgrade its tier label.
			for i := range out {
				if out[i].ID == a.ID {
					out[i].Ads = true
				}
			}
			continue
		}
		seen[a.ID] = true
		out = append(out, a)
	}

	// Only fail when both sources failed; a partial list is still useful.
	if catErr != nil && routeErr != nil {
		return out, fmt.Errorf("free models: catalog: %v; routing: %v", catErr, routeErr)
	}
	return out, nil
}

// listRoutingAds reads the org routing table and returns the -ads entries.
func (c *Client) listRoutingAds(ctx context.Context, jwt, orgID string) ([]FreeModel, error) {
	path := fmt.Sprintf("/orgs/%s/models/routing", orgID)
	st, body, err := c.do(ctx, http.MethodGet, path, jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET "+path, st, body)
	}
	var wrap struct {
		Credentials []struct {
			Provider string `json:"provider"`
			Ticks    []struct {
				Lab    string `json:"lab"`
				Models []struct {
					EntryID string `json:"entryId"`
					Name    string `json:"name"`
					Ticked  bool   `json:"ticked"`
				} `json:"models"`
			} `json:"ticks"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("parse routing: %w", err)
	}
	var out []FreeModel
	for _, cred := range wrap.Credentials {
		for _, tick := range cred.Ticks {
			for _, m := range tick.Models {
				if !strings.HasSuffix(m.EntryID, AdsModelSuffix) {
					continue
				}
				out = append(out, FreeModel{
					ID:       m.EntryID,
					Name:     m.Name,
					Ads:      true,
					Provider: tick.Lab,
				})
			}
		}
	}
	return out, nil
}

// NewJamRequest is the body of POST /app/orgs/{org}/jams.
//
// Captured verbatim from the desktop client (2026-12-01). Two details matter
// and are easy to get wrong:
//
//  1. jamId is CLIENT-generated. The server accepts the id the client picks
//     rather than assigning one.
//  2. device binds the thread to a machine. Without it the thread has no
//     executor and the agent cannot run. The desktop client sends its own
//     device id with workspace kind "worktree".
type NewJamRequest struct {
	JamID       string         `json:"jamId"`
	RequestID   string         `json:"requestId"`
	Title       *string        `json:"title"`
	Message     string         `json:"message"`
	Model       map[string]any `json:"model"`
	Mentions    any            `json:"mentions"`
	Files       any            `json:"files"`
	ClientKey   string         `json:"clientKey"`
	MachineSize any            `json:"machineSize"`
	Device      *DeviceTarget  `json:"device,omitempty"`
	Branches    any            `json:"branches"`
	EnvVars     any            `json:"environmentVariables"`
	SlackChan   any            `json:"slackChannelId"`
	PromptVar   any            `json:"promptVariant"`
	Personal    any            `json:"personal"`
	MemberIDs   any            `json:"memberIds"`
}

// DeviceTarget identifies the machine that will execute the thread.
type DeviceTarget struct {
	DeviceID  string         `json:"deviceId"`
	Workspace map[string]any `json:"workspace"`
}

type turnEffortKey struct{}

// WithEffort maps a request hint to a known model's supported levels.
// Unknown models and unrecognized hints keep the configured fallback.
func WithEffort(ctx context.Context, model, e string) context.Context {
	e = strings.ToLower(strings.TrimSpace(e))
	if e == "" {
		return ctx
	}
	switch e {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		return ctx
	}
	switch model {
	case "particle/particle-1":
		switch e {
		case "xhigh", "max":
			e = "high"
		case "low", "medium", "high":
		default:
			e = "low"
		}
	case "deepseek/deepseek-v4.1-flash-ads", "zai/glm-5.3-flash-ads":
		switch e {
		case "xhigh", "max":
			e = "max"
		case "medium", "high":
			e = "high"
		default:
			e = "low"
		}
	default:
		return ctx
	}
	return context.WithValue(ctx, turnEffortKey{}, e)
}

// TurnMode returns the request override or the configured default.
func TurnMode(ctx context.Context, fallback string) string {
	if e, ok := ctx.Value(turnEffortKey{}).(string); ok {
		return e
	}
	return strings.TrimSpace(fallback)
}
func (c *Client) turnSelection(ctx context.Context, model string) map[string]any {
	if model == "" {
		return nil
	}
	var reasoning any
	if mode := TurnMode(ctx, c.cfg.Upstream.ReasoningMode); mode != "" {
		reasoning = mode
	}
	return map[string]any{
		"modelId":       model,
		"reasoningMode": reasoning,
		"modes":         nil,
	}
}

// CreateJam opens a thread and posts its first message.
//
// deviceID may be empty, in which case the request omits the device binding and
// Capy decides where to run it (cloud machine). Pass the account's own device
// id to run on the machine the account is logged into, which is what the
// desktop client does.
func (c *Client) CreateJam(ctx context.Context, jwt, orgID, deviceID, text, model, title string) (*Jam, error) {
	return c.CreateJamWithID(ctx, jwt, orgID, deviceID, text, model, title, "")
}

// MessageFile references a file already uploaded through the public API.
// The desktop app's jam/message endpoints require the full attachment
// descriptor (mediaType, sizeBytes), not just the public API's {fileId,name}.
type MessageFile struct {
	FileID    string `json:"fileId"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
}

// CreateJamWithID is CreateJam with a caller-supplied jam id. Capy accepts
// client-generated ids, which lets the gateway pre-subscribe the realtime
// scope before the create request reaches Capy. Optional files attach to the
// jam's first message.
func (c *Client) CreateJamWithID(ctx context.Context, jwt, orgID, deviceID, text, model, title, jamID string, files ...MessageFile) (*Jam, error) {
	modelSel := c.turnSelection(ctx, model)
	if jamID == "" {
		jamID = NewJamID()
	}
	payload := NewJamRequest{
		JamID:     jamID,
		RequestID: NewULID(),
		Message:   text,
		Model:     modelSel,
		ClientKey: newUUID(),
	}
	if len(files) > 0 {
		payload.Files = files
	}
	if t := strings.TrimSpace(title); t != "" {
		payload.Title = &t
	}
	if deviceID != "" {
		payload.Device = &DeviceTarget{
			DeviceID:  deviceID,
			Workspace: map[string]any{"kind": "worktree"},
		}
	}
	path := fmt.Sprintf("/orgs/%s/jams", orgID)
	st, body, err := c.do(ctx, http.MethodPost, path, jwt, payload)
	if err != nil {
		return nil, err
	}
	if st < 200 || st >= 300 {
		return nil, statusErr("POST "+path, st, body)
	}
	jam := &Jam{}
	if err := json.Unmarshal(body, jam); err != nil {
		return nil, fmt.Errorf("parse created jam: %w", err)
	}
	if jam.ID == "" {
		jam.ID = payload.JamID
	}
	return jam, nil
}

// Delivery values accepted by the message endpoint.
const (
	DeliveryQueue     = "queue"     // park the message; runs after the current turn
	DeliverySteer     = "steer"     // steer the running turn without interrupting
	DeliveryInterrupt = "interrupt" // stop the current turn and start a new one
)

// SendMessage posts a user message to a jam.
//
// Body captured verbatim from the desktop client (2026-12-01). It sends the
// full field set with explicit nulls rather than omitting unknown fields, so
// this mirrors that exactly:
//
//	{"text","mentions":[],"model":null,"delivery":"interrupt","files":null,
//	 "clientKey":"<uuid>","editOf":null,"switchTo":null,"retryOf":null}
//
// A null model means "use the thread's current model"; an object overrides it
// for this message only.
func (c *Client) SendMessage(ctx context.Context, jwt, orgID, jamID, text, model, delivery string, files ...MessageFile) error {
	if delivery == "" {
		delivery = c.cfg.Upstream.DefaultDelivery
	}
	var modelVal any // nil -> JSON null
	if model != "" {
		modelVal = c.turnSelection(ctx, model)
	}
	var filesVal any // nil -> JSON null
	if len(files) > 0 {
		filesVal = files
	}
	payload := map[string]any{
		"text":      text,
		"mentions":  []any{},
		"model":     modelVal,
		"delivery":  delivery,
		"files":     filesVal,
		"clientKey": newUUID(),
		"editOf":    nil,
		"switchTo":  nil,
		"retryOf":   nil,
	}
	path := fmt.Sprintf("/orgs/%s/jams/%s/message", orgID, jamID)
	st, body, err := c.do(ctx, http.MethodPost, path, jwt, payload)
	if err != nil {
		return err
	}
	if st < 200 || st >= 300 {
		return statusErr("POST "+path, st, body)
	}
	return nil
}

// Interrupt stops the jam's current turn.
func (c *Client) Interrupt(ctx context.Context, jwt, orgID, jamID string) error {
	path := fmt.Sprintf("/orgs/%s/jams/%s/interrupt", orgID, jamID)
	st, body, err := c.do(ctx, http.MethodPost, path, jwt, map[string]any{})
	if err != nil {
		return err
	}
	if st < 200 || st >= 300 {
		return statusErr("POST "+path, st, body)
	}
	return nil
}

// Event frames from GET /app/orgs/{org}/jams/{jam}/events/stream.
//
// The stream is NDJSON (not SSE). Each line is one of:
//
//	{"kind":"page",  "serverNow":"2026-12-01T08:48:15.606Z"}
//	{"kind":"event", "item":{"id","jamId","kind","state","payload":{...}}}
//	{"kind":"end",   "cursor":"...","avatarUrls":[...]}
const (
	FramePage  = "page"
	FrameEvent = "event"
	FrameEnd   = "end"
)

// Event is the inner item of a "event" frame.
type Event struct {
	ID      string          `json:"id"`
	JamID   string          `json:"jamId"`
	Kind    string          `json:"kind"`
	State   string          `json:"state"`
	Payload json.RawMessage `json:"payload"`
}

// Frame is one decoded NDJSON line.
type Frame struct {
	Kind      string          `json:"kind"`
	ServerNow string          `json:"serverNow"`
	Item      json.RawMessage `json:"item"`
	Cursor    string          `json:"cursor"`
}

// Stream subscribes to a jam's event stream and invokes onFrame for each line.
// It returns when the stream ends, ctx is cancelled, or an "end" frame arrives.
func (c *Client) Stream(ctx context.Context, jwt, orgID, jamID string, onFrame func(Frame) error) error {
	path := fmt.Sprintf("/orgs/%s/jams/%s/events/stream", orgID, jamID)
	req, err := c.newRequest(ctx, http.MethodGet, path, jwt, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/x-ndjson")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return statusErr("GET "+path, resp.StatusCode, raw)
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 1<<20), 32<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var f Frame
		if err := json.Unmarshal(line, &f); err != nil {
			continue
		}
		if err := onFrame(f); err != nil {
			return err
		}
		if f.Kind == FrameEnd {
			return nil
		}
	}
	return sc.Err()
}

// Block is one element of an assistant payload's blocks array.
//
// Verified shape (2026-12-01 capture of a live agent run):
//
//	{"id":"reasoning-0","type":"thinking","text":"...","presentation":"displayed"}
//	{"id":"b1","type":"tool_use","toolCallId":"...","toolName":"bash",
//	 "args":{"command":"...","description":"..."}}
//	{"type":"text","text":"..."}          // final answer prose
//
// The assistant's user-visible answer lives in type=="text" blocks; type
// "thinking" is the model's reasoning; type "tool_use" is a tool call.
type Block struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	Text       string          `json:"text"`
	ToolName   string          `json:"toolName"`
	ToolCallID string          `json:"toolCallId"`
	Args       json.RawMessage `json:"args"`
}

// AssistantPayload is the payload of an `assistant` event.
type AssistantPayload struct {
	Actor struct {
		Type  string `json:"type"`
		JamID string `json:"jamId"`
	} `json:"actor"`
	Blocks     []Block `json:"blocks"`
	StopReason string  `json:"stopReason"`
	Model      struct {
		ModelID         string `json:"modelId"`
		ProviderModelID string `json:"providerModelId"`
	} `json:"model"`
	CreatedAt string `json:"createdAt,omitempty"`
	Usage     *Usage `json:"usage,omitempty"`
}

// Usage is the token accounting Capy attaches to committed assistant events.
// Not every event carries it (public SSE transcript frames omit it), so the
// gateway reads it lazily from the app API after the turn.
type Usage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	CacheReadTokens  int `json:"cacheReadTokens"`
	CacheWriteTokens int `json:"cacheWriteTokens"`
	ReasoningTokens  int `json:"reasoningTokens"`
}

// ContextUsage is GET /orgs/{org}/jams/{jam}/events/context-usage.
type ContextUsage struct {
	UsedTokens       int              `json:"usedTokens"`
	BudgetTokens     int              `json:"budgetTokens"`
	Bound            string           `json:"bound"`
	Segments         []ContextSegment `json:"segments"`
	ModelID          string           `json:"modelId"`
	CompactAtTokens  int              `json:"compactAtTokens"`
	WindowTokens     int              `json:"windowTokens"`
	BaseWindowTokens int              `json:"baseWindowTokens"`
}

// ContextSegment is one labelled slice of the context budget.
type ContextSegment struct {
	Key    string `json:"key"`
	Tokens int    `json:"tokens"`
}

// GetContextUsage reads the jam's current context accounting and segment
// breakdown. Called asynchronously after a turn, never on the response path.
func (c *Client) GetContextUsage(ctx context.Context, jwt, orgID, jamID string) (*ContextUsage, error) {
	path := fmt.Sprintf("/orgs/%s/jams/%s/events/context-usage", orgID, jamID)
	st, body, err := c.do(ctx, http.MethodGet, path, jwt, nil)
	if err != nil {
		return nil, err
	}
	if st != http.StatusOK {
		return nil, statusErr("GET "+path, st, body)
	}
	out := &ContextUsage{}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, fmt.Errorf("parse context usage: %w", err)
	}
	return out, nil
}

// ToolMessageUser is the tool the agent calls to say something to the user.
//
// This is where the actual answer lives. It is NOT a type=="text" block: the
// agent emits a tool_use block named message_user whose args carry the prose.
// Verified on a completed run (2026-12-01):
//
//	{"type":"tool_use","toolName":"message_user",
//	 "args":{"state":"final","text":"<the answer>"}}
//
// and the paired tool_result reads "Message delivered.".
const ToolMessageUser = "message_user"

// MessageUserStateFinal marks a message_user that ends the turn normally.
const MessageUserStateFinal = "final"

// MessageUserStateNeedsYou marks a message_user where the agent asks the user
// a question and waits. Observed on a real run:
//
//	{"text":"...","state":"needs_you","ask":"...?"}
//
// It is also a terminal state for the gateway: the agent has said its piece and
// will not continue until the user replies.
const MessageUserStateNeedsYou = "needs_you"

// ExtractMessageUserText returns text delivered through the message_user tool.
func ExtractMessageUserText(payload json.RawMessage) (string, bool) {
	if len(payload) == 0 {
		return "", false
	}
	var p AssistantPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", false
	}
	var parts []string
	for _, b := range p.Blocks {
		if b.Type != "tool_use" || b.ToolName != ToolMessageUser {
			continue
		}
		var args struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(b.Args, &args); err == nil && args.Text != "" {
			parts = append(parts, args.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, ""), true
}

// ExtractProseBlocks returns text from type=="text" blocks only.
//
// Some models (zai/glm-5.3-flash-ads, particle/particle-1) emit the answer this
// way first, then re-deliver it through message_user on a following event. The
// caller has to decide which copy to keep; this function just reports the
// prose.
func ExtractProseBlocks(payload json.RawMessage) string {
	if len(payload) == 0 {
		return ""
	}
	var p AssistantPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	var parts []string
	for _, b := range p.Blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "")
}

// ExtractText returns the user-visible answer text from an assistant payload.
//
// Precedence matters here, and the ads models this gateway targets behave
// differently:
//
//   - deepseek/deepseek-v4.1-flash-ads only ever speaks through message_user.
//     It emits no type=="text" blocks and its stopReason stays "tool_use".
//   - zai/glm-5.3-flash-ads and particle/particle-1 first emit a type=="text"
//     block with stopReason "end_turn", then re-deliver the same answer through
//     message_user state=final on a following event.
//
// Within a single payload, message_user wins. Across events the gateway has to
// do its own dedup (see server.runExchange), because the two copies arrive as
// separate assistant events.
func ExtractText(payload json.RawMessage) (string, bool) {
	if txt, ok := ExtractMessageUserText(payload); ok {
		return txt, true
	}
	if txt := ExtractProseBlocks(payload); txt != "" {
		return txt, true
	}
	// Fallback for payloads that carry a flat text field.
	var flat struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &flat); err == nil && flat.Text != "" {
		return flat.Text, true
	}
	return "", false
}

// IsFinalMessage reports whether the payload contains a message_user call that
// ends the agent's turn.
//
// Terminal states are "final" (normal answer) and "needs_you" (the agent asked
// the user a question and is waiting). "progress" is a mid-turn status update
// and does not end anything.
//
// This is the reliable completion signal: stopReason stays "tool_use" on the
// very turn that delivers the answer.
func IsFinalMessage(payload json.RawMessage) bool {
	var p AssistantPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return false
	}
	for _, b := range p.Blocks {
		if b.Type != "tool_use" || b.ToolName != ToolMessageUser {
			continue
		}
		var args struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(b.Args, &args); err != nil {
			continue
		}
		if args.State == MessageUserStateFinal || args.State == MessageUserStateNeedsYou {
			return true
		}
	}
	return false
}

// MessageUserStates returns every message_user state present in a payload, for
// diagnostics.
func MessageUserStates(payload json.RawMessage) []string {
	var p AssistantPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil
	}
	var out []string
	for _, b := range p.Blocks {
		if b.Type == "tool_use" && b.ToolName == ToolMessageUser {
			var args struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(b.Args, &args); err == nil && args.State != "" {
				out = append(out, args.State)
			}
		}
	}
	return out
}

// ExtractThinking returns the concatenated reasoning blocks, if any. Useful to
// surface as OpenAI's reasoning_content for clients that display it.
func ExtractThinking(payload json.RawMessage) string {
	if len(payload) == 0 {
		return ""
	}
	var p AssistantPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	var sb strings.Builder
	for _, b := range p.Blocks {
		if b.Type == "thinking" && b.Text != "" {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// StopReasonEndTurn is the stopReason that marks a turn as finished. While the
// agent is still calling tools it reports "tool_use".
const StopReasonEndTurn = "end_turn"

// PayloadStopReason reads stopReason from an assistant payload.
func PayloadStopReason(payload json.RawMessage) string {
	var p AssistantPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	return p.StopReason
}

// ErrorPayload is the payload of an `error` event.
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Actor   struct {
		Type    string `json:"type"`
		Service string `json:"service"`
	} `json:"actor"`
}

// Errors with well-known codes that the gateway should surface verbatim.
const (
	// ErrRegionUnsupported means the ad-supported free model is not available
	// in the caller's region.
	ErrRegionUnsupported = "region_unsupported"
)

func statusErr(what string, status int, body []byte) error {
	return fmt.Errorf("%s -> %d: %s", what, status, truncate(string(body), 300))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// newUUID returns a random RFC-4122 v4 UUID string.
func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
