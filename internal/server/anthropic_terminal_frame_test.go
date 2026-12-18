package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/usage"
)

func TestAnthropicStreamStopsAfterCompleteTerminalFrameWithoutEOF(t *testing.T) {
	for _, event := range []string{"message_stop", "error"} {
		for _, newline := range []string{"\n", "\r\n"} {
			t.Run(event+map[string]string{"\n": "_LF", "\r\n": "_CRLF"}[newline], func(t *testing.T) {
				c, w := newClaudeStreamCtx()
				reader, writer := io.Pipe()
				defer reader.Close()
				defer writer.Close()
				prefix := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7},\"delta\":{\"safeguard_results\":[{\"tool_use_id\":\"tool_fixture\",\"verdict\":\"deny\"}]}}\n\n"
				terminal := "event: " + event + "\ndata: {\"type\":\"" + event + "\",\"fixture\":\"preserve\"}\n: terminal metadata\nid: fixture-terminal\n"
				body := strings.ReplaceAll(prefix+terminal, "\n", newline)
				var counts usage.Counts
				commits := 0
				done := make(chan sseRelayResult, 1)
				go func() { done <- streamSSE(c, &http.Response{Body: reader}, &counts, nil, "", func() { commits++ }) }()
				if _, err := io.WriteString(writer, body); err != nil {
					t.Fatal(err)
				}
				select {
				case result := <-done:
					t.Fatalf("ended before terminal delimiter: %+v", result)
				default:
				}
				if _, err := io.WriteString(writer, newline); err != nil {
					t.Fatal(err)
				}
				select {
				case result := <-done:
					if !result.sawTerminal || result.err != nil {
						t.Fatalf("not a clean terminal: %+v", result)
					}
					if w.Body.String() != body+newline {
						t.Fatalf("terminal frame or usage/verdict payload changed: %q", w.Body.String())
					}
					if counts.InputTokens != 10 || counts.OutputTokens != 7 {
						t.Fatalf("usage lost: %+v", counts)
					}
					if commits != 1 || result.bytes != int64(len(body+newline)) {
						t.Fatalf("commit/bytes: commits=%d result=%+v", commits, result)
					}
				case <-time.After(2 * time.Second):
					reader.Close()
					<-done
					t.Fatal("relay waited for EOF after complete terminal frame")
				}
			})
		}
	}
}

func TestAnthropicStreamUnterminatedTerminalFrameIsTruncated(t *testing.T) {
	c, w := newClaudeStreamCtx()
	body := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n"
	var counts usage.Counts
	result := streamSSE(c, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, &counts, nil, "", nil)
	if result.sawTerminal || !errors.Is(result.err, io.ErrUnexpectedEOF) || w.Body.String() != body {
		t.Fatalf("incomplete frame accepted or changed: %+v, %q", result, w.Body.String())
	}
}

func TestAnthropicStreamForwardClosesUpstreamAfterTerminal(t *testing.T) {
	response := safeguardRelayResponse(true, `{"type":"available","tool_uses":{"toolu_original":{"type":"evaluated","outcome":"flagged"}}}`)
	canceled := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, response)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	}))
	defer upstream.Close()
	defer close(release)
	s := newSafeguardRelayServer(t, upstream.URL, 1)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- callSafeguardRelay(s, safeguardRelayRequest(true), "") }()
	select {
	case result := <-done:
		if result.Code != http.StatusOK || result.Body.String() != response {
			t.Fatalf("forward changed complete response: status=%d body=%q", result.Code, result.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forward waited for upstream EOF after terminal")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream body was not closed after terminal")
	}
}
