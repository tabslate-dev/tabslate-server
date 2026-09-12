package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// MaxBodySize caps the request body at n bytes. Handlers that read past the
// limit get an error from the body reader instead of allocating unbounded
// memory. A route further down the chain may wrap the body again with a
// smaller limit, but never a larger one.
func MaxBodySize(n int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, n)
		c.Next()
	}
}
