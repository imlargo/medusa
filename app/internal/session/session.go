package session

import (
	"context"
	"strings"
	"time"
)

// Session is one sign-in of a user, as the user sees it: a device that can
// still get new access tokens.
type Session struct {
	// ID identifies the session. It is the "sid" of its access tokens.
	ID string

	// StartedAt is when the user signed in.
	StartedAt time.Time

	// LastUsedAt is when the session last got a new refresh token: at the
	// sign-in, then at each refresh.
	LastUsedAt time.Time

	// UserAgent is what the client that last used the session called
	// itself. It is the client's own claim, for the user to recognize a
	// device by, and nothing to trust.
	UserAgent string
}

// maxUserAgentLength bounds what is stored of a header the client chooses.
const maxUserAgentLength = 512

type userAgentKey struct{}

// WithUserAgent says what client the sign-in or the refresh made with ctx
// comes from. The repository stores it with the token it creates.
func WithUserAgent(ctx context.Context, userAgent string) context.Context {
	if len(userAgent) > maxUserAgentLength {
		userAgent = userAgent[:maxUserAgentLength]
	}
	// A header is bytes, and the cut may fall inside a character: the
	// database refuses text that is not UTF-8, and a zero byte.
	userAgent = strings.ReplaceAll(strings.ToValidUTF8(userAgent, ""), "\x00", "")
	return context.WithValue(ctx, userAgentKey{}, userAgent)
}

func userAgentFrom(ctx context.Context) string {
	userAgent, _ := ctx.Value(userAgentKey{}).(string)
	return userAgent
}
