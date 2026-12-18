package server

import (
	"context"
	"fmt"
	"net/http/httptrace"
	"sync"
	"time"
)

func (s *Server) codexPreOutputTimeout(id string) time.Duration {
	if s.cfg != nil {
		if seconds := s.cfg.OpenAIChannelPreOutputSeconds[id]; seconds > 0 {
			return time.Duration(min(seconds, 600)) * time.Second
		}
	}
	return apiKeyPreOutputTimeout
}

// Preserve a local deadline's cause; net/http only returns "context canceled".
// A client cancellation remains a client cancellation, never an upstream fault.
func codexAttemptError(parent, attempt context.Context, err error) error {
	if parent.Err() == nil && attempt.Err() != nil {
		if cause := context.Cause(attempt); cause != nil {
			return cause
		}
	}
	return err
}

type codexAttemptTrace struct {
	mu                               sync.Mutex
	start                            time.Time
	gotConn, wroteRequest, firstByte time.Duration
	reused                           bool
}

func newCodexAttemptTrace() *codexAttemptTrace {
	return &codexAttemptTrace{start: time.Now(), gotConn: -1, wroteRequest: -1, firstByte: -1}
}
func (t *codexAttemptTrace) context(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.gotConn = time.Since(t.start)
			t.reused = i.Reused
		},
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if i.Err == nil {
				t.wroteRequest = time.Since(t.start)
			}
		},
		GotFirstResponseByte: func() { t.mu.Lock(); defer t.mu.Unlock(); t.firstByte = time.Since(t.start) },
	})
}
func (t *codexAttemptTrace) summary() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ms := func(d time.Duration) int64 {
		if d < 0 {
			return -1
		}
		return d.Milliseconds()
	}
	return fmt.Sprintf("got_conn_ms=%d wrote_request_ms=%d first_byte_ms=%d reused=%t elapsed_ms=%d", ms(t.gotConn), ms(t.wroteRequest), ms(t.firstByte), t.reused, time.Since(t.start).Milliseconds())
}
