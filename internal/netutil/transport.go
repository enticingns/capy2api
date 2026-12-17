// Package netutil holds the shared HTTP transport tuning for the gateway's
// outbound clients.
//
// Every upstream call (Capy business API, public SSE API, Clerk) goes through
// a local HTTP CONNECT proxy in production, so each new connection pays a
// proxy tunnel plus TLS handshake. Go's default MaxIdleConnsPerHost is 2,
// which quietly forces those handshakes under concurrency. One shared shape
// keeps the pool generous and keeps HTTP/2 available when the proxy allows it.
package netutil

import (
	"net"
	"net/http"
	"time"
)

const (
	// maxIdlePerHost matches the expected burst against api.capy.ai.
	maxIdlePerHost = 32
	maxIdleTotal   = 128
	idleTimeout    = 90 * time.Second
	dialTimeout    = 15 * time.Second
	tlsTimeout     = 15 * time.Second
)

// NewTransport returns a tuned transport. headerTimeout bounds waiting for
// response headers (0 falls back to the TLS timeout). Compression is disabled
// because SSE streams should be relayed without a decoder buffering them, and
// the JSON endpoints here are small.
func NewTransport(headerTimeout time.Duration) *http.Transport {
	if headerTimeout <= 0 {
		headerTimeout = tlsTimeout
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdleTotal,
		MaxIdleConnsPerHost:   maxIdlePerHost,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: time.Second,
		// Do not ask for gzip: SSE needs raw frames, and the API payloads are
		// small enough that the saved bytes do not repay decoder buffering.
		DisableCompression: true,
	}
}
