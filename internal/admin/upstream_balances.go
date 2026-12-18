package admin

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/CPA-Claude/internal/upstreambalance"
)

func (h *Handler) SetBalanceMonitor(m *upstreambalance.Monitor) { h.balances = m }
func (h *Handler) handleBalances(c *gin.Context) {
	if !c.GetBool(ctxKeyPrivileged) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin required"})
		return
	}
	if h.balances == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "balance monitor disabled"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"channels": h.balances.List()})
}
func (h *Handler) handleBalanceRefresh(c *gin.Context) {
	if !c.GetBool(ctxKeyPrivileged) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin required"})
		return
	}
	if h.balances == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "balance monitor disabled"})
		return
	}
	if h.pool.FindByID(c.Param("id")) == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "credential not found"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	h.balances.Refresh(ctx, c.Param("id"))
	c.JSON(http.StatusOK, gin.H{"channels": h.balances.List()})
}
