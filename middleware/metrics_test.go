package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa/middleware"
)

// recorder keeps the requests Metrics observed, by route.
type recorder struct{ requests []string }

func (r *recorder) RecordHTTPRequest(method, path, status string) {
	r.requests = append(r.requests, method+" "+path+" "+status)
}

func (r *recorder) RecordHTTPDuration(string, string, string, time.Duration) {}

// A connection that stays open is not a request: its hours would land in the
// latency of the route that opened it.
func TestMetricsSkipsConnectionsThatStayOpen(t *testing.T) {
	seen := &recorder{}
	router := gin.New()
	router.Use(middleware.Metrics(seen))
	router.GET("/things/:id", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	requests := map[string]http.Header{
		"an ordinary request": nil,
		"an event stream":     {"Accept": {"text/event-stream"}},
		"a websocket upgrade": {"Connection": {"Upgrade"}, "Upgrade": {"WebSocket"}},
	}
	for _, header := range requests {
		req := httptest.NewRequest(http.MethodGet, "/things/7", nil)
		for name, values := range header {
			req.Header[name] = values
		}
		router.ServeHTTP(httptest.NewRecorder(), req)
	}
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodOptions, "/things/7", nil))

	if len(seen.requests) != 1 || seen.requests[0] != "GET /things/:id 204" {
		t.Errorf("recorded %q, want only the ordinary request, by its route", seen.requests)
	}
}
