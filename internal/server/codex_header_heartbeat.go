package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// Own the writer exclusively while the caller blocks waiting for upstream
// response headers. Stop joins the goroutine BEFORE any caller writes headers
// or body. A comment keeps the connection alive but never commits model output.
func codexHeaderHeartbeat(ctx context.Context, w http.ResponseWriter, interval time.Duration) func() bool {
	stop, done := make(chan struct{}), make(chan struct{})
	var once sync.Once
	wrote := false
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("X-Accel-Buffering", "no")
				if _, err := w.Write([]byte(":\n\n")); err != nil {
					return
				}
				wrote = true
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}
	}()
	return func() bool { once.Do(func() { close(stop) }); <-done; return wrote }
}

func startCodexHeaderHeartbeat(c *gin.Context, path string, stream bool) func() {
	if !stream || path != "/v1/responses" {
		return func() {}
	}
	started := time.Now()
	stop := codexHeaderHeartbeat(c.Request.Context(), c.Writer, 2*time.Second)
	return func() {
		if stop() {
			log.Infof("codex header wait: heartbeat sent during %s upstream header wait", time.Since(started).Round(time.Millisecond))
			c.Set("codex_header_heartbeat", true)
			// Only comments have been written at this phase. HTTP encrypted-content
			// recovery remains safe despite HTTP headers having been flushed.
			c.Set("codex_encrypted_preoutput_retry", true)
		}
	}
}
