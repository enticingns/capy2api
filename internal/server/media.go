package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"

	"capy2api/internal/netutil"
)

// Multimodal input support.
//
// Capy's public API accepts file attachments by first declaring them at
// POST /api/v1/files, PUTting bytes to the returned presigned URL, then sending
// the resulting fileIds in the message's `files` array. The gateway resolves
// inline images from OpenAI Chat, Anthropic Messages and OpenAI Responses
// requests, uploads them with the selected account's org API key, and attaches
// them to the latest upstream turn.

const (
	maxTurnMediaFiles  = 8
	maxTurnMediaBytes  = 20 << 20
	maxTurnMediaTotal  = 40 << 20
	mediaFetchTimeout  = 20 * time.Second
	mediaFetchLimit    = 15 * time.Second
	defaultMediaPrompt = "[The user attached image(s) without text; analyze the attached image(s).]"
)

var errInvalidMedia = errors.New("invalid media")

type mediaError struct{ reason string }

func (e *mediaError) Error() string { return "invalid media: " + e.reason }
func (e *mediaError) Unwrap() error { return errInvalidMedia }

func invalidMedia(format string, args ...any) error {
	return &mediaError{reason: fmt.Sprintf(format, args...)}
}

// chatImage is one image reference carried inside a chatMessage. URL may be a
// data: URI or an http(s) URL. MediaType/Filename are hints used when the
// source does not already carry them.
type chatImage struct {
	URL       string
	MediaType string
	Filename  string
}

type resolvedMedia struct {
	Filename  string
	MediaType string
	Data      []byte
}

// uploadedTurnFile is an uploaded attachment with both the public API
// reference and the descriptor fields required by the desktop app endpoints.
type uploadedTurnFile struct {
	FileID    string
	Name      string
	MediaType string
	SizeBytes int64
}

type openAIImagePart struct {
	Type      string          `json:"type"`
	ImageURL  json.RawMessage `json:"image_url"`
	URL       string          `json:"url"`
	MediaType string          `json:"media_type"`
	Data      string          `json:"data"`
	Filename  string          `json:"filename"`
	FileID    string          `json:"file_id"`
}

func parseOpenAIImageParts(raw json.RawMessage) []chatImage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var parts []openAIImagePart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	out := make([]chatImage, 0)
	for _, p := range parts {
		switch strings.ToLower(strings.TrimSpace(p.Type)) {
		case "image_url", "input_image", "image":
		default:
			continue
		}
		img := chatImage{MediaType: strings.TrimSpace(p.MediaType), Filename: strings.TrimSpace(p.Filename)}
		if len(bytes.TrimSpace(p.ImageURL)) > 0 {
			var s string
			if json.Unmarshal(p.ImageURL, &s) == nil {
				img.URL = strings.TrimSpace(s)
			} else {
				var obj struct {
					URL       string `json:"url"`
					MediaType string `json:"media_type"`
					Filename  string `json:"filename"`
				}
				if json.Unmarshal(p.ImageURL, &obj) == nil {
					img.URL = strings.TrimSpace(obj.URL)
					if img.MediaType == "" {
						img.MediaType = strings.TrimSpace(obj.MediaType)
					}
					if img.Filename == "" {
						img.Filename = strings.TrimSpace(obj.Filename)
					}
				}
			}
		}
		if img.URL == "" {
			img.URL = strings.TrimSpace(p.URL)
		}
		if img.URL == "" && strings.TrimSpace(p.Data) != "" {
			mt := img.MediaType
			if mt == "" {
				mt = "application/octet-stream"
			}
			img.URL = "data:" + mt + ";base64," + strings.TrimSpace(p.Data)
		}
		if img.URL == "" && strings.TrimSpace(p.FileID) != "" {
			img.URL = "file_id:" + strings.TrimSpace(p.FileID)
		}
		if img.URL != "" {
			out = append(out, img)
		}
	}
	return out
}

// turnImages returns images from the newest user message. Requests that are
// continuing a tool loop carry tool results after the last user message, so
// there is no new user image to upload for that turn.
func turnImages(msgs []chatMessage) []chatImage {
	if strings.TrimSpace(trailingToolResults(msgs)) != "" {
		return nil
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		if len(msgs[i].Images) > 0 {
			return msgs[i].Images
		}
		return parseOpenAIImageParts(msgs[i].Content)
	}
	return nil
}

func imageDigestForMessage(m chatMessage) string {
	imgs := m.Images
	if len(imgs) == 0 && m.Role == "user" {
		imgs = parseOpenAIImageParts(m.Content)
	}
	if len(imgs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(imgs))
	for _, img := range imgs {
		sum := digestParts("img", strings.TrimSpace(img.MediaType), strings.TrimSpace(img.URL))
		parts = append(parts, sum)
	}
	return digestParts(parts...)
}

func imageOnlyPrompt(msgs []chatMessage) string {
	if n := len(turnImagesFromMessagesNoTool(msgs)); n > 0 {
		if n == 1 {
			return defaultMediaPrompt
		}
		return fmt.Sprintf("[The user attached %d images without text; analyze the attached images.]", n)
	}
	return ""
}

// turnImagesFromMessagesNoTool is the tool-independent image lookup used when
// rendering the prompt text for an image-only user turn.
func turnImagesFromMessagesNoTool(msgs []chatMessage) []chatImage {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		if len(msgs[i].Images) > 0 {
			return msgs[i].Images
		}
		return parseOpenAIImageParts(msgs[i].Content)
	}
	return nil
}

// prepareTurnMedia decodes and validates the images of the current turn before
// the request takes a pool lease. Local validation errors become HTTP 400.
func (s *Server) prepareTurnMedia(ctx context.Context, req *chatRequest) ([]resolvedMedia, error) {
	imgs := turnImages(req.Messages)
	if len(imgs) == 0 {
		return nil, nil
	}
	if len(imgs) > maxTurnMediaFiles {
		return nil, invalidMedia("too many images in one turn: %d (max %d)", len(imgs), maxTurnMediaFiles)
	}
	out := make([]resolvedMedia, 0, len(imgs))
	total := 0
	for i, img := range imgs {
		media, err := resolveChatImage(ctx, img, i+1)
		if err != nil {
			return nil, err
		}
		total += len(media.Data)
		if total > maxTurnMediaTotal {
			return nil, invalidMedia("attached images exceed the %d MB total limit", maxTurnMediaTotal>>20)
		}
		out = append(out, media)
	}
	return out, nil
}

func resolveChatImage(ctx context.Context, img chatImage, index int) (resolvedMedia, error) {
	rawURL := strings.TrimSpace(img.URL)
	if rawURL == "" {
		return resolvedMedia{}, invalidMedia("image #%d has no URL or data", index)
	}
	var data []byte
	var mediaType, filename string
	mediaType = strings.TrimSpace(img.MediaType)
	filename = strings.TrimSpace(img.Filename)

	switch {
	case strings.HasPrefix(strings.ToLower(rawURL), "data:"):
		mt, decoded, err := decodeDataURI(rawURL)
		if err != nil {
			return resolvedMedia{}, invalidMedia("image #%d: %v", index, err)
		}
		if mediaType == "" {
			mediaType = mt
		}
		data = decoded
	case strings.HasPrefix(strings.ToLower(rawURL), "http://"), strings.HasPrefix(strings.ToLower(rawURL), "https://"):
		body, contentType, err := fetchMediaURL(ctx, rawURL)
		if err != nil {
			return resolvedMedia{}, invalidMedia("image #%d: %v", index, err)
		}
		data = body
		if mediaType == "" {
			mediaType = contentType
		}
		if filename == "" {
			if u, perr := url.Parse(rawURL); perr == nil {
				if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
					filename = base
				}
			}
		}
	default:
		return resolvedMedia{}, invalidMedia("image #%d: unsupported image URL scheme (use a data: URI or http(s) URL)", index)
	}
	if len(data) == 0 {
		return resolvedMedia{}, invalidMedia("image #%d is empty", index)
	}
	if len(data) > maxTurnMediaBytes {
		return resolvedMedia{}, invalidMedia("image #%d is %d MB; limit is %d MB", index, len(data)>>20, maxTurnMediaBytes>>20)
	}
	mediaType = normalizeMediaType(mediaType, data)
	if filename == "" {
		filename = fmt.Sprintf("image-%d%s", index, mediaExtension(mediaType))
	}
	filename = sanitizeFilename(filename)
	return resolvedMedia{Filename: filename, MediaType: mediaType, Data: data}, nil
}

func decodeDataURI(uri string) (mediaType string, data []byte, err error) {
	comma := strings.IndexByte(uri, ',')
	if comma < 0 {
		return "", nil, errors.New("malformed data URI")
	}
	meta := uri[len("data:"):comma]
	payload := uri[comma+1:]
	isBase64 := false
	parts := strings.Split(meta, ";")
	if len(parts) > 0 {
		mediaType = strings.TrimSpace(parts[0])
	}
	for _, p := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(p), "base64") {
			isBase64 = true
		}
	}
	if isBase64 {
		clean := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\r', '\n':
				return -1
			}
			return r
		}, payload)
		data, err = base64.StdEncoding.DecodeString(clean)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(clean, "="))
		}
		if err != nil {
			return "", nil, fmt.Errorf("invalid base64 data URI: %w", err)
		}
		return mediaType, data, nil
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return "", nil, fmt.Errorf("invalid percent-encoded data URI: %w", err)
	}
	return mediaType, []byte(decoded), nil
}

// mediaHTTP fetches remote image URLs from caller-supplied requests. Reject
// private, loopback and link-local targets at dial time so an API client cannot
// turn the gateway into an internal-network scanner.
var mediaHTTP = newMediaHTTPClient()

func newMediaHTTPClient() *http.Client {
	tr := netutil.NewTransport(mediaFetchLimit)
	// Fetch directly so the dial-time private-address check sees the real
	// target rather than an outbound proxy.
	tr.Proxy = nil
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("image fetch: unresolved address %q", host)
			}
			if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
				ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
				return fmt.Errorf("image fetch: address %s is not a public destination", ip)
			}
			return nil
		},
	}
	tr.DialContext = dialer.DialContext
	return &http.Client{
		Timeout:   mediaFetchTimeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("image fetch: too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("image fetch: redirect to unsupported scheme")
			}
			return nil
		},
	}
}

func fetchMediaURL(ctx context.Context, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "capy2api-media-fetch")
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, "", fmt.Errorf("fetch image: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTurnMediaBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read image: %w", err)
	}
	if len(data) > maxTurnMediaBytes {
		return nil, "", fmt.Errorf("image exceeds %d MB limit", maxTurnMediaBytes>>20)
	}
	return data, strings.TrimSpace(resp.Header.Get("Content-Type")), nil
}

func normalizeMediaType(mediaType string, data []byte) string {
	mediaType = strings.TrimSpace(mediaType)
	if parsed, _, err := mime.ParseMediaType(mediaType); err == nil {
		mediaType = parsed
	}
	if mediaType == "" || mediaType == "application/octet-stream" {
		if sniffed := strings.TrimSpace(http.DetectContentType(data)); sniffed != "" {
			mediaType = strings.TrimSpace(strings.Split(sniffed, ";")[0])
		}
	}
	if mediaType == "" || !strings.Contains(mediaType, "/") {
		mediaType = "application/octet-stream"
	}
	return mediaType
}

func mediaExtension(mediaType string) string {
	switch strings.ToLower(mediaType) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "application/pdf":
		return ".pdf"
	}
	if exts, err := mime.ExtensionsByType(mediaType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	name = path.Base(name)
	if name == "." || name == "/" || name == "" {
		name = "image.bin"
	}
	if len(name) > 1024 {
		name = name[:1024]
	}
	return name
}

// uploadTurnMedia uploads resolved images with the account's org API key and
// returns the file references expected by send/create endpoints.
func (s *Server) uploadTurnMedia(ctx context.Context, apiKey string, media []resolvedMedia) ([]uploadedTurnFile, error) {
	if len(media) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("image upload requires an account with an org API key")
	}
	pub := s.publicClient(apiKey)
	files := make([]uploadedTurnFile, 0, len(media))
	for _, m := range media {
		f, err := pub.UploadFile(ctx, m.Filename, m.MediaType, m.Data)
		if err != nil {
			return nil, fmt.Errorf("upload %s: %w", m.Filename, err)
		}
		files = append(files, uploadedTurnFile{
			FileID: f.FileID, Name: m.Filename, MediaType: m.MediaType, SizeBytes: int64(len(m.Data)),
		})
	}
	return files, nil
}
