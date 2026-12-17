package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"capy2api/internal/config"
	"capy2api/internal/publicapi"
)

var tinyPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}

func TestPrepareTurnMediaDecodesDataURI(t *testing.T) {
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	content, _ := json.Marshal([]map[string]any{{
		"type":      "image_url",
		"image_url": map[string]any{"url": dataURI},
	}})
	req := &chatRequest{Messages: []chatMessage{{Role: "user", Content: content}}}
	media, err := (&Server{}).prepareTurnMedia(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareTurnMedia: %v", err)
	}
	if len(media) != 1 {
		t.Fatalf("media = %+v, want 1", media)
	}
	if media[0].MediaType != "image/png" || media[0].Filename != "image-1.png" || string(media[0].Data) != string(tinyPNG) {
		t.Fatalf("resolved media = %+v", media[0])
	}
}

func TestPrepareTurnMediaRejectsBadInput(t *testing.T) {
	content, _ := json.Marshal([]map[string]any{{
		"type":      "image_url",
		"image_url": map[string]any{"url": "data:image/png;base64,!!!"},
	}})
	req := &chatRequest{Messages: []chatMessage{{Role: "user", Content: content}}}
	_, err := (&Server{}).prepareTurnMedia(context.Background(), req)
	if !errors.Is(err, errInvalidMedia) {
		t.Fatalf("err = %v, want errInvalidMedia", err)
	}
}

func TestImageOnlyTurnPromptAndTranscript(t *testing.T) {
	content := json.RawMessage(`[{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]`)
	msgs := []chatMessage{{Role: "user", Content: content}}
	if got := latestTurn(msgs); got != defaultMediaPrompt {
		t.Fatalf("latestTurn = %q, want %q", got, defaultMediaPrompt)
	}
	kind, block := transcriptBlock(msgs[0])
	if kind != "history" || block != "User: [attached image]" {
		t.Fatalf("transcriptBlock = kind %q block %q", kind, block)
	}
}

func TestAnthropicAndResponsesImagesBecomeAttachments(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(tinyPNG)
	raw := `{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"describe"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}
	]}]}`
	var ar anthropicRequest
	if err := json.Unmarshal([]byte(raw), &ar); err != nil {
		t.Fatal(err)
	}
	req, err := anthropicToChat(&ar)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Images) != 1 {
		t.Fatalf("anthropic messages = %+v", req.Messages)
	}
	if !strings.HasPrefix(req.Messages[0].Images[0].URL, "data:image/png;base64,") {
		t.Fatalf("anthropic image URL = %q", req.Messages[0].Images[0].URL)
	}

	rawResp := `{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"describe"},
		{"type":"input_image","image_url":"data:image/png;base64,` + data + `"}
	]}]}`
	var rr responsesRequest
	if err := json.Unmarshal([]byte(rawResp), &rr); err != nil {
		t.Fatal(err)
	}
	req2, err := responsesToChat(&rr)
	if err != nil {
		t.Fatal(err)
	}
	if len(req2.Messages) != 1 || len(req2.Messages[0].Images) != 1 {
		t.Fatalf("responses messages = %+v", req2.Messages)
	}
	if textContent(req2.Messages[0].Content) != "describe" {
		t.Fatalf("responses text = %q", textContent(req2.Messages[0].Content))
	}
}

func TestUploadTurnMediaDeclaresAndPutsBytes(t *testing.T) {
	var declared []publicapi.UploadFileSpec
	var putBody []byte
	var putCT, putAuth, putLen string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/files":
			if r.Header.Get("Authorization") != "Bearer capy_test" {
				t.Errorf("declare Authorization = %q", r.Header.Get("Authorization"))
			}
			var body struct {
				Files []publicapi.UploadFileSpec `json:"files"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode declare: %v", err)
			}
			declared = body.Files
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"targets": []map[string]any{{
				"fileId": "file_1", "url": srv.URL + "/put/0", "expiresAt": "2026-12-17T00:00:00Z",
			}}})
		case "/put/0":
			if r.Method != http.MethodPut {
				t.Errorf("put method = %s", r.Method)
			}
			putCT = r.Header.Get("Content-Type")
			putAuth = r.Header.Get("Authorization")
			putLen = r.Header.Get("Content-Length")
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := &Server{cfg: cfg, pubClients: map[string]*publicapi.Client{}}
	files, err := s.uploadTurnMedia(context.Background(), "capy_test", []resolvedMedia{{
		Filename: "cat.png", MediaType: "image/png", Data: tinyPNG,
	}})
	if err != nil {
		t.Fatalf("uploadTurnMedia: %v", err)
	}
	if len(files) != 1 || files[0].FileID != "file_1" || files[0].Name != "cat.png" ||
		files[0].MediaType != "image/png" || files[0].SizeBytes != int64(len(tinyPNG)) {
		t.Fatalf("files = %+v", files)
	}
	if len(declared) != 1 || declared[0].SizeBytes != int64(len(tinyPNG)) || declared[0].MediaType != "image/png" {
		t.Fatalf("declared = %+v", declared)
	}
	if string(putBody) != string(tinyPNG) || putCT != "image/png" || putAuth != "" || putLen != "12" {
		t.Fatalf("PUT body=%v ct=%q auth=%q len=%q", putBody, putCT, putAuth, putLen)
	}
}
