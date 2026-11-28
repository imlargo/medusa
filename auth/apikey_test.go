package auth_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa/auth"
)

// A client that can only send "Authorization: Bearer" uses its API key
// there, on the same routes users reach with a JWT.
func TestAPIKeysAsBearer(t *testing.T) {
	known := auth.HashAPIKey("bk_key-of-the-engine")
	lookups := 0
	lookup := func(_ context.Context, keyHash string) (auth.Principal, error) {
		lookups++
		if keyHash != known {
			return auth.Principal{}, auth.ErrInvalidAPIKey
		}
		return auth.Principal{Kind: auth.KindService, Subject: "engine"}, nil
	}

	tokens := auth.MustNewJWT[int64](secret)
	token, _ := tokens.Sign(7, time.Now().Add(time.Hour))

	who := func(c *gin.Context) {
		p, _ := auth.PrincipalFrom(c.Request.Context())
		c.String(http.StatusOK, string(p.Kind)+":"+p.Subject+":"+p.Method)
	}

	// The keys come first: with a prefix that is safe, a JWT is not theirs.
	prefixed := auth.Middleware(auth.APIKeys(lookup, auth.AsBearer("bk_")), tokens)
	// Without a prefix every bearer token is a key, so the keys go last.
	anyBearer := auth.Middleware(tokens, auth.APIKeys(lookup, auth.AsBearer("")))
	headerOnly := auth.Middleware(auth.APIKeys(lookup))

	tests := []struct {
		name       string
		middleware gin.HandlerFunc
		header     http.Header
		status     int
		contains   string
		lookups    int
	}{
		{"a key as a bearer token", prefixed, bearer("bk_key-of-the-engine"), http.StatusOK, "service:engine:api_key", 1},
		{"the scheme in any case", prefixed, http.Header{"Authorization": {"bearer bk_key-of-the-engine"}}, http.StatusOK, "service:engine:api_key", 1},
		{"a key in its own header still works", prefixed, http.Header{"X-Api-Key": {"bk_key-of-the-engine"}}, http.StatusOK, "service:engine:api_key", 1},
		{"a wrong key", prefixed, bearer("bk_guess"), http.StatusUnauthorized, auth.ErrInvalidAPIKey.Code(), 1},
		{"a JWT is left to its authenticator, with no lookup", prefixed, bearer(token), http.StatusOK, "user:7:jwt", 0},
		{"a bad JWT is not looked up as a key", prefixed, bearer("nope"), http.StatusUnauthorized, auth.ErrInvalidToken.Code(), 0},
		{"another scheme is no credential", prefixed, http.Header{"Authorization": {"Basic bk_key-of-the-engine"}}, http.StatusUnauthorized, "auth.missing_credentials", 0},
		{"X-API-Key wins over the bearer token", prefixed, http.Header{"X-Api-Key": {"bk_key-of-the-engine"}, "Authorization": {"Bearer bk_guess"}}, http.StatusOK, "service:engine", 1},
		{"without a prefix, a JWT is still tried first", anyBearer, bearer(token), http.StatusOK, "user:7:jwt", 0},
		{"without the option a bearer key is not read", headerOnly, bearer("bk_key-of-the-engine"), http.StatusUnauthorized, "auth.missing_credentials", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookups = 0
			rec := serve(tt.header, tt.middleware, who)

			if rec.Code != tt.status || !strings.Contains(rec.Body.String(), tt.contains) {
				t.Errorf("answer = %d %s, want %d with %q", rec.Code, rec.Body, tt.status, tt.contains)
			}
			if lookups != tt.lookups {
				t.Errorf("lookups = %d, want %d", lookups, tt.lookups)
			}
		})
	}
}
