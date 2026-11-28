package apperr_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/imlargo/medusa/apperr"
)

var errEmailTaken = apperr.Conflict("user.email_taken", "a user with this email already exists")

func TestNewRejectsMalformedCodes(t *testing.T) {
	for _, code := range []string{"", "user", "User.taken", "user.", ".taken", "user.email-taken", "user..taken", "1user.taken"} {
		t.Run(code, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("New(%q) did not panic", code)
				}
			}()
			_ = apperr.New(apperr.KindInvalid, code, "message")
		})
	}
}

func TestNewAcceptsDomainRuleCodes(t *testing.T) {
	for _, code := range []string{"user.email_taken", "billing.invoice.already_paid", "auth2.invalid_token"} {
		if got := apperr.New(apperr.KindInvalid, code, "m").Code(); got != code {
			t.Errorf("Code() = %q, want %q", got, code)
		}
	}
}

// A copy made by a With method is still the declared error.
func TestIsMatchesByCode(t *testing.T) {
	cause := errors.New("duplicate key")
	extended := errEmailTaken.WithCause(cause).WithMeta("k", 1).WithFields(apperr.FieldError{Field: "email"})
	wrapped := fmt.Errorf("register: %w", extended)

	if !errors.Is(wrapped, errEmailTaken) {
		t.Error("errors.Is(wrapped copy, declared) = false, want true")
	}
	if !errors.Is(wrapped, cause) {
		t.Error("errors.Is(wrapped copy, cause) = false, want the cause reachable")
	}
	other := apperr.Conflict("user.handle_taken", "taken")
	if errors.Is(wrapped, other) {
		t.Error("errors.Is matched an error with another code")
	}
}

func TestWithMethodsNeverChangeTheDeclaredError(t *testing.T) {
	_ = errEmailTaken.WithCause(errors.New("x")).WithMeta("k", 1).WithFields(apperr.FieldError{Field: "email"})

	if errEmailTaken.Cause() != nil || errEmailTaken.Meta() != nil || errEmailTaken.Fields() != nil {
		t.Errorf("declared error was modified: cause=%v meta=%v fields=%v",
			errEmailTaken.Cause(), errEmailTaken.Meta(), errEmailTaken.Fields())
	}

	first := errEmailTaken.WithMeta("a", 1)
	second := first.WithMeta("b", 2)
	if _, ok := first.Meta()["b"]; ok {
		t.Error("WithMeta on a copy changed the copy it came from")
	}
	if len(second.Meta()) != 2 {
		t.Errorf("Meta() = %v, want both keys", second.Meta())
	}
}

func TestFrom(t *testing.T) {
	plain := errors.New("connection refused")
	wrappedDeclared := fmt.Errorf("get user 7: %w", errEmailTaken)

	tests := []struct {
		name      string
		err       error
		wantCode  string
		wantKind  apperr.Kind
		wantCause error
	}{
		{name: "declared error", err: errEmailTaken, wantCode: "user.email_taken", wantKind: apperr.KindConflict},
		{name: "wrapped declared error keeps the wrapping as cause", err: wrappedDeclared, wantCode: "user.email_taken", wantKind: apperr.KindConflict, wantCause: wrappedDeclared},
		{name: "canceled", err: fmt.Errorf("query: %w", context.Canceled), wantCode: "server.canceled", wantKind: apperr.KindCanceled},
		{name: "deadline", err: context.DeadlineExceeded, wantCode: "server.timeout", wantKind: apperr.KindUnavailable},
		{name: "unclassified", err: plain, wantCode: "server.internal", wantKind: apperr.KindInternal, wantCause: plain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := apperr.From(tt.err)
			if got.Code() != tt.wantCode || got.Kind() != tt.wantKind {
				t.Errorf("From() = %s/%s, want %s/%s", got.Code(), got.Kind(), tt.wantCode, tt.wantKind)
			}
			if tt.wantCause != nil && !errors.Is(got.Cause(), tt.wantCause) {
				t.Errorf("Cause() = %v, want %v", got.Cause(), tt.wantCause)
			}
		})
	}

	if apperr.From(nil) != nil {
		t.Error("From(nil) != nil")
	}
}

func TestErrorStringIsForLogs(t *testing.T) {
	got := errEmailTaken.WithCause(errors.New("23505")).Error()
	want := "user.email_taken: a user with this email already exists: 23505"
	if got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestDeclaredListsEveryDeclarationOnceSortedByCode(t *testing.T) {
	b := apperr.Conflict("zz_test.b", "b")
	a := apperr.NotFound("zz_test.a", "a")
	_ = apperr.NotFound("zz_test.a", "a") // the same declaration again

	var got []*apperr.Error
	for _, e := range apperr.Declared() {
		if strings.HasPrefix(e.Code(), "zz_test.") {
			got = append(got, e)
		}
	}

	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Errorf("Declared() = %v, want [%v %v]", got, a, b)
	}
}

// Each constructor declares its kind, which is what picks the HTTP status.
func TestConstructorsDeclareTheirKind(t *testing.T) {
	tests := []struct {
		err  *apperr.Error
		kind apperr.Kind
	}{
		{apperr.ResourceExhausted("constructors.quota_used_up", "the plan's quota is used up"), apperr.KindResourceExhausted},
		{apperr.TooLarge("constructors.file_too_large", "the file is too large"), apperr.KindTooLarge},
		{apperr.Unavailable("constructors.renderer_down", "the renderer is not available"), apperr.KindUnavailable},
	}

	for _, tt := range tests {
		if got := tt.err.Kind(); got != tt.kind {
			t.Errorf("%s has kind %s, want %s", tt.err.Code(), got, tt.kind)
		}
	}
}
