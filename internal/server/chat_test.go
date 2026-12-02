package server

import (
	"errors"
	"fmt"
	"testing"
)

// The rotation budget is finite, so misclassifying a deterministic failure as
// retryable wastes an account slot on every request. Misclassifying a transient
// one as permanent turns one bad account into a 50% error rate.
func TestRetryableUpstream(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "device offline is the case this exists for",
			err:  errors.New(`POST /orgs/org_x/jams -> 400: {"_tag":"capy/InvalidRequest","message":"This device is offline"}`),
			want: true,
		},
		{
			name: "upstream 5xx",
			err:  errors.New("GET /app/models -> 503: unavailable"),
			want: true,
		},
		{
			name: "timeout",
			err:  fmt.Errorf("poll: context deadline exceeded"),
			want: true,
		},
		{
			name: "connection reset",
			err:  errors.New("read tcp: connection reset by peer"),
			want: true,
		},
		{
			name: "unauthorized is deterministic",
			err:  errors.New("POST /app/me -> 401: capy/Unauthorized"),
			want: false,
		},
		{
			name: "bad request is deterministic",
			err:  errors.New(`POST /orgs/x/jams -> 400: {"message":"invalid model"}`),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}
	for _, c := range cases {
		if got := retryableUpstream(c.err); got != c.want {
			t.Errorf("%s: retryableUpstream = %v, want %v (err=%v)", c.name, got, c.want, c.err)
		}
	}
}

// A 401 must not be retried: it is the same on every account and would just
// delay the error the caller needs to see.
func TestRetryableUpstreamRejects401(t *testing.T) {
	if retryableUpstream(errors.New("POST /app/me -> 401: capy/Unauthorized")) {
		t.Fatal("401 should not be retried on another account")
	}
}
