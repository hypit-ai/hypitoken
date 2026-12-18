package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestCodexUploadBudgetsBounded(t *testing.T) {
	for _, tt := range []struct {
		n    int
		want time.Duration
	}{
		{0, 0}, {4 << 20, 0}, {(4 << 20) + 1, 17 * time.Second}, {28340307, 109 * time.Second}, {1 << 30, 180 * time.Second},
	} {
		if got := codexUploadAllowance(tt.n); got != tt.want {
			t.Fatalf("%d: %v != %v", tt.n, got, tt.want)
		}
		if got := codexDispatchBudget(tt.n); got != 120*time.Second+2*tt.want {
			t.Fatal(got)
		}
	}
}

func TestCodexUploadAttemptLifecycle(t *testing.T) {
	t.Run("upload then full response budget", func(t *testing.T) {
		ctx, commit, finish := codexUploadAttemptContext(context.Background(), 100*time.Millisecond, 500*time.Millisecond)
		defer finish()
		time.Sleep(140 * time.Millisecond)
		if ctx.Err() != nil {
			t.Fatal("upload consumed response budget")
		}
		httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
		time.Sleep(30 * time.Millisecond)
		if ctx.Err() != nil {
			t.Fatal("response budget not restarted")
		}
		commit()
		time.Sleep(120 * time.Millisecond)
		if ctx.Err() != nil {
			t.Fatal("committed output canceled")
		}
	})
	t.Run("fast upload returns unused allowance", func(t *testing.T) {
		ctx, _, finish := codexUploadAttemptContext(context.Background(), 40*time.Millisecond, time.Second)
		defer finish()
		httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
		select {
		case <-ctx.Done():
		case <-time.After(400 * time.Millisecond):
			t.Fatal("unused upload allowance retained")
		}
	})
	t.Run("repeated transport callback cannot extend", func(t *testing.T) {
		ctx, _, finish := codexUploadAttemptContext(context.Background(), 50*time.Millisecond, time.Second)
		defer finish()
		cb := httptrace.ContextClientTrace(ctx).WroteRequest
		cb(httptrace.WroteRequestInfo{})
		for i := 0; i < 8; i++ {
			time.Sleep(10 * time.Millisecond)
			cb(httptrace.WroteRequestInfo{})
		}
		if ctx.Err() == nil {
			t.Fatal("repeated write extended deadline")
		}
	})
	t.Run("stalled upload bounded", func(t *testing.T) {
		ctx, _, finish := codexUploadAttemptContext(context.Background(), 30*time.Millisecond, 30*time.Millisecond)
		defer finish()
		httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrUnexpectedEOF})
		select {
		case <-ctx.Done():
		case <-time.After(400 * time.Millisecond):
			t.Fatal("unbounded upload")
		}
	})
	t.Run("parent cancellation and concurrent callbacks", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		ctx, commit, finish := codexUploadAttemptContext(parent, time.Second, time.Second)
		defer finish()
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
				commit()
			}()
		}
		cancel()
		wg.Wait()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal(ctx.Err())
		}
	})
	t.Run("small request unchanged", func(t *testing.T) {
		ctx, _, finish := codexUploadAttemptContext(context.Background(), 20*time.Millisecond, 0)
		defer finish()
		if httptrace.ContextClientTrace(ctx) != nil {
			t.Fatal("small request trace changed")
		}
		<-ctx.Done()
		if !strings.Contains(context.Cause(ctx).Error(), "produced no output within") {
			t.Fatal(context.Cause(ctx))
		}
	})
}

type pacedUpload struct{ left []byte }

func (p *pacedUpload) Read(b []byte) (int, error) {
	if len(p.left) == 0 {
		return 0, io.EOF
	}
	time.Sleep(2 * time.Millisecond)
	n := copy(b, p.left)
	p.left = p.left[n:]
	return n, nil
}
func TestCodexSlowUploadPreservesBytes(t *testing.T) {
	payload := bytes.Repeat([]byte("unaltered large history\n"), 240000)
	var got []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		time.Sleep(30 * time.Millisecond)
		io.WriteString(w, "completed")
	}))
	defer up.Close()
	ctx, commit, finish := codexUploadAttemptContext(context.Background(), 100*time.Millisecond, 2*time.Second)
	defer finish()
	req, _ := http.NewRequestWithContext(ctx, "POST", up.URL, &pacedUpload{left: payload})
	req.ContentLength = int64(len(payload))
	began := time.Now()
	resp, err := up.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	commit()
	if string(out) != "completed" || !bytes.Equal(got, payload) {
		t.Fatal("payload or response changed")
	}
	if time.Since(began) < 100*time.Millisecond {
		t.Fatal("test did not exercise long upload")
	}
}

func TestCodexRequestShapeCacheChangesWithBody(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	missing := []byte(`{"input":[{"type":"function_call_output","output":"unchanged"}]}`)
	linked := []byte(`{"input":[{"type":"function_call_output","call_id":"c","output":"unchanged"}]}`)
	if !cachedAPIWSMissingCallID(c, missing) || !cachedAPIWSMissingCallID(c, missing) {
		t.Fatal("missed missing id")
	}
	if cachedAPIWSMissingCallID(c, linked) {
		t.Fatal("stale cached result")
	}
	if !cachedAPIWSMissingCallID(c, missing) {
		t.Fatal("stale repaired result")
	}
}
func BenchmarkCodexRepeatedShapeCheck(b *testing.B) {
	body := []byte(`{"input":[{"role":"user","content":"` + strings.Repeat("x", 28<<20) + `"}]}`)
	for _, cached := range []bool{false, true} {
		name := "baseline"
		if cached {
			name = "request_cache"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				for i := 0; i < 10; i++ {
					if cached {
						cachedAPIWSMissingCallID(c, body)
					} else {
						apiWSMissingCallID(body)
					}
				}
			}
		})
	}
}
