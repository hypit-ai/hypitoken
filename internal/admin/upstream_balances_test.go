package admin

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBalanceEndpointsRequireOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	for _, handler := range []gin.HandlerFunc{h.handleBalances, h.handleBalanceRefresh} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		handler(c)
		if w.Code != http.StatusForbidden {
			t.Fatalf("non-admin balance access: %d", w.Code)
		}
	}
}
