package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/imlargo/medusa/apperr"
)

// ErrInvalidAPIKey: the request carries an API key that matches no client.
var ErrInvalidAPIKey = apperr.Unauthenticated("auth.invalid_api_key", "invalid API key")

// apiKeyHeader carries the key APIKeys reads.
const apiKeyHeader = "X-API-Key" //nolint:gosec // G101: a header name, not a credential

// APIKeyLookup finds the client an API key belongs to, given the key's hash
// (see [HashAPIKey]), and returns it as a [Principal], usually a
// [KindService] with the client's ID and scopes. It returns
// [ErrInvalidAPIKey] when no client has that key.
type APIKeyLookup func(ctx context.Context, keyHash string) (Principal, error)

// APIKeyOption configures [APIKeys].
type APIKeyOption func(*apiKeyOptions)

type apiKeyOptions struct {
	bearer       bool
	bearerPrefix string
}

// AsBearer also reads the key from "Authorization: Bearer <key>", for
// clients and tools that can only send a credential that way. X-API-Key
// still works, and wins when both are sent.
//
// prefix says which bearer tokens are API keys: only one that starts with it
// ("bk_", say) is looked up, and any other is left to the next authenticator,
// so API keys and JWTs can share a route. With an empty prefix every bearer
// token is taken for a key: use that only where no other authenticator reads
// bearer tokens, or put this one last.
func AsBearer(prefix string) APIKeyOption {
	return func(o *apiKeyOptions) { o.bearer, o.bearerPrefix = true, prefix }
}

// APIKeys authenticates a request by its X-API-Key header, one key per
// client. The application stores each key's hash, never the key, and looks
// the hash up: with an index on the hash that is one query, and comparing
// hashes leaks nothing about a key through timing. See [AsBearer] to accept
// the key as a bearer token too.
func APIKeys(lookup APIKeyLookup, opts ...APIKeyOption) Authenticator {
	var o apiKeyOptions
	for _, opt := range opts {
		opt(&o)
	}

	return AuthenticatorFunc(func(r *http.Request) (Principal, error) {
		key := r.Header.Get(apiKeyHeader)
		if key == "" && o.bearer {
			key = bearerKey(r, o.bearerPrefix)
		}
		if key == "" {
			return Principal{}, ErrNoCredentials
		}

		principal, err := lookup(r.Context(), HashAPIKey(key))
		if err != nil {
			return Principal{}, err
		}
		if principal.Method == "" {
			principal.Method = MethodAPIKey
		}
		return principal, nil
	})
}

// bearerKey returns the bearer token of r when it is an API key: it starts
// with prefix. Empty otherwise.
func bearerKey(r *http.Request, prefix string) string {
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, prefix) {
		return ""
	}
	return token
}

// HashAPIKey is the form an API key is stored and looked up in: its SHA-256
// in hex. A key is long and random, so a fast hash is enough; a password is
// not, and needs a slow one.
func HashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
