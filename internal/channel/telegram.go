package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"capy2api/internal/config"
)

// telegram is a long-polling Telegram bot connector.
//
// Long polling is used instead of a webhook so the gateway needs no public
// HTTPS endpoint of its own for Telegram; only Feishu requires the callback.
type telegram struct {
	cfg  config.TelegramChannel
	chat ChatFunc
	api  string
	http *http.Client
}

func newTelegram(cfg config.TelegramChannel, chat ChatFunc) *telegram {
	return &telegram{
		cfg:  cfg,
		chat: chat,
		api:  "https://api.telegram.org/bot" + cfg.Token,
		http: &http.Client{Timeout: 60 * time.Second},
	}
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	MessageID int64  `json:"message_id"`
	Text      string `json:"text"`
	Chat      struct {
		ID int64 `json:"id"`
	} `json:"chat"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
}

// run polls getUpdates until the context is cancelled.
func (t *telegram) run(ctx context.Context) {
	log.Printf("telegram: bot polling started")
	var offset int64
	for ctx.Err() == nil {
		updates, err := t.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("telegram: getUpdates: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message != nil {
				t.handle(ctx, u.Message)
			}
		}
	}
}

func (t *telegram) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	endpoint := fmt.Sprintf("%s/getUpdates?timeout=25&offset=%d", t.api, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getUpdates: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		OK     bool       `json:"ok"`
		Result []tgUpdate `json:"result"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("getUpdates: parse: %w", err)
	}
	if !out.OK {
		return nil, fmt.Errorf("getUpdates: not ok: %s", strings.TrimSpace(string(body)))
	}
	return out.Result, nil
}

func (t *telegram) handle(ctx context.Context, msg *tgMessage) {
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return
	}
	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	if !allowed(t.cfg.Allow, chatID) {
		log.Printf("telegram: ignored chat %s (not in allow list)", chatID)
		return
	}
	answer, err := t.chat(ctx, t.cfg.Model, "telegram:"+chatID, "", text)
	if err != nil {
		log.Printf("telegram: chat failed for chat %s: %v", chatID, err)
		answer = "出错了: " + err.Error()
	}
	if err := t.sendMessage(ctx, msg.Chat.ID, answer); err != nil {
		log.Printf("telegram: sendMessage: %v", err)
	}
}

func (t *telegram) sendMessage(ctx context.Context, chatID int64, text string) error {
	// Telegram caps a message at 4096 characters; split long answers.
	for len(text) > 4000 {
		cut := 4000
		for cut > 0 && (text[cut]&0xC0) == 0x80 {
			cut--
		}
		if err := t.postMessage(ctx, chatID, text[:cut]); err != nil {
			return err
		}
		text = text[cut:]
	}
	return t.postMessage(ctx, chatID, text)
}

func (t *telegram) postMessage(ctx context.Context, chatID int64, text string) error {
	form := url.Values{}
	form.Set("chat_id", strconv.FormatInt(chatID, 10))
	form.Set("text", text)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.api+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sendMessage: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}
