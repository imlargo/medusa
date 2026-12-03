package bootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
)

// A browser cannot send the Authorization header when it opens the stream.
// It asks for a ticket with its access token and opens the stream with the
// ticket, once. The access token itself is not accepted in the URL.
func TestTheEventStreamOpensWithATicketOnce(t *testing.T) {
	c := newTestContainer(t, nil)
	server := httptest.NewServer(newRouter(c))
	t.Cleanup(server.Close)

	const userID = int64(42)
	access, err := c.JWT.Sign(userID, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("sign a token: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// do sends a request and returns the status and, unless the answer is a
	// stream, the decoded body.
	do := func(method, path, bearer string) (int, string, map[string]any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, nil)
		if err != nil {
			t.Fatalf("build %s %s: %v", method, path, err)
		}
		if method == http.MethodGet {
			req.Header.Set("Accept", "text/event-stream")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()

		contentType := resp.Header.Get("Content-Type")
		body := map[string]any{}
		if !strings.HasPrefix(contentType, "text/event-stream") {
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("%s %s: the body is not JSON: %v", method, path, err)
			}
		}
		return resp.StatusCode, contentType, body
	}

	if status, _, body := do(http.MethodPost, "/v1/events/ticket", ""); status != http.StatusUnauthorized {
		t.Fatalf("a ticket without a token = %d %v, want 401", status, body)
	}

	status, _, body := do(http.MethodPost, "/v1/events/ticket", access)
	ticket, _ := body["ticket"].(string)
	if status != http.StatusCreated || ticket == "" || body["expires_at"] == nil {
		t.Fatalf("a ticket = %d %v, want 201 with the ticket and when it expires", status, body)
	}
	stream := "/v1/events?" + url.Values{auth.TicketParam: {ticket}}.Encode()

	status, contentType, _ := do(http.MethodGet, stream, "")
	if status != http.StatusOK || !strings.HasPrefix(contentType, "text/event-stream") {
		t.Fatalf("the stream with a ticket = %d %s, want 200 and an event stream", status, contentType)
	}

	// The URL is now in the access log, and worth nothing.
	status, _, body = do(http.MethodGet, stream, "")
	if status != http.StatusUnauthorized || body["code"] != auth.ErrInvalidTicket.Code() {
		t.Errorf("the stream with a used ticket = %d %v, want 401 %s", status, body, auth.ErrInvalidTicket.Code())
	}

	refused := map[string]struct {
		path string
		code string
	}{
		"the access token in the URL":  {"/v1/events?access_token=" + access, medusa.ErrMissingCredentials.Code()},
		"the access token as a ticket": {"/v1/events?ticket=" + access, auth.ErrInvalidTicket.Code()},
		"a ticket nobody issued":       {"/v1/events?ticket=AAAAAAAAAAAAAAAAAAAAAAAAAA", auth.ErrInvalidTicket.Code()},
		"nothing":                      {"/v1/events", medusa.ErrMissingCredentials.Code()},
	}
	for name, tt := range refused {
		if status, _, body := do(http.MethodGet, tt.path, ""); status != http.StatusUnauthorized || body["code"] != tt.code {
			t.Errorf("the stream with %s = %d %v, want 401 %s", name, status, body, tt.code)
		}
	}

	// The header still opens it, for clients that can send one.
	if status, contentType, _ := do(http.MethodGet, "/v1/events", access); status != http.StatusOK || !strings.HasPrefix(contentType, "text/event-stream") {
		t.Errorf("the stream with the Authorization header = %d %s, want 200 and an event stream", status, contentType)
	}
	if status, _, body := do(http.MethodGet, "/v1/events", "not-a-token"); status != http.StatusUnauthorized || body["code"] != auth.ErrInvalidToken.Code() {
		t.Errorf("the stream with a bad token = %d %v, want 401 %s", status, body, auth.ErrInvalidToken.Code())
	}
}
