package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadChatBodyLimit(t *testing.T) {
	t.Run("exact limit allowed", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bytes.Repeat([]byte("a"), 100)))
		body, tooLarge, err := readChatBody(w, r, 100)
		if err != nil || tooLarge || len(body) != 100 {
			t.Fatalf("exact limit: body=%d tooLarge=%v err=%v", len(body), tooLarge, err)
		}
	})
	t.Run("oversize via reader", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bytes.Repeat([]byte("a"), 101)))
		r.ContentLength = -1 // force MaxBytesReader rather than the ContentLength fast path
		_, tooLarge, err := readChatBody(w, r, 100)
		if err != nil || !tooLarge {
			t.Fatalf("oversize: tooLarge=%v err=%v, want true/nil", tooLarge, err)
		}
	})
	t.Run("oversize via content-length", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bytes.Repeat([]byte("a"), 101)))
		_, tooLarge, err := readChatBody(w, r, 100)
		if err != nil || !tooLarge {
			t.Fatalf("oversize content-length: tooLarge=%v err=%v, want true/nil", tooLarge, err)
		}
	})
}

func TestMaxBodyMBDefault(t *testing.T) {
	s := &Server{}
	if got := s.maxBodyMB(); got != defaultMaxBodyMB {
		t.Fatalf("maxBodyMB default = %d, want %d", got, defaultMaxBodyMB)
	}
}
