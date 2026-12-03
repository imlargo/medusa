package middleware

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// unmatchedRoute labels requests no route matched. Labeling them with the raw
// URL path would let any client mint a new time series per request.
const unmatchedRoute = "unmatched"

// MetricsRecorder receives one observation per request. metrics.HTTP
// implements it.
type MetricsRecorder interface {
	RecordHTTPRequest(method, path, status string)
	RecordHTTPDuration(method, path, status string, duration time.Duration)
}

// Metrics records a count and a duration for every request, labeled by
// method, route template and status. Server-sent event streams, websocket
// upgrades and OPTIONS preflights are skipped: a connection that stays open
// for hours is not a request that took hours.
func Metrics(recorder MetricsRecorder) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("Accept") == eventStream || isWebsocketUpgrade(c.Request) || c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}

		start := time.Now()

		c.Next()

		duration := time.Since(start)
		method := c.Request.Method
		status := strconv.Itoa(c.Writer.Status())

		path := c.FullPath()
		if path == "" {
			path = unmatchedRoute
		}

		recorder.RecordHTTPRequest(method, path, status)
		recorder.RecordHTTPDuration(method, path, status, duration)
	}
}

// isWebsocketUpgrade reports whether r asks to become a websocket.
func isWebsocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}
