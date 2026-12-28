package app

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestRetryableSVNFailure(t *testing.T) {
	tests := []struct {
		name     string
		parseErr error
		waitErr  error
		stderr   string
		ctxErr   error
		want     bool
	}{
		{name: "truncated xml", parseErr: errors.New("XML syntax error: unexpected EOF"), want: true},
		{name: "connection reset", waitErr: errors.New("exit status 1"), stderr: "svn: E175002: connection reset by peer", want: true},
		{name: "gateway timeout", waitErr: errors.New("exit status 1"), stderr: "HTTP 504 Gateway Timeout", want: true},
		{name: "authentication", waitErr: errors.New("exit status 1"), stderr: "svn: E170001: Authentication failed", want: false},
		{name: "repository missing", waitErr: errors.New("exit status 1"), stderr: "repository not found", want: false},
		{name: "unknown local parse error", parseErr: errors.New("unexpected element"), waitErr: errors.New("signal: killed"), want: false},
		{name: "local cancellation", parseErr: io.ErrUnexpectedEOF, ctxErr: errors.New("context canceled"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryableSVNFailure(tt.parseErr, tt.waitErr, tt.stderr, tt.ctxErr); got != tt.want {
				t.Fatalf("retryableSVNFailure()=%t want %t", got, tt.want)
			}
		})
	}
}

func TestDiffRetryDelayCapsAtOneMinute(t *testing.T) {
	base := 5 * time.Second
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := diffRetryDelay(base, i+1); got != w {
			t.Fatalf("retry %d delay=%s want %s", i+1, got, w)
		}
	}
}
