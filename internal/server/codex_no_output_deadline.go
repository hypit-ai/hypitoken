package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/requestlog"
)

var errCodexNoOutputDeadline = errors.New("gateway no-output deadline exceeded")

func codexNoOutputDeadline(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), errCodexNoOutputDeadline)
}

// Unlike a disconnected client, this caller is still waiting and must receive
// a terminal error. A keepalive may have committed HTTP 200; writeAPIError emits
// a response.failed frame then. Never replay or penalize an account here.
func (s *Server) finishCodexNoOutputDeadline(c *gin.Context, record requestlog.Record) bool {
	if !codexNoOutputDeadline(c.Request.Context()) {
		return false
	}
	if c.GetBool("codex_no_output_deadline_reported") {
		return true
	}
	c.Set("codex_no_output_deadline_reported", true)
	e := APIError{Status: http.StatusGatewayTimeout, Code: "upstream_response_timeout", Message: "The upstream did not produce a response within the gateway deadline. Please retry."}
	if c.Writer.Written() && c.Request.URL.Path == "/v1/responses" {
		payload, _ := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{"status": "failed", "error": map[string]string{"type": "server_error", "code": e.Code, "message": e.Message}}})
		_, _ = c.Writer.WriteString("event: response.failed\ndata: " + string(payload) + "\n\n")
		c.Writer.Flush()
	} else {
		writeAPIError(c, auth.ProviderOpenAI, e)
	}
	record.Status = http.StatusGatewayTimeout
	record.Error = errCodexNoOutputDeadline.Error()
	record.AttemptOnly = false
	s.emitLog(record)
	return true
}
