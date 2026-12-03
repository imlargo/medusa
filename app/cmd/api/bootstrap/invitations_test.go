package bootstrap

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/user"
)

// The routes of invitations, through the real router: who may invite, and
// the two answers, of which one needs an account and the other does not.
func TestInvitationRoutes(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	orgs := org.NewService(store.New(pool), org.NewRepository(pool))
	container := newTestContainer(t, func(c *Container) {
		c.Handlers.Org = org.NewHandler(orgs)
	})
	router := newRouter(container)

	account := func(email string, verified bool) (int64, string) {
		t.Helper()
		created, err := user.NewRepository(pool).Create(t.Context(), email, "hash")
		if err != nil {
			t.Fatalf("create %s: %v", email, err)
		}
		if verified {
			if err := user.NewRepository(pool).MarkEmailVerified(t.Context(), created.ID); err != nil {
				t.Fatalf("verify %s: %v", email, err)
			}
		}
		access, err := container.JWT.Sign(created.ID, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatalf("sign a token: %v", err)
		}
		return created.ID, access
	}
	signedIn := func(email string) (int64, string) {
		t.Helper()
		return account(email, true)
	}
	send := func(method, path, body, access string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		decoded := map[string]any{}
		if rec.Body.Len() == 0 {
			return rec.Code, decoded
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s: body is not JSON: %s", method, path, rec.Body)
		}
		return rec.Code, decoded
	}
	refused := func(what string, status int, body map[string]any, wantStatus int, wantCode string) {
		t.Helper()
		if status != wantStatus || body["code"] != wantCode {
			t.Errorf("%s = %d %v, want %d %s", what, status, body, wantStatus, wantCode)
		}
	}
	// link is the token of a new link for the invitation in body, as the
	// job that mails it gets it.
	link := func(body map[string]any) string {
		t.Helper()
		id, _ := body["id"].(float64)
		issued, err := orgs.IssueInvitation(t.Context(), int64(id))
		if err != nil {
			t.Fatalf("IssueInvitation() = %v", err)
		}
		return issued.Token
	}
	answer := func(token string) string { return fmt.Sprintf(`{"token":%q}`, token) }

	adaID, ada := signedIn("ada@example.com")
	bobID, bob := signedIn("bob@example.com")
	_, grace := signedIn("grace@example.com")

	organization, err := orgs.Create(t.Context(), adaID, "Analytical Engines")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if err := org.NewRepository(pool).AddMember(t.Context(), organization.ID, bobID, org.RoleMember); err != nil {
		t.Fatalf("AddMember() = %v", err)
	}
	invitations := fmt.Sprintf("/v1/organizations/%d/invitations", organization.ID)

	// Inviting is for those who manage members.
	status, body := send(http.MethodPost, invitations, `{"email":"grace@example.com","role":"member"}`, bob)
	refused("invite as a member", status, body, http.StatusForbidden, auth.ErrInsufficientScope.Code())
	status, body = send(http.MethodGet, invitations, "", bob)
	refused("list the invitations as a member", status, body, http.StatusForbidden, auth.ErrInsufficientScope.Code())
	status, body = send(http.MethodPost, invitations, `{"email":"not an address","role":"member"}`, ada)
	refused("invite something that is not an address", status, body, http.StatusBadRequest, medusa.ErrValidation.Code())
	status, body = send(http.MethodPost, invitations, `{"email":"bob@example.com","role":"admin"}`, ada)
	refused("invite a member", status, body, http.StatusConflict, org.ErrAlreadyMember.Code())

	status, invited := send(http.MethodPost, invitations, `{"email":"grace@example.com","role":"member"}`, ada)
	if status != http.StatusCreated || invited["email"] != "grace@example.com" || invited["role"] != "member" {
		t.Fatalf("invite = %d %v, want 201 with the address and the role", status, invited)
	}
	if status, body := send(http.MethodGet, invitations, "", ada); status != http.StatusOK || len(body["items"].([]any)) != 1 {
		t.Errorf("list the invitations = %d %v, want the one that waits", status, body)
	}

	// Accepting needs the account of the invited address.
	token := link(invited)
	status, body = send(http.MethodPost, "/v1/invitations/accept", answer(token), "")
	refused("accept without an account", status, body, http.StatusUnauthorized, medusa.ErrMissingCredentials.Code())
	status, body = send(http.MethodPost, "/v1/invitations/accept", answer(token), bob)
	refused("accept with the account of another address", status, body, http.StatusForbidden, org.ErrInvitationForAnotherAddress.Code())
	if status, body := send(http.MethodPost, "/v1/invitations/accept", answer(token), grace); status != http.StatusOK || body["role"] != "member" || body["name"] != "Analytical Engines" {
		t.Errorf("accept = %d %v, want 200 with the organization and the role", status, body)
	}
	if status, _ := send(http.MethodGet, fmt.Sprintf("/v1/organizations/%d", organization.ID), "", grace); status != http.StatusOK {
		t.Errorf("get the organization after accepting = %d, want 200", status)
	}
	status, body = send(http.MethodPost, "/v1/invitations/accept", answer(token), grace)
	refused("accept a second time", status, body, http.StatusBadRequest, auth.ErrInvalidOneTimeToken.Code())

	// An account made with the invited address proves nothing until the
	// address is verified.
	_, invited = send(http.MethodPost, invitations, `{"email":"judy@example.com","role":"member"}`, ada)
	_, judy := account("judy@example.com", false)
	status, body = send(http.MethodPost, "/v1/invitations/accept", answer(link(invited)), judy)
	refused("accept with an address that is not verified", status, body, http.StatusForbidden, org.ErrAddressNotVerified.Code())
	// The refusal left the invitation waiting.
	if status, _ := send(http.MethodDelete, fmt.Sprintf("%s/%d", invitations, int64(invited["id"].(float64))), "", ada); status != http.StatusNoContent {
		t.Errorf("revoke the invitation that was not accepted = %d, want 204", status)
	}

	// Declining needs only the link.
	_, invited = send(http.MethodPost, invitations, `{"email":"heidi@example.com","role":"admin"}`, ada)
	token = link(invited)
	if status, _ := send(http.MethodPost, "/v1/invitations/decline", answer(token), ""); status != http.StatusNoContent {
		t.Errorf("decline = %d, want 204", status)
	}
	status, body = send(http.MethodPost, "/v1/invitations/decline", answer(token), "")
	refused("decline a second time", status, body, http.StatusBadRequest, auth.ErrInvalidOneTimeToken.Code())

	// Revoking ends the link.
	_, invited = send(http.MethodPost, invitations, `{"email":"ivan@example.com","role":"member"}`, ada)
	token = link(invited)
	one := fmt.Sprintf("%s/%d", invitations, int64(invited["id"].(float64)))
	if status, _ := send(http.MethodDelete, one, "", ada); status != http.StatusNoContent {
		t.Errorf("revoke = %d, want 204", status)
	}
	status, body = send(http.MethodDelete, one, "", ada)
	refused("revoke a second time", status, body, http.StatusNotFound, org.ErrInvitationNotFound.Code())
	status, body = send(http.MethodPost, "/v1/invitations/decline", answer(token), "")
	refused("decline a revoked invitation", status, body, http.StatusBadRequest, auth.ErrInvalidOneTimeToken.Code())
	if status, body := send(http.MethodGet, invitations, "", ada); status != http.StatusOK || len(body["items"].([]any)) != 0 {
		t.Errorf("list the invitations at the end = %d %v, want none", status, body)
	}
}
