package config

import (
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/storage"
)

// validEnv is the smallest environment that loads successfully.
func validEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envDatabaseURL, "postgres://user:pass@localhost:5432/medusa")
	t.Setenv(envJWTSecret, strings.Repeat("s", minJWTSecretLength))
	// Only development starts without a mail server.
	t.Setenv(envMailURL, "smtp://localhost:1025")
	t.Setenv(envMailFrom, "no-reply@example.com")
	// Nor with links that would carry a token over plain http.
	t.Setenv(envFrontendURL, "https://app.example.com")
}

// The secret the config refuses outside development is the one .env.example
// ships. If the file changes and the constant does not, the public secret
// would be accepted in production.
func TestTheExampleSecretIsTheOneOfTheEnvExample(t *testing.T) {
	example, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	if want := envJWTSecret + "=" + exampleJWTSecret + "\n"; !strings.Contains(string(example), "\n"+want) {
		t.Errorf(".env.example does not set %q; keep it and exampleJWTSecret equal", strings.TrimSpace(want))
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error", err)
	}

	if cfg.Environment != EnvDevelopment {
		t.Errorf("Environment = %q, want %q", cfg.Environment, EnvDevelopment)
	}
	if cfg.Server.Host != defaultHost || cfg.Server.Port != defaultPort {
		t.Errorf("Server = %s:%d, want %s:%d", cfg.Server.Host, cfg.Server.Port, defaultHost, defaultPort)
	}
	if cfg.Auth.TokenExpiration != defaultTokenExpiration {
		t.Errorf("TokenExpiration = %s, want %s", cfg.Auth.TokenExpiration, defaultTokenExpiration)
	}
	if cfg.Redis.Enabled() {
		t.Error("Redis.Enabled() = true, want false when REDIS_URL is unset")
	}
	if cfg.Storage.Enabled() {
		t.Error("Storage.Enabled() = true, want false when no bucket is configured")
	}
	if !cfg.RateLimiter.Enabled {
		t.Error("RateLimiter.Enabled = false, want the default true")
	}
}

func TestLoadParsesDurationsAndLists(t *testing.T) {
	validEnv(t)
	t.Setenv(envJWTTokenExpiration, "30m")
	t.Setenv(envJWTRefreshExpiration, "168h")
	t.Setenv(envRateLimiterTimeFrame, "1h30m")
	t.Setenv(envCORSAllowedOrigins, " https://a.dev , ,https://b.dev ")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error", err)
	}

	if got, want := cfg.Auth.TokenExpiration, 30*time.Minute; got != want {
		t.Errorf("TokenExpiration = %s, want %s", got, want)
	}
	if got, want := cfg.Auth.RefreshExpiration, 168*time.Hour; got != want {
		t.Errorf("RefreshExpiration = %s, want %s", got, want)
	}
	if got, want := cfg.RateLimiter.TimeFrame, 90*time.Minute; got != want {
		t.Errorf("RateLimiter.TimeFrame = %s, want %s", got, want)
	}

	want := []string{"https://a.dev", "https://b.dev"}
	if got := cfg.CORS.AllowedOrigins; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("CORS.AllowedOrigins = %q, want %q", got, want)
	}
}

func TestLoadReadsStorage(t *testing.T) {
	validEnv(t)
	t.Setenv(envStorageBucketName, "assets")
	t.Setenv(envStorageAccountID, "account")
	t.Setenv(envStorageAccessKeyID, "key")
	t.Setenv(envStorageSecretAccessKey, "secret")
	t.Setenv(envStorageUsePublicURL, "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error", err)
	}

	if !cfg.Storage.Enabled() {
		t.Fatal("Storage.Enabled() = false, want true")
	}
	if cfg.Storage.Provider != storage.ProviderR2 {
		t.Errorf("Storage.Provider = %q, want %q", cfg.Storage.Provider, storage.ProviderR2)
	}
	if cfg.Storage.BucketName != "assets" || !cfg.Storage.UsePublicURL {
		t.Errorf("Storage = %+v, want bucket %q with public URLs", cfg.Storage.Config, "assets")
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "missing required variables",
			env:     map[string]string{},
			wantErr: envDatabaseURL + " is required",
		},
		{
			name:    "malformed port",
			env:     map[string]string{envPort: "eight thousand"},
			wantErr: "not a valid integer",
		},
		{
			name:    "port out of range",
			env:     map[string]string{envPort: "70000"},
			wantErr: "out of the valid port range",
		},
		{
			name:    "malformed duration",
			env:     map[string]string{envJWTTokenExpiration: "15"},
			wantErr: "not a valid duration",
		},
		{
			name:    "refresh shorter than access token",
			env:     map[string]string{envJWTTokenExpiration: "24h", envJWTRefreshExpiration: "1h"},
			wantErr: "must be longer than",
		},
		{
			name:    "unknown environment",
			env:     map[string]string{envAppEnv: "prod"},
			wantErr: "unknown environment",
		},
		{
			name:    "weak secret in production",
			env:     map[string]string{envAppEnv: "production", envJWTSecret: "short"},
			wantErr: envJWTSecret + ": must be at least",
		},
		{
			name:    "nothing to sign the access tokens with",
			env:     map[string]string{envJWTSecret: ""},
			wantErr: envJWTPrivateKeys + " or " + envJWTSecret + ": one of them is required",
		},
		{
			name:    "production without a mail server",
			env:     map[string]string{envAppEnv: "production", envMailURL: ""},
			wantErr: envMailURL + ": required in production",
		},
		{
			name:    "the secret of .env.example in production",
			env:     map[string]string{envAppEnv: "production", envJWTSecret: exampleJWTSecret},
			wantErr: envJWTSecret + ": is the value of .env.example",
		},
		{
			name:    "the secret of .env.example in staging",
			env:     map[string]string{envAppEnv: "staging", envJWTSecret: exampleJWTSecret},
			wantErr: envJWTSecret + ": is the value of .env.example",
		},
		{
			name:    "mail in the clear in production",
			env:     map[string]string{envAppEnv: "production", envMailWithoutTLS: "true"},
			wantErr: envMailWithoutTLS + ": mail cannot be sent in the clear",
		},
		{
			name:    "mail in the clear in staging",
			env:     map[string]string{envAppEnv: "staging", envMailWithoutTLS: "true"},
			wantErr: envMailWithoutTLS + ": mail cannot be sent in the clear",
		},
		{
			name:    "a frontend that is not a URL",
			env:     map[string]string{envFrontendURL: "app.example.com"},
			wantErr: envFrontendURL + ": must be an http or https URL",
		},
		{
			name:    "staging without a mail server",
			env:     map[string]string{envAppEnv: "staging", envMailURL: ""},
			wantErr: envMailURL + ": required in staging",
		},
		{
			name:    "a frontend with an empty query",
			env:     map[string]string{envFrontendURL: "https://app.example.com?"},
			wantErr: envFrontendURL + ": must have no credentials, no query",
		},
		{
			name:    "a frontend with a query",
			env:     map[string]string{envFrontendURL: "https://app.example.com/?next=x"},
			wantErr: envFrontendURL + ": must have no credentials, no query",
		},
		{
			name:    "a frontend over plain http in production",
			env:     map[string]string{envAppEnv: "production", envFrontendURL: "http://app.example.com"},
			wantErr: envFrontendURL + ": must be an https URL",
		},
		{
			name:    "mail server without a sender",
			env:     map[string]string{envMailFrom: ""},
			wantErr: envMailFrom + ": required when",
		},
		{
			name:    "rate limiter without requests",
			env:     map[string]string{envRateLimiterRequests: "0"},
			wantErr: envRateLimiterRequests + ": must be positive",
		},
		{
			name:    "storage credentials without bucket",
			env:     map[string]string{envStorageAccountID: "account"},
			wantErr: envStorageBucketName + " is required",
		},
		{
			name:    "storage bucket without credentials",
			env:     map[string]string{envStorageBucketName: "assets"},
			wantErr: "storage is configured but",
		},
		{
			name:    "unsupported storage provider",
			env:     map[string]string{envStorageProvider: "gcs", envStorageBucketName: "assets"},
			wantErr: "unsupported provider",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name != "missing required variables" {
				validEnv(t)
			}
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			_, err := Load()
			if err == nil {
				t.Fatal("Load() = nil error, want a validation failure")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Load() error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestSignInProvidersAreOffUntilConfigured(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Providers.Enabled() {
		t.Error("Providers.Enabled() = true, want false with no client ID set")
	}

	t.Setenv(envPublicURL, "https://api.example.com/")
	t.Setenv(envGitHubClientID, "the-id")
	t.Setenv(envGitHubClientSecret, "the-secret")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with GitHub configured = %v", err)
	}
	if !cfg.Providers.GitHub.Enabled() || cfg.Providers.Google.Enabled() || cfg.Providers.Microsoft.Enabled() {
		t.Errorf("Providers = %+v, want GitHub alone", cfg.Providers)
	}
	if cfg.Providers.PublicURL != "https://api.example.com" {
		t.Errorf("PublicURL = %q, want it without the trailing slash", cfg.Providers.PublicURL)
	}
}

func TestSignInProvidersAreValidated(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "a client ID without its secret",
			env:     map[string]string{envPublicURL: "https://api.example.com", envGoogleClientID: "id"},
			wantErr: envGoogleClientSecret + ": required",
		},
		{
			name:    "a secret without its client ID",
			env:     map[string]string{envGitHubClientSecret: "secret"},
			wantErr: envGitHubClientID + ": required",
		},
		{
			name:    "microsoft without a tenant",
			env:     map[string]string{envPublicURL: "https://api.example.com", envMicrosoftClientID: "id", envMicrosoftClientSecret: "secret"},
			wantErr: envMicrosoftTenant + ": required",
		},
		{
			name:    "a provider without the public URL",
			env:     map[string]string{envGoogleClientID: "id", envGoogleClientSecret: "secret"},
			wantErr: envPublicURL + ": required",
		},
		{
			name:    "a public URL with a query",
			env:     map[string]string{envPublicURL: "https://api.example.com?x=1", envGoogleClientID: "id", envGoogleClientSecret: "secret"},
			wantErr: envPublicURL + ": must be a scheme and a host only",
		},
		{
			// The sign-in cookie is sent to /v1/auth/providers, which a
			// path in front of the routes would not match.
			name:    "a public URL with a path",
			env:     map[string]string{envPublicURL: "https://example.com/api", envGoogleClientID: "id", envGoogleClientSecret: "secret"},
			wantErr: envPublicURL + ": must be a scheme and a host only",
		},
		{
			name:    "plain http outside development",
			env:     map[string]string{envAppEnv: string(EnvStaging), envPublicURL: "http://api.example.com", envGoogleClientID: "id", envGoogleClientSecret: "secret"},
			wantErr: envPublicURL + ": must be an https URL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validEnv(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Load() = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	validEnv(t)
	t.Setenv(envPort, "not-a-port")
	t.Setenv(envRateLimiterEnabled, "maybe")
	t.Setenv(envAppEnv, "prod")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() = nil error, want a validation failure")
	}

	for _, want := range []string{envPort, envRateLimiterEnabled, envAppEnv} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Load() error = %q, want it to mention %s", err, want)
		}
	}
}

func TestEnvironmentPredicates(t *testing.T) {
	tests := []struct {
		env                            Environment
		valid, production, development bool
	}{
		{EnvDevelopment, true, false, true},
		{EnvStaging, true, false, false},
		{EnvProduction, true, true, false},
		{Environment("prod"), false, false, false},
	}

	for _, tt := range tests {
		t.Run(string(tt.env), func(t *testing.T) {
			if got := tt.env.IsValid(); got != tt.valid {
				t.Errorf("IsValid() = %v, want %v", got, tt.valid)
			}
			if got := tt.env.IsProduction(); got != tt.production {
				t.Errorf("IsProduction() = %v, want %v", got, tt.production)
			}
			if got := tt.env.IsDevelopment(); got != tt.development {
				t.Errorf("IsDevelopment() = %v, want %v", got, tt.development)
			}
		})
	}
}

// Docs default to off in production: publishing the whole API surface should be
// a decision, not something an environment variable forgets to turn off.
func TestDocsDefaultOffInProductionOnly(t *testing.T) {
	tests := map[string]bool{
		"development": true,
		"staging":     true,
		"production":  false,
	}

	for environment, want := range tests {
		t.Run(environment, func(t *testing.T) {
			validEnv(t)
			t.Setenv(envAppEnv, environment)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() = %v, want nil error", err)
			}
			if got := cfg.Runtime.DocsEnabled; got != want {
				t.Errorf("DocsEnabled = %v, want %v in %s", got, want, environment)
			}
		})
	}
}

func TestDocsCanBeForcedOnInProduction(t *testing.T) {
	validEnv(t)
	t.Setenv(envAppEnv, "production")
	t.Setenv(envDocsEnabled, "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error", err)
	}
	if !cfg.Runtime.DocsEnabled {
		t.Error("DocsEnabled = false, want an explicit DOCS_ENABLED=true to win")
	}
}

// The two shutdown phases are sequential, so their budgets have to add up to the
// total rather than each being it. Exceeding the total means the orchestrator
// SIGKILLs the process mid-drain.
func TestShutdownBudgetIsSplitNotDuplicated(t *testing.T) {
	validEnv(t)
	t.Setenv(envShutdownTimeout, "30s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error", err)
	}

	runtime := cfg.Runtime
	drain := runtime.DrainTimeout()
	server := runtime.ServerShutdownTimeout()

	if drain <= 0 {
		t.Errorf("DrainTimeout() = %s, want a positive slice", drain)
	}
	if server <= 0 {
		t.Errorf("ServerShutdownTimeout() = %s, want a positive slice", server)
	}
	if total := drain + server; total != runtime.ShutdownTimeout {
		t.Errorf("drain (%s) + server (%s) = %s, want exactly %s", drain, server, total, runtime.ShutdownTimeout)
	}
}

func TestRuntimeDefaults(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error", err)
	}

	if cfg.Runtime.ShutdownTimeout != defaultShutdownTimeout {
		t.Errorf("ShutdownTimeout = %s, want %s", cfg.Runtime.ShutdownTimeout, defaultShutdownTimeout)
	}
	if cfg.Runtime.MaxRequestBody != defaultMaxRequestBody {
		t.Errorf("MaxRequestBody = %d, want %d", cfg.Runtime.MaxRequestBody, defaultMaxRequestBody)
	}
}

func TestRuntimeValidation(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"non-positive shutdown", map[string]string{envShutdownTimeout: "0s"}, envShutdownTimeout + ": must be positive"},
		{"non-positive body cap", map[string]string{envMaxRequestBody: "0"}, envMaxRequestBody + ": must be positive"},
		{"negative drain delay", map[string]string{envDrainDelay: "-1s"}, envDrainDelay + ": must not be negative"},
		{"non-positive request timeout", map[string]string{envRequestTimeout: "0s"}, envRequestTimeout + ": must be positive"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validEnv(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			_, err := Load()
			if err == nil {
				t.Fatal("Load() = nil error, want a validation failure")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Load() error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestRateLimiterTrustedProxiesAreValidated. A malformed CIDR would be dropped
// silently and the proxy it described would stop being trusted, which changes
// which address gets counted. That has to fail at startup.
func TestRateLimiterTrustedProxiesAreValidated(t *testing.T) {
	cases := []struct {
		value   string
		wantErr bool
	}{
		{"", false},
		{"10.0.0.0/8", false},
		{"10.0.0.0/8,172.16.0.0/12, 192.168.0.0/16", false},
		{"::1/128", false},
		{"10.0.0.1", true},    // an address, not a block
		{"10.0.0.0/33", true}, // out of range
		{"not-a-cidr", true},  // nonsense
		{"10.0.0.0/8,garbage", true},
	}

	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			validEnv(t)
			t.Setenv(envRateLimiterEnabled, "true")
			t.Setenv(envRateLimiterTrustedProxies, tc.value)

			cfg, err := Load()
			switch {
			case tc.wantErr && err == nil:
				t.Fatalf("%q was accepted as a trusted proxy list", tc.value)
			case !tc.wantErr && err != nil:
				t.Fatalf("%q was rejected: %v", tc.value, err)
			case err != nil:
				if !strings.Contains(err.Error(), "RATE_LIMITER_TRUSTED_PROXIES") {
					t.Errorf("the error does not name the offending variable: %v", err)
				}
				return
			}
			for _, cidr := range cfg.RateLimiter.TrustedProxies {
				if _, perr := netip.ParsePrefix(cidr); perr != nil {
					t.Errorf("Load returned an unparseable prefix %q", cidr)
				}
			}
		})
	}
}

// TestRateLimiterQuotasAreValidated for the same reason: a quota of zero is a
// limiter that refuses everything, and finding that out from production traffic
// is the expensive way.
func TestRateLimiterQuotasAreValidated(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"defaults", map[string]string{envRateLimiterEnabled: "true"}, false},
		{"zero requests", map[string]string{envRateLimiterEnabled: "true", envRateLimiterRequests: "0"}, true},
		{"negative requests", map[string]string{envRateLimiterEnabled: "true", envRateLimiterRequests: "-5"}, true},
		{"zero auth requests", map[string]string{envRateLimiterEnabled: "true", envRateLimiterAuthRequests: "0"}, true},
		{"disabled, nothing checked", map[string]string{envRateLimiterEnabled: "false", envRateLimiterRequests: "0"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			validEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if tc.wantErr != (err != nil) {
				t.Fatalf("wantErr=%v, got %v", tc.wantErr, err)
			}
		})
	}
}

// The migrate step runs before the API and must not need its secrets.
func TestLoadDatabaseNeedsOnlyTheDatabaseURL(t *testing.T) {
	t.Setenv(envDatabaseURL, "postgres://u:p@localhost/db")
	t.Setenv(envJWTSecret, "")

	db, err := LoadDatabase()
	if err != nil {
		t.Fatalf("LoadDatabase() = %v, want nil without JWT_SECRET", err)
	}
	if db.URL != "postgres://u:p@localhost/db" {
		t.Errorf("URL = %q", db.URL)
	}

	t.Setenv(envDatabaseURL, "")
	if _, err := LoadDatabase(); err == nil {
		t.Error("LoadDatabase() = nil, want an error without DATABASE_URL")
	}
}

// Private keys are enough to sign: the secret is only needed without them.
// A PEM written on one line, with \n for its line breaks, is read as written.
func TestPrivateKeysReplaceTheSecret(t *testing.T) {
	validEnv(t)
	t.Setenv(envJWTSecret, "")
	t.Setenv(envJWTPrivateKeys, `-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIA==\n-----END PRIVATE KEY-----`)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil error with private keys and no secret", err)
	}
	if want := "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIA==\n-----END PRIVATE KEY-----"; cfg.Auth.JwtPrivateKeys != want {
		t.Errorf("JwtPrivateKeys = %q, want %q", cfg.Auth.JwtPrivateKeys, want)
	}
}

// The queue admin is off without a token, and a token short enough to guess
// stops the start: it is the only thing between the network and the queue.
func TestTheQueueAdminTokenIsOptionalAndLong(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil without %s", err, envQueueAdminToken)
	}
	if cfg.Server.QueueAdminToken != "" {
		t.Fatalf("the token = %q, want none", cfg.Server.QueueAdminToken)
	}

	long := strings.Repeat("t", 32)
	t.Setenv(envQueueAdminToken, long)
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil with a token of 32 characters", err)
	}
	if cfg.Server.QueueAdminToken != long {
		t.Fatalf("the token = %q, want %q", cfg.Server.QueueAdminToken, long)
	}

	t.Setenv(envQueueAdminToken, strings.Repeat("t", 31))
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), envQueueAdminToken) {
		t.Errorf("Load() = %v, want an error that names %s", err, envQueueAdminToken)
	}
}

// The admin listener is off by default and never shares the API's port;
// readiness tolerates a short failure unless told not to.
func TestTheAdminPortAndTheReadinessGrace(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Server.AdminPort != 0 || cfg.Runtime.ReadinessGrace != 15*time.Second {
		t.Errorf("defaults: admin port %d, grace %s, want no admin port and 15s", cfg.Server.AdminPort, cfg.Runtime.ReadinessGrace)
	}

	t.Setenv(envAdminPort, "9090")
	t.Setenv(envReadinessGrace, "0s")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Server.AdminPort != 9090 || cfg.Runtime.ReadinessGrace != 0 {
		t.Errorf("admin port %d, grace %s, want 9090 and none", cfg.Server.AdminPort, cfg.Runtime.ReadinessGrace)
	}

	for _, tt := range []struct{ name, port, admin, grace, wantErr string }{
		{"the API's own port", "8000", "8000", "15s", envAdminPort + ": 8000 is the port of the API"},
		{"a port out of range", "8000", "70000", "15s", envAdminPort + ": 70000 is out of the valid port range"},
		{"a negative grace", "8000", "9090", "-1s", envReadinessGrace + ": must not be negative"},
	} {
		t.Setenv(envPort, tt.port)
		t.Setenv(envAdminPort, tt.admin)
		t.Setenv(envReadinessGrace, tt.grace)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("Load() with %s = %v, want an error with %q", tt.name, err, tt.wantErr)
		}
	}
}

// The clock jobs read their times in UTC unless the deployment names a
// place, and a name nobody knows stops the process at startup.
func TestTheScheduleTimeZone(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Runtime.ScheduleZone != time.UTC {
		t.Errorf("the schedule zone is %s by default, want UTC", cfg.Runtime.ScheduleZone)
	}

	t.Setenv(envScheduleZone, "Europe/Madrid")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Runtime.ScheduleZone.String() != "Europe/Madrid" {
		t.Errorf("the schedule zone is %s, want Europe/Madrid", cfg.Runtime.ScheduleZone)
	}

	t.Setenv(envScheduleZone, "Mars/Olympus_Mons")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), envScheduleZone) {
		t.Errorf("Load() with an unknown zone = %v, want an error that names %s", err, envScheduleZone)
	}
}

// The websockets are shared through Postgres only when the deployment asks
// for it, and a name that is not a backplane stops the process.
func TestTheSocketBackplane(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Runtime.SocketBackplane != "" {
		t.Errorf("the socket backplane is %q by default, want none", cfg.Runtime.SocketBackplane)
	}

	t.Setenv(envSocketBackplane, SocketBackplanePostgres)
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with postgres = %v", err)
	}
	if cfg.Runtime.SocketBackplane != SocketBackplanePostgres {
		t.Errorf("the socket backplane is %q, want %q", cfg.Runtime.SocketBackplane, SocketBackplanePostgres)
	}

	t.Setenv(envSocketBackplane, "kafka")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), envSocketBackplane) {
		t.Errorf("Load() with an unknown backplane = %v, want an error that names %s", err, envSocketBackplane)
	}
}

func TestTheTicketStore(t *testing.T) {
	validEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.Runtime.TicketStore != "" {
		t.Errorf("the ticket store is %q by default, want none", cfg.Runtime.TicketStore)
	}

	t.Setenv(envTicketStore, TicketStorePostgres)
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with postgres = %v", err)
	}
	if cfg.Runtime.TicketStore != TicketStorePostgres {
		t.Errorf("the ticket store is %q, want %q", cfg.Runtime.TicketStore, TicketStorePostgres)
	}

	t.Setenv(envTicketStore, "memcached")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), envTicketStore) {
		t.Errorf("Load() with an unknown store = %v, want an error that names %s", err, envTicketStore)
	}
}
