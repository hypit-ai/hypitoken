package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

const bufferCapacityError = `{"error":{"code":"model_not_found","message":"Request body buffering capacity is exhausted; retry later","type":"invalid_request_error"}}`

func TestBufferCapacityDoesNotMeanUnsupportedModel(t *testing.T) {
	if !apiKeyBufferCapacityExhausted([]byte(bufferCapacityError)) || apiKeyModelUnavailable([]byte(bufferCapacityError)) {
		t.Fatal("capacity diagnostic classified as unsupported model")
	}
	for _, body := range []string{
		`{"error":{"code":"model_not_found","message":"No available channel for model","type":"invalid_request_error"}}`,
		`{"error":{"code":"model_not_found","message":"unknown model","type":"invalid_request_error"}}`,
	} {
		if !apiKeyModelUnavailable([]byte(body)) {
			t.Fatal("real model rejection lost")
		}
	}
	if apiKeyBufferCapacityExhausted([]byte(`{"input":"Request body buffering capacity is exhausted; retry later"}`)) {
		t.Fatal("user input classified as capacity")
	}
}

func TestBufferCapacityRetriesRealRequestWithoutModelLock(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(503)
			_, _ = w.Write([]byte(bufferCapacityError))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"))
	}))
	defer up.Close()
	a := codexAPIKeyCred("a")
	s := codexAPIKeyTestServer(up.URL)
	s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
	body := []byte(`{"model":"gpt-6-sol","input":"test","stream":true}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	began := time.Now()
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "client", "", "client", "s", body, true, began)
	if w.Code != 200 || hits.Load() != 2 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("status=%d hits=%d", w.Code, hits.Load())
	}
	if a.IsModelRateLimited(apiKeyModelScope("gpt-6-sol"), time.Now()) || a.Snapshot().Disabled {
		t.Fatal("capacity error locked model/channel")
	}
	if time.Since(began) < time.Second {
		t.Fatal("ignored Retry-After")
	}
}

func TestUploadTimeDoesNotConsumeDispatchBudget(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		var hits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"))
		}))
		a := codexAPIKeyCred("a")
		s := codexAPIKeyTestServer(up.URL)
		s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
		body := []byte(`{"model":"gpt-6-sol","input":"test","stream":true}`)
		c, w := newCodexContext(t, "/v1/responses", body)
		ctx, cancel := context.WithCancel(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		if canceled {
			cancel()
		}
		s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "client", "", "client", "s", body, true, time.Now().Add(-3*time.Minute))
		cancel()
		up.Close()
		if canceled && hits.Load() != 0 {
			t.Fatal("canceled request dispatched")
		}
		if !canceled && (hits.Load() != 1 || w.Code != 200) {
			t.Fatalf("completed upload never dispatched: hits=%d status=%d", hits.Load(), w.Code)
		}
	}
}
