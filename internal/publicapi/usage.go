package publicapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Usage is the billed totals for the current UTC day window.
//
// Every money and token field is nullable upstream (a fresh org bills nothing,
// so the value is null rather than 0), which is why they are pointers: nil
// means "not reported", not "zero spend".
type Usage struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Totals struct {
		LLMDollars                *float64 `json:"llmDollars"`
		ImageDollars              *float64 `json:"imageDollars"`
		VMDollars                 *float64 `json:"vmDollars"`
		StandaloneTokenFeeDollars *float64 `json:"standaloneTokenFeeDollars"`
		BilledDollars             *float64 `json:"billedDollars"`
		TotalDollars              *float64 `json:"totalDollars"`
	} `json:"totals"`
	Tokens struct {
		InputTokens      *float64 `json:"inputTokens"`
		OutputTokens     *float64 `json:"outputTokens"`
		CacheReadTokens  *float64 `json:"cacheReadTokens"`
		CacheWriteTokens *float64 `json:"cacheWriteTokens"`
	} `json:"tokens"`
}

// Balance is the org's remaining spendable credit.
type Balance struct {
	Currency         string   `json:"currency"`
	RemainingDollars *float64 `json:"remainingDollars"`
	Unlimited        bool     `json:"unlimited"`
	PeriodStart      *string  `json:"periodStart"`
	PeriodEnd        *string  `json:"periodEnd"`
}

// GetUsage reads billed totals for the current window.
func (c *Client) GetUsage(ctx context.Context) (*Usage, error) {
	resp, err := c.do(ctx, http.MethodGet, "/usage", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usage: %s", errorText(resp))
	}
	defer resp.Body.Close()
	out := &Usage{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("parse usage: %w", err)
	}
	return out, nil
}

// GetBalance reads the org's remaining credit.
func (c *Client) GetBalance(ctx context.Context) (*Balance, error) {
	resp, err := c.do(ctx, http.MethodGet, "/usage/balance", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("balance: %s", errorText(resp))
	}
	defer resp.Body.Close()
	out := &Balance{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("parse balance: %w", err)
	}
	return out, nil
}
