package server

import (
	"context"
	"errors"
	"github.com/wjsoj/CPA-Claude/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCodexChannelDeadlineAndCause(t *testing.T) {
	s := &Server{cfg: &config.Config{OpenAIChannelPreOutputSeconds: map[string]int{"deep": 180, "bad": -1, "huge": 10000}}}
	for id, want := range map[string]time.Duration{"deep": 180 * time.Second, "other": 60 * time.Second, "bad": 60 * time.Second, "huge": 600 * time.Second} {
		if got := s.codexPreOutputTimeout(id); got != want {
			t.Fatalf("%s: %s", id, got)
		}
	}
	ctx, commit, finish := apiKeyAttemptContext(context.Background(), 15*time.Millisecond)
	defer finish()
	<-ctx.Done()
	if err := codexAttemptError(context.Background(), ctx, context.Canceled); !strings.Contains(err.Error(), "produced no output") {
		t.Fatal(err)
	}
	commit()
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	if err := codexAttemptError(parent, ctx, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestCodexTraceRecordsSilentUpstreamPhase(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	trace := newCodexAttemptTrace()
	req, _ := http.NewRequestWithContext(trace.context(ctx), "GET", upstream.URL, nil)
	_, err := upstream.Client().Do(req)
	if err == nil {
		t.Fatal("expected deadline")
	}
	trace.mu.Lock()
	got, wrote, first := trace.gotConn, trace.wroteRequest, trace.firstByte
	trace.mu.Unlock()
	if got < 0 || wrote < 0 || first >= 0 {
		t.Fatal(trace.summary())
	}
}
