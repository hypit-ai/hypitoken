package server

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
)

// rejectUnsupportedClaudeModel distinguishes configured model absence from a
// temporarily unavailable pool. Claude Code uses not_found_error to fall back
// from optional auxiliary models; a 503 instead makes it retry the same model.
func (s *Server) rejectUnsupportedClaudeModel(c *gin.Context, provider, model string, groups []string) bool {
	if auth.NormalizeProvider(provider) != auth.ProviderAnthropic || s.pool == nil ||
		!auth.ClaudeModelUnsupported(s.pool.Status(), groups, model) {
		return false
	}
	c.Header("Cache-Control", "no-store")
	c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
		"type":  "error",
		"error": gin.H{"type": "not_found_error", "message": "The requested model is not available."},
	})
	return true
}
