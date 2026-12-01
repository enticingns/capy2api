package publicapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"capy2api/internal/config"
)

// Client talks to api.capy.ai/api/v1 with an org API key.
type Client struct {
	base string
	key  string
	http *http.Client
	ua   string
}

// New builds a client for one account's API key.
func New(cfg *config.Config, apiKey string) *Client {
	base := strings.TrimRight(cfg.API.Base, "/") + "/api/v1"
	return &Client{
		base: base,
		key:  apiKey,
		ua:   cfg.API.UserAgent,
		http: &http.Client{
			// No global timeout: the stream lives as long as the turn does and
			// the caller's context governs cancellation.
			Timeout: 0,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        32,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 15 * time.Second,
			},
		},
	}
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.ua)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.http.Do(req)
}

// errorText reads a bounded error body so an operator sees Capy's own wording.
func errorText(resp *http.Response) string {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	msg := strings.TrimSpace(string(b))
	if msg == "" {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg)
}

// StreamThread opens the thread's SSE stream and hands every frame to fn.
//
// until=run makes the server close the stream when the current turn ends, so
// callers do not have to detect turn boundaries themselves.
func (c *Client) StreamThread(ctx context.Context, threadID string, fn func(Frame) error) error {
	if threadID == "" {
		return fmt.Errorf("thread id required")
	}
	url := c.base + "/threads/" + threadID + "/stream?until=run"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", c.ua)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("stream thread: %s", errorText(resp))
	}
	defer resp.Body.Close()
	return ReadSSE(resp.Body, fn)
}

// Thread is the subset of GET /threads/{id} the gateway uses.
type Thread struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Title  string `json:"title"`
}

// GetThread fetches thread status; a failed run surfaces here rather than in
// the stream, which only reports stream-level errors.
func (c *Client) GetThread(ctx context.Context, threadID string) (*Thread, error) {
	resp, err := c.do(ctx, http.MethodGet, "/threads/"+threadID, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get thread: %s", errorText(resp))
	}
	defer resp.Body.Close()
	out := &Thread{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, err
	}
	return out, nil
}

// SendMessageRequest is the body of POST /threads/{id}/message.
type SendMessageRequest struct {
	Text      string          `json:"text"`
	Files     []MessageFile   `json:"files,omitempty"`
	Model     *ModelSelection `json:"model,omitempty"`
	Delivery  string          `json:"delivery,omitempty"`
	ClientKey string          `json:"clientKey,omitempty"`
}

// MessageFile references a file already uploaded through POST /files.
type MessageFile struct {
	FileID string `json:"fileId"`
	Name   string `json:"name"`
}

// ModelSelection matches the documented shape: modelId plus an optional
// reasoning mode.
type ModelSelection struct {
	ModelID       string `json:"modelId"`
	ReasoningMode string `json:"reasoningMode,omitempty"`
}

// SendMessage posts a message into an existing thread.
func (c *Client) SendMessage(ctx context.Context, threadID string, req SendMessageRequest) error {
	if threadID == "" {
		return fmt.Errorf("thread id required")
	}
	if strings.TrimSpace(req.Text) == "" {
		return fmt.Errorf("message text required")
	}
	if req.Delivery == "" {
		req.Delivery = "queue"
	}
	resp, err := c.do(ctx, http.MethodPost, "/threads/"+threadID+"/message", req)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("send message: %s", errorText(resp))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Interrupt stops the thread's current run.
func (c *Client) Interrupt(ctx context.Context, threadID string) error {
	resp, err := c.do(ctx, http.MethodPost, "/threads/"+threadID+"/interrupt", nil)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("interrupt: %s", errorText(resp))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
