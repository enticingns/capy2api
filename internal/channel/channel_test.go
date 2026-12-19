package channel

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestAllowed(t *testing.T) {
	if !allowed(nil, "123") {
		t.Error("empty allow list should permit everyone")
	}
	if !allowed([]string{"123", "456"}, "456") {
		t.Error("listed chat should be permitted")
	}
	if allowed([]string{"123"}, "999") {
		t.Error("unlisted chat should be rejected")
	}
}

func TestFeishuText(t *testing.T) {
	if got := feishuText(`{"text":"hello"}`); got != "hello" {
		t.Errorf("feishuText = %q, want hello", got)
	}
	if got := feishuText(`{"text":"  spaced  "}`); got != "spaced" {
		t.Errorf("feishuText should trim: %q", got)
	}
}

// The callback is AES-256-CBC with a SHA-256 key and an IV prepended to the
// ciphertext; decrypt has to invert exactly that.
func TestFeishuDecryptRoundTrip(t *testing.T) {
	const key = "test-encrypt-key"
	plain := []byte(`{"schema":"2.0","header":{"event_type":"im.message.receive_v1"}}`)

	keySum := sha256.Sum256([]byte(key))
	block, err := aes.NewCipher(keySum[:])
	if err != nil {
		t.Fatal(err)
	}
	iv := []byte("0123456789abcdef")
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte{}, plain...), make([]byte, pad)...)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	b64 := base64.StdEncoding.EncodeToString(append(append([]byte{}, iv...), ct...))

	got, err := feishuDecrypt(b64, key)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(got) != string(plain) {
		t.Errorf("decrypted = %q, want %q", got, plain)
	}
}

func TestFeishuEnvelopeParsesMessage(t *testing.T) {
	body := `{
	  "schema": "2.0",
	  "header": {"event_id":"e1","event_type":"im.message.receive_v1","token":"tok"},
	  "event": {
	    "message": {"message_id":"m1","chat_id":"oc_123","message_type":"text","content":"{\"text\":\"hi there\"}"},
	    "sender": {"sender_id": {"open_id":"ou_1"}}
	  }
	}`
	var env feishuEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Header.EventType != "im.message.receive_v1" {
		t.Errorf("event type = %q", env.Header.EventType)
	}
	if env.Event.Message.ChatID != "oc_123" {
		t.Errorf("chat id = %q", env.Event.Message.ChatID)
	}
	if got := feishuText(env.Event.Message.Content); got != "hi there" {
		t.Errorf("text = %q", got)
	}
}

func TestTelegramUpdateParses(t *testing.T) {
	body := `{"ok":true,"result":[{"update_id":10,"message":{"message_id":1,"text":"hello","chat":{"id":42},"from":{"id":7}}}]}`
	var out struct {
		OK     bool       `json:"ok"`
		Result []tgUpdate `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Result) != 1 || out.Result[0].Message == nil {
		t.Fatalf("unexpected parse: %+v", out)
	}
	if out.Result[0].Message.Chat.ID != 42 || out.Result[0].Message.Text != "hello" {
		t.Errorf("chat=%d text=%q", out.Result[0].Message.Chat.ID, out.Result[0].Message.Text)
	}
}
