package channel

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"capy2api/internal/config"
)

// feishu is a Feishu (Lark) event-subscription connector.
//
// Feishu POSTs events to a callback URL. The gateway answers url_verification
// immediately and, for messages, replies 200 and then posts the answer through
// the Open API — Feishu retries a callback that is not answered in 3s, which
// would produce duplicate answers.
type feishu struct {
	cfg  config.FeishuChannel
	chat ChatFunc
	http *http.Client

	tokenMu  sync.Mutex
	token    string
	tokenExp time.Time
	seenMu   sync.Mutex
	seenIDs  map[string]time.Time
}

func newFeishu(cfg config.FeishuChannel, chat ChatFunc) *feishu {
	return &feishu{
		cfg:     cfg,
		chat:    chat,
		http:    &http.Client{Timeout: 60 * time.Second},
		seenIDs: map[string]time.Time{},
	}
}

// feishuEnvelope is the callback body for both the v1 and v2 schemas.
type feishuEnvelope struct {
	Encrypt   string `json:"encrypt"`
	Type      string `json:"type"` // url_verification
	Challenge string `json:"challenge"`
	Token     string `json:"token"`
	Schema    string `json:"schema"`
	Header    struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
		Token     string `json:"token"`
	} `json:"header"`
	Event struct {
		Message struct {
			MessageID   string `json:"message_id"`
			ChatID      string `json:"chat_id"`
			MessageType string `json:"message_type"`
			Content     string `json:"content"`
		} `json:"message"`
		Sender struct {
			SenderID struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
		} `json:"sender"`
	} `json:"event"`
}

func (f *feishu) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	plain := body
	if f.cfg.EncryptKey != "" {
		var enc struct {
			Encrypt string `json:"encrypt"`
		}
		if json.Unmarshal(body, &enc) == nil && enc.Encrypt != "" {
			dec, derr := feishuDecrypt(enc.Encrypt, f.cfg.EncryptKey)
			if derr != nil {
				log.Printf("feishu: decrypt: %v", derr)
				http.Error(w, "bad encrypt", http.StatusBadRequest)
				return
			}
			plain = dec
		}
	}

	var env feishuEnvelope
	if err := json.Unmarshal(plain, &env); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	// URL verification: answer with the challenge once the token matches.
	if env.Type == "url_verification" {
		if !f.tokenOK(env.Token) {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": env.Challenge})
		return
	}

	if env.Header.EventType != "im.message.receive_v1" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !f.tokenOK(env.Header.Token) {
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	// Acknowledge first: Feishu retries an unanswered callback.
	w.WriteHeader(http.StatusOK)

	msg := env.Event.Message
	if msg.MessageType != "text" || strings.TrimSpace(msg.ChatID) == "" {
		return
	}
	if f.alreadySeen(msg.MessageID) {
		return
	}
	text := feishuText(msg.Content)
	if text == "" {
		return
	}
	if !allowed(f.cfg.Allow, msg.ChatID) {
		log.Printf("feishu: ignored chat %s (not in allow list)", msg.ChatID)
		return
	}
	go f.reply(context.Background(), msg.ChatID, text)
}

func (f *feishu) tokenOK(got string) bool {
	want := strings.TrimSpace(f.cfg.VerificationToken)
	if want == "" {
		return true
	}
	return got == want
}

// alreadySeen dedupes redelivered events by message id.
func (f *feishu) alreadySeen(id string) bool {
	if id == "" {
		return false
	}
	f.seenMu.Lock()
	defer f.seenMu.Unlock()
	now := time.Now()
	for k, t := range f.seenIDs {
		if now.Sub(t) > 10*time.Minute {
			delete(f.seenIDs, k)
		}
	}
	if _, ok := f.seenIDs[id]; ok {
		return true
	}
	f.seenIDs[id] = now
	return false
}

func (f *feishu) reply(ctx context.Context, chatID, text string) {
	answer, err := f.chat(ctx, f.cfg.Model, "feishu:"+chatID, "", text)
	if err != nil {
		log.Printf("feishu: chat failed for chat %s: %v", chatID, err)
		answer = "出错了: " + err.Error()
	}
	if err := f.sendMessage(ctx, chatID, answer); err != nil {
		log.Printf("feishu: send message: %v", err)
	}
}

// feishuText extracts the text from a message content JSON.
func feishuText(content string) string {
	var c struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(content), &c) == nil && c.Text != "" {
		return strings.TrimSpace(c.Text)
	}
	return strings.TrimSpace(content)
}

// tenantToken returns a cached tenant_access_token, refreshing it when needed.
func (f *feishu) tenantToken(ctx context.Context) (string, error) {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.token != "" && time.Now().Before(f.tokenExp) {
		return f.token, nil
	}
	payload, _ := json.Marshal(map[string]string{
		"app_id":     f.cfg.AppID,
		"app_secret": f.cfg.AppSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://open.feishu.cn/open-apis/auth/v3/tenant_access_token/internal",
		bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		Code   int    `json:"code"`
		Msg    string `json:"msg"`
		Token  string `json:"tenant_access_token"`
		Expire int    `json:"expire"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("tenant token: parse: %w", err)
	}
	if out.Code != 0 || out.Token == "" {
		return "", fmt.Errorf("tenant token: code=%d msg=%s", out.Code, out.Msg)
	}
	f.token = out.Token
	exp := time.Duration(out.Expire) * time.Second
	if exp <= 0 {
		exp = 2 * time.Hour
	}
	f.tokenExp = time.Now().Add(exp - time.Minute)
	return f.token, nil
}

func (f *feishu) sendMessage(ctx context.Context, chatID, text string) error {
	token, err := f.tenantToken(ctx)
	if err != nil {
		return err
	}
	content, _ := json.Marshal(map[string]string{"text": text})
	payload, _ := json.Marshal(map[string]any{
		"receive_id": chatID,
		"msg_type":   "text",
		"content":    string(content),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://open.feishu.cn/open-apis/im/v1/messages?receive_id_type=chat_id",
		bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("send message: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// warmToken fetches the tenant token at startup so the first reply is not
// delayed by the extra round trip.
func (f *feishu) warmToken(ctx context.Context) {
	if _, err := f.tenantToken(ctx); err != nil {
		log.Printf("feishu: warm token: %v", err)
	}
}

// feishuDecrypt decodes an encrypted callback body.
//
// Feishu encrypts with AES-256-CBC: the key is the SHA-256 of the encrypt key
// (hex), the first 16 bytes of the base64-decoded payload are the IV, and the
// rest is the ciphertext with PKCS#7 padding.
func feishuDecrypt(b64, encryptKey string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	if len(raw) < aes.BlockSize {
		return nil, fmt.Errorf("ciphertext too short")
	}
	key := sha256.Sum256([]byte(encryptKey))
	iv := raw[:aes.BlockSize]
	ct := raw[aes.BlockSize:]
	if len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("ciphertext not a multiple of block size")
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ct)
	// Strip PKCS#7 padding.
	if n := int(out[len(out)-1]); n > 0 && n <= aes.BlockSize && n <= len(out) {
		out = out[:len(out)-n]
	}
	return out, nil
}
