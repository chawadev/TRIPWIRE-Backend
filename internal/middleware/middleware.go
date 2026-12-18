// Package middleware holds cross-cutting HTTP middleware applied to every
// request: structured request logging and CORS.
package middleware

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/util"
)

// Logger emits one structured log line per request: method, path, status,
// latency. Runs after the handler so the status code is known.
func Logger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		util.Info("http request",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"latency_ms", time.Since(start).Milliseconds(),
			"client_ip", c.ClientIP(),
		)
	}
}

// CORS is a minimal CORS middleware for local development, where the Vite
// frontend runs on a different port. Tighten this for production.
func CORS() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Origin, Content-Type, Authorization, X-Tripwire-Secret, X-Forge-Cloud-Id, X-Forge-Installation-Id, X-Forge-Site-Url, X-Forge-Site-Name, X-Dev-Tenant-Id")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
