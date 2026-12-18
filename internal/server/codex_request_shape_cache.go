package server

import "github.com/gin-gonic/gin"

// Request transforms return new slices; they do not edit their input. Reuse
// structural checks only for that exact immutable slice. A repaired body gets
// a new check, and nothing is cached between requests or clients.
type codexMissingCallCache struct {
	body    []byte
	missing bool
}

func cachedAPIWSMissingCallID(c *gin.Context, body []byte) bool {
	const key = "codex_missing_call_shape"
	if v, ok := c.Get(key); ok {
		cached := v.(codexMissingCallCache)
		if len(body) == len(cached.body) && (len(body) == 0 || &body[0] == &cached.body[0]) {
			return cached.missing
		}
	}
	missing := apiWSMissingCallID(body)
	c.Set(key, codexMissingCallCache{body: body, missing: missing})
	return missing
}

func sameCodexBody(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}
