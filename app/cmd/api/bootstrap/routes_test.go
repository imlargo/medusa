package bootstrap

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/imlargo/ratelimit"
	"github.com/imlargo/sse"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/health"
	"github.com/imlargo/medusa/httperr"
	"github.com/imlargo/medusa/metrics"
	"github.com/imlargo/medusa/ws"

	"github.com/imlargo/medusa/app/internal/config"
	"github.com/imlargo/medusa/app/internal/device"
	"github.com/imlargo/medusa/app/internal/events"
	"github.com/imlargo/medusa/app/internal/mails"
)

// newTestContainer builds a container with only the pieces the router touches,
// so route wiring can be tested without any external dependency.
func newTestContainer(t *testing.T, mutate func(*Container)) *Container {
	t.Helper()

	c := &Container{
		Config: &config.Config{
			Environment: config.EnvDevelopment,
		},
		Logger:          slog.New(slog.DiscardHandler),
		JWT:             auth.MustNewJWT[int64](strings.Repeat("s", 32)),
		HealthService:   health.New(time.Second),
		Events:          sse.NewBroker("events", sse.NewMemoryLog(sse.Retention{For: time.Minute})),
		EventsLifecycle: sse.NewLifecycle(),
		Sockets:         ws.NewHub(slog.New(slog.DiscardHandler)),
	}
	c.Config.Server.Host = "localhost"
	c.Config.Server.Port = 8000
	c.Config.Runtime.RequestTimeout = time.Minute
	c.Config.Runtime.MaxRequestBody = 1 << 20

	c.Handlers = &Handlers{
		Health: health.NewHandler(c.HealthService),
		Events: events.NewHandler(c.Events, c.EventsLifecycle, c.JWT, c.streamTickets(), time.Minute),
		Device: device.NewHandler(c.Sockets, c.socketTickets(), time.Minute),
		// The users of these tests are a number in a token, with no
		// account behind it. The tests of the accounts set the real guard.
		RequireVerifiedEmail: func(c *gin.Context) { c.Next() },
	}

	if mutate != nil {
		mutate(c)
	}

	return c
}

func get(t *testing.T, router *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestProbesAreUnauthenticated(t *testing.T) {
	router := newRouter(newTestContainer(t, nil))

	for _, path := range []string{"/health", "/ready"} {
		if got := get(t, router, path).Code; got != http.StatusOK {
			t.Errorf("GET %s = %d, want %d", path, got, http.StatusOK)
		}
	}
}

func TestRequestIDHeaderIsAlwaysSet(t *testing.T) {
	router := newRouter(newTestContainer(t, nil))

	if got := get(t, router, "/health").Header().Get("X-Request-ID"); got == "" {
		t.Error("X-Request-ID header is empty, want a generated request ID")
	}
}

func TestMetricsEndpointFollowsTheMetricsService(t *testing.T) {
	t.Run("exposed when enabled", func(t *testing.T) {
		router := newRouter(newTestContainer(t, func(c *Container) {
			registry := prometheus.NewRegistry()
			httpMetrics, err := metrics.NewHTTP(registry)
			if err != nil {
				t.Fatalf("NewHTTP() = %v, want nil error", err)
			}
			c.Metrics = httpMetrics
			c.MetricsRegistry = registry
		}))

		if got := get(t, router, "/metrics").Code; got != http.StatusOK {
			t.Errorf("GET /metrics = %d, want %d", got, http.StatusOK)
		}
	})

	t.Run("absent when disabled", func(t *testing.T) {
		router := newRouter(newTestContainer(t, nil))

		if got := get(t, router, "/metrics").Code; got != http.StatusNotFound {
			t.Errorf("GET /metrics = %d, want %d", got, http.StatusNotFound)
		}
	})
}

// A rejected request is an RFC 9457 problem carrying the stable code.
func TestProtectedRoutesRequireAToken(t *testing.T) {
	router := newRouter(newTestContainer(t, nil))

	rec := get(t, router, "/v1/auth/user")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /v1/auth/user = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
	if got := rec.Header().Get("Content-Type"); got != httperr.ContentType {
		t.Errorf("Content-Type = %q, want %q", got, httperr.ContentType)
	}
	if want := `"code":"` + medusa.ErrMissingCredentials.Code() + `"`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("body = %s, want %s", rec.Body, want)
	}
}

// The rate limiter guards the whole /v1 group, so it must reject a client before
// authentication even runs: unauthenticated endpoints are the ones most in need
// of throttling.
func TestRateLimiterRunsBeforeAuthentication(t *testing.T) {
	router := newRouter(newTestContainer(t, func(c *Container) {
		rl, err := ratelimit.NewWith(ratelimit.Config{
			Identity: ratelimit.FromSubject(),
			Rules: []ratelimit.Rule{
				{Quota: ratelimit.PerMinute(1), Key: ratelimit.ByIdentity()},
			},
		})
		if err != nil {
			t.Fatalf("build rate limiter: %v", err)
		}
		c.RateLimiter = rl
	}))

	if got := get(t, router, "/v1/auth/user").Code; got != http.StatusUnauthorized {
		t.Fatalf("first request = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := get(t, router, "/v1/auth/user").Code; got != http.StatusTooManyRequests {
		t.Errorf("second request = %d, want %d", got, http.StatusTooManyRequests)
	}
}

func TestGinModeFollowsEnvironment(t *testing.T) {
	tests := map[config.Environment]string{
		config.EnvDevelopment: gin.DebugMode,
		config.EnvStaging:     gin.DebugMode,
		config.EnvProduction:  gin.ReleaseMode,
	}

	for environment, want := range tests {
		c := newTestContainer(t, func(c *Container) { c.Config.Environment = environment })
		if got := ginMode(c); got != want {
			t.Errorf("ginMode(%q) = %q, want %q", environment, got, want)
		}
	}
}

// A metrics service can be built more than once in a process now that the
// registry is injected. With the global default registry this panicked.
func TestMetricsCanBeBuiltTwice(t *testing.T) {
	for i := range 2 {
		if _, err := metrics.NewHTTP(prometheus.NewRegistry()); err != nil {
			t.Fatalf("build %d = %v, want nil error", i, err)
		}
	}
}

func TestEventStreamRequiresAToken(t *testing.T) {
	router := newRouter(newTestContainer(t, nil))

	if got := get(t, router, "/v1/events").Code; got != http.StatusUnauthorized {
		t.Errorf("GET /v1/events = %d, want %d", got, http.StatusUnauthorized)
	}
}

// Shutdown drains SSE streams before the HTTP server stops. With nothing open it
// has to return immediately: an unnecessary wait here is added to every deploy.
func TestDrainEventStreamsIsImmediateWhenIdle(t *testing.T) {
	c := newTestContainer(t, nil)

	start := time.Now()
	if err := c.DrainEventStreams(context.Background()); err != nil {
		t.Fatalf("DrainEventStreams() = %v, want nil", err)
	}

	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("drain took %s with no open streams, want it to return immediately", elapsed)
	}
}

func TestDrainEventStreamsWithoutALifecycle(t *testing.T) {
	c := newTestContainer(t, func(c *Container) { c.EventsLifecycle = nil })

	if err := c.DrainEventStreams(context.Background()); err != nil {
		t.Errorf("DrainEventStreams() = %v, want nil when no lifecycle is configured", err)
	}
}

// The banner is where an operator sees whether docs are exposed, so it has to
// tell the truth rather than always printing a URL.
func TestBannerReportsWhetherDocsAreServed(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		want    string
	}{
		{"enabled shows the url", true, "/docs"},
		{"disabled says so", false, "disabled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestContainer(t, func(c *Container) {
				c.Config.Runtime.DocsEnabled = tt.enabled
			})

			var out strings.Builder
			printBanner(&out, "medusa-api", c.Config)

			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("banner = %q, want it to contain %q", out.String(), tt.want)
			}
		})
	}
}

// Docs must not be registered at all when disabled; a banner that says
// "disabled" while /docs still answers would be worse than no gate.
func TestDocsRoutesFollowTheConfig(t *testing.T) {
	tests := map[bool]int{true: http.StatusOK, false: http.StatusNotFound}

	for enabled, want := range tests {
		router := newRouter(newTestContainer(t, func(c *Container) {
			c.Config.Runtime.DocsEnabled = enabled
		}))

		for _, path := range []string{"/docs", "/openapi.json"} {
			if got := get(t, router, path).Code; got != want {
				t.Errorf("DocsEnabled=%v: GET %s = %d, want %d", enabled, path, got, want)
			}
		}
	}
}

// The document is built from the routes as they are registered, so it can
// be checked like any other behavior: what guards a route is what the
// document says guards it.
func TestTheContractDocumentsTheRoutesAndTheirSecurity(t *testing.T) {
	router := newRouter(newTestContainer(t, func(c *Container) { c.Config.Runtime.DocsEnabled = true }))

	rec := get(t, router, "/openapi.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d", rec.Code)
	}
	document := rec.Body.String()

	for _, path := range []string{"/v1/auth/register", "/v1/auth/login", "/v1/auth/refresh", "/v1/auth/logout", "/v1/auth/password/forgot", "/v1/auth/password/reset", "/v1/auth/email/verify", "/v1/auth/email/verification", "/v1/auth/user", "/v1/events", "/v1/events/publish"} {
		if !strings.Contains(document, `"`+path+`"`) {
			t.Errorf("the document does not list %s", path)
		}
	}
	for _, code := range []string{"user.email_taken", "account.invalid_credentials", "auth.invalid_refresh_token"} {
		if !strings.Contains(document, code) {
			t.Errorf("the document does not name the error %s", code)
		}
	}
	if !strings.Contains(document, "bearerAuth") {
		t.Error("the document declares no bearer security for the protected routes")
	}
}

// CI compares the document of a pull request with its base's, built by
// cmd/openapi with nothing running. It has to be the document the API
// serves, or the comparison is of something no client reads.
func TestTheDocumentBuiltWithoutTheAPIIsTheOneItServes(t *testing.T) {
	router := newRouter(newTestContainer(t, func(c *Container) { c.Config.Runtime.DocsEnabled = true }))
	rec := get(t, router, "/openapi.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json = %d", rec.Code)
	}
	var served any
	if err := json.Unmarshal(rec.Body.Bytes(), &served); err != nil {
		t.Fatalf("the served document is not JSON: %v", err)
	}

	built, err := OpenAPI()
	if err != nil {
		t.Fatalf("OpenAPI() = %v", err)
	}
	var standalone any
	if err := json.Unmarshal(built, &standalone); err != nil {
		t.Fatalf("the built document is not JSON: %v", err)
	}
	if !reflect.DeepEqual(standalone, served) {
		t.Errorf("the document built without the API differs from the one it serves:\nbuilt:  %s\nserved: %s", built, rec.Body)
	}
}

// The preview shows every mail the app sends: it is served in development
// and nowhere else.
func TestMailPreviewIsServedOnlyInDevelopment(t *testing.T) {
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}

	development := newRouter(newTestContainer(t, func(c *Container) { c.MailTemplates = templates }))
	rec := get(t, development, mailPreviewPath+"?template="+mails.Welcome.Name)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "You signed up as "+mails.Welcome.Sample.Email) {
		t.Errorf("the preview in development = %d %s, want the welcome with its sample", rec.Code, rec.Body.String())
	}

	production := newRouter(newTestContainer(t, func(c *Container) {
		c.MailTemplates = templates
		c.Config.Environment = config.EnvProduction
	}))
	if got := get(t, production, mailPreviewPath).Code; got != http.StatusNotFound {
		t.Errorf("the preview in production = %d, want %d", got, http.StatusNotFound)
	}
}
