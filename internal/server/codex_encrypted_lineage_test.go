package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/requestlog"
)

func TestNativeEncryptedHistoryIsSentBeforeExplicitRecovery(t *testing.T) {
	for _, fixture := range []string{encryptedToolFixture, `{"model":"gpt-6-astra","stream":true,"input":[{"role":"user","content":"task"},{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAA_opaque"}]}]}`} {
		var hits, rejected atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if bytes.Contains(b, []byte("gAAAA_opaque")) {
				rejected.Add(1)
				io.WriteString(w, "data: "+encryptedToolError+"\n\n")
				return
			}
			io.WriteString(w, "data: "+encryptedToolCompleted+"\n\n")
		}))
		s := codexAPIKeyTestServer(up.URL)
		a := codexAPIKeyCred("relay")
		a.BaseURL = up.URL
		for turn := 0; turn < 3; turn++ {
			body := []byte(fixture)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "tenant", "client", "session", time.Now(), 1)
			if !strings.Contains(w.Body.String(), "resp_recovered") {
				t.Fatalf("turn %d failed: %s", turn, w.Body.String())
			}
			if turn == 0 {
				hits.Store(0)
				rejected.Store(0)
			}
		}
		if hits.Load() != 4 || rejected.Load() != 2 {
			t.Fatalf("native history was altered before rejection: hits=%d rejected=%d", hits.Load(), rejected.Load())
		}
		up.Close()
	}
}

func TestEncryptedLineageIsolationExpiryAndFailure(t *testing.T) {
	body := []byte(encryptedToolFixture)
	var h codexEncryptedLineage
	c, _ := newCodexContext(t, "/v1/responses", body)
	h.prepare(c, "tenant", "session", "astra", "relay", body)
	noteEncryptedLineage(c, body, true)
	// A rejection without a completed response must never teach the cache.
	if got := h.prepare(c, "tenant", "session", "astra", "relay", body); !bytes.Equal(got, body) {
		t.Fatal("learned before completion")
	}
	h.remember(c)
	for _, tc := range [][4]string{{"other", "session", "astra", "relay"}, {"tenant", "other", "astra", "relay"}, {"tenant", "session", "sol", "relay"}, {"tenant", "session", "astra", "other"}, {"tenant", "", "astra", "relay"}} {
		if got := h.prepare(c, tc[0], tc[1], tc[2], tc[3], body); !bytes.Equal(got, body) {
			t.Fatal("crossed scope")
		}
	}
	fresh := bytes.ReplaceAll(body, []byte("gAAAA_opaque"), []byte("gAAAA_new"))
	if got := h.prepare(c, "tenant", "session", "astra", "relay", fresh); !bytes.Equal(got, fresh) {
		t.Fatal("changed new ciphertext")
	}
	got := h.prepare(c, "tenant", "session", "astra", "relay", body)
	if bytes.Contains(got, []byte("gAAAA_opaque")) || !bytes.Contains(got, []byte("KEEP_RESULT")) {
		t.Fatal("did not preserve repaired result")
	}
	for k, e := range h.entries {
		e.expires = time.Now().Add(-time.Second)
		h.entries[k] = e
	}
	if got := h.prepare(c, "tenant", "session", "astra", "relay", body); !bytes.Equal(got, body) {
		t.Fatal("used expired entry")
	}
}

func TestEncryptedLineagePreserveDropChain(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"task"},{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAA_opaque"}]}]}`)
	var h codexEncryptedLineage
	c, _ := newCodexContext(t, "/v1/responses", body)
	h.prepare(c, "t", "s", "m", "a", body)
	first, changed, _ := encryptedRecoveryStage(body, false)
	if changed {
		noteEncryptedLineage(c, body, false)
	} else {
		first = body
	}
	noteEncryptedLineage(c, first, true)
	h.remember(c)
	got := h.prepare(c, "t", "s", "m", "a", body)
	if bytes.Contains(got, []byte("gAAAA_opaque")) || !json.Valid(got) {
		t.Fatal(string(got))
	}
}

func TestCodexNoOutputDeadlineTerminalError(t *testing.T) {
	for _, keepalive := range []bool{false, true} {
		c, w := newCodexContext(t, "/v1/responses", []byte(`{}`))
		ctx, cancel := context.WithCancelCause(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		cancel(errCodexNoOutputDeadline)
		if isClientDisconnect(ctx, ctx.Err()) {
			t.Fatal("gateway deadline classified as client cancellation")
		}
		if keepalive {
			c.Writer.Header().Set("Content-Type", "text/event-stream")
			c.Writer.WriteHeaderNow()
		}
		s := &Server{}
		if !s.finishCodexNoOutputDeadline(c, requestlog.Record{}) {
			t.Fatal("deadline not handled")
		}
		before := w.Body.String()
		s.finishCodexNoOutputDeadline(c, requestlog.Record{})
		if before != w.Body.String() || !strings.Contains(before, "upstream_response_timeout") {
			t.Fatal("missing/duplicate timeout", before)
		}
		if keepalive && !strings.Contains(before, "response.failed") {
			t.Fatal("no terminal SSE", before)
		}
		if !keepalive && w.Code != 504 {
			t.Fatal(w.Code)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !isClientDisconnect(ctx, ctx.Err()) {
		t.Fatal("real cancellation changed")
	}
}

func TestCodexNoOutputDeadlineDispatch(t *testing.T) {
	for _, sse := range []bool{false, true} {
		entered := make(chan struct{})
		finished := make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if sse {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
			}
			close(entered)
			select {
			case <-r.Context().Done():
			case <-finished:
			}
		}))
		a := codexAPIKeyCred("relay")
		a.BaseURL = up.URL
		s := codexAPIKeyTestServer(up.URL, a)
		body := []byte(`{"model":"gpt-6-astra","stream":true,"input":"task"}`)
		c, w := newCodexContext(t, "/v1/responses", body)
		ctx, cancel := context.WithCancelCause(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		go func() { <-entered; time.Sleep(25 * time.Millisecond); cancel(errCodexNoOutputDeadline) }()
		s.forwardWithFailover(c, "openai", "/v1/responses", "gpt-6-astra", "tenant", "", "client", "session", body, true, time.Now())
		if !strings.Contains(w.Body.String(), "upstream_response_timeout") || strings.Count(w.Body.String(), "upstream_response_timeout") != 1 {
			t.Fatal(w.Body.String())
		}
		close(finished)
		up.Close()
	}
}
