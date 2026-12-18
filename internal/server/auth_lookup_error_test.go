package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

type unavailableAuthStore struct{ SaaSAdapter }

func (unavailableAuthStore) LookupCtx(context.Context, string) (SaaSTokenInfo, bool, error) {
	return SaaSTokenInfo{}, false, context.DeadlineExceeded
}
func TestBothGatewaysFailClosedOnAuthLookupTimeout(t *testing.T) {
	s := Server{saas: unavailableAuthStore{}}
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		r := gin.New()
		r.POST(path, s.clientAuth(), func(*gin.Context) { t.Fatal("request passed failed authentication") })
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 503 || w.Header().Get("Retry-After") != "" || w.Header().Get("X-Error-Code") != "authentication_temporarily_unavailable" {
			t.Fatalf("%s returned %d %s", path, w.Code, w.Body.String())
		}
	}
}

type canceledAuthStore struct {
	SaaSAdapter
	calls int
}

func (a *canceledAuthStore) LookupCtx(ctx context.Context, _ string) (SaaSTokenInfo, bool, error) {
	a.calls++
	return SaaSTokenInfo{}, false, ctx.Err()
}
func TestClientCancellationStopsAuth(t *testing.T) {
	store := &canceledAuthStore{}
	s := Server{saas: store}
	r := gin.New()
	r.POST("/v1/responses", s.clientAuth(), func(*gin.Context) { t.Fatal("forwarded canceled request") })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 499 || store.calls != 1 {
		t.Fatalf("status=%d lookups=%d", w.Code, store.calls)
	}
}
