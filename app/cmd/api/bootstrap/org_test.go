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

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/user"
)

// The routes of an organization, through the real router: a request acts
// in the organization its path names, only for a member of it, and with
// what the member's role allows.
func TestARequestActsInTheOrganizationOfItsPath(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	orgs := org.NewRepository(pool)

	container := newTestContainer(t, func(c *Container) {
		c.Handlers.Org = org.NewHandler(org.NewService(store.New(pool), orgs))
	})
	router := newRouter(container)

	// signedIn creates a user and returns its ID and an access token.
	signedIn := func(email string) (int64, string) {
		t.Helper()
		created, err := user.NewRepository(pool).Create(t.Context(), email, "hash")
		if err != nil {
			t.Fatalf("create %s: %v", email, err)
		}
		access, err := container.JWT.Sign(created.ID, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatalf("sign a token: %v", err)
		}
		return created.ID, access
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
	// refused asserts an answer is the problem of want.
	refused := func(what string, status int, body map[string]any, wantStatus int, wantCode string) {
		t.Helper()
		if status != wantStatus || body["code"] != wantCode {
			t.Errorf("%s = %d %v, want %d %s", what, status, body, wantStatus, wantCode)
		}
	}

	// items is how many items a list answered with.
	items := func(list map[string]any) int {
		got, _ := list["items"].([]any)
		return len(got)
	}

	adaID, ada := signedIn("ada@example.com")
	graceID, grace := signedIn("grace@example.com")

	status, created := send(http.MethodPost, "/v1/organizations", `{"name":"Analytical Engines"}`, ada)
	if status != http.StatusCreated || created["name"] != "Analytical Engines" || created["role"] != "owner" {
		t.Fatalf("create = %d %v, want 201 with the caller as owner", status, created)
	}
	id := int64(created["id"].(float64))
	one := fmt.Sprintf("/v1/organizations/%d", id)

	// Not a member, no such organization and no such ID read the same.
	for _, path := range []string{one, fmt.Sprintf("/v1/organizations/%d", id+1), "/v1/organizations/abc", one + "/members"} {
		status, body := send(http.MethodGet, path, "", grace)
		refused("GET "+path+" as a stranger", status, body, http.StatusNotFound, org.ErrNotFound.Code())
	}
	status, body := send(http.MethodDelete, one, "", grace)
	refused("delete as a stranger", status, body, http.StatusNotFound, org.ErrNotFound.Code())

	status, body = send(http.MethodGet, one, "", "")
	refused("get without a token", status, body, http.StatusUnauthorized, medusa.ErrMissingCredentials.Code())
	status, body = send(http.MethodPost, "/v1/organizations", `{"name":"`+strings.Repeat("é", org.MaxNameLength+1)+`"}`, ada)
	refused("a name that is too long", status, body, http.StatusBadRequest, medusa.ErrValidation.Code())

	// A member reads it and manages nothing.
	if err := orgs.AddMember(t.Context(), id, graceID, org.RoleMember); err != nil {
		t.Fatalf("AddMember() = %v", err)
	}
	if status, body := send(http.MethodGet, one, "", grace); status != http.StatusOK || body["role"] != "member" {
		t.Errorf("get as a member = %d %v, want 200 with the role member", status, body)
	}
	status, body = send(http.MethodPatch, one, `{"name":"Mine"}`, grace)
	refused("rename as a member", status, body, http.StatusForbidden, auth.ErrPermissionDenied.Code())
	status, body = send(http.MethodDelete, one, "", grace)
	refused("delete as a member", status, body, http.StatusForbidden, auth.ErrPermissionDenied.Code())
	status, body = send(http.MethodPatch, fmt.Sprintf("%s/members/%d", one, graceID), `{"role":"admin"}`, grace)
	refused("promote oneself as a member", status, body, http.StatusForbidden, auth.ErrPermissionDenied.Code())

	// A scope is what the credential allows, never what the role allows: a
	// token that carries the name of a permission gives its member nothing.
	scoped, err := container.JWT.Sign(graceID, time.Now().Add(time.Minute), auth.WithScopes(org.PermissionDelete))
	if err != nil {
		t.Fatalf("sign a token with a scope: %v", err)
	}
	status, body = send(http.MethodDelete, one, "", scoped)
	refused("delete as a member whose token carries the scope", status, body, http.StatusForbidden, auth.ErrPermissionDenied.Code())

	status, page := send(http.MethodGet, one+"/members?limit=1", "", grace)
	cursor, _ := page["next_cursor"].(string)
	if status != http.StatusOK || items(page) != 1 || cursor == "" {
		t.Fatalf("members, one per page = %d %v, want one member and a cursor", status, page)
	}
	if status, rest := send(http.MethodGet, one+"/members?limit=1&cursor="+cursor, "", grace); status != http.StatusOK || items(rest) != 1 || rest["next_cursor"] != nil {
		t.Errorf("members, the second page = %d %v, want the other member and no cursor", status, rest)
	}

	// The owner manages it.
	if status, body := send(http.MethodPatch, one, `{"name":"Difference Engines"}`, ada); status != http.StatusOK || body["name"] != "Difference Engines" {
		t.Errorf("rename as the owner = %d %v, want 200 with the new name", status, body)
	}
	if status, body := send(http.MethodPatch, fmt.Sprintf("%s/members/%d", one, graceID), `{"role":"admin"}`, ada); status != http.StatusOK || body["role"] != "admin" || body["email"] != "grace@example.com" {
		t.Errorf("promote a member as the owner = %d %v, want 200 with the role admin", status, body)
	}
	status, body = send(http.MethodPatch, fmt.Sprintf("%s/members/%d", one, graceID), `{"role":"guest"}`, ada)
	refused("a role that does not exist", status, body, http.StatusBadRequest, medusa.ErrValidation.Code())

	// The role is read at each request: the same token is now an admin's,
	// who manages members and reaches no owner.
	status, body = send(http.MethodPatch, fmt.Sprintf("%s/members/%d", one, adaID), `{"role":"member"}`, grace)
	refused("demote the owner as an admin", status, body, http.StatusForbidden, org.ErrRoleNotAllowed.Code())
	status, body = send(http.MethodDelete, one, "", grace)
	refused("delete as an admin", status, body, http.StatusForbidden, auth.ErrPermissionDenied.Code())

	status, body = send(http.MethodPost, one+"/leave", "", ada)
	refused("leave as the only owner", status, body, http.StatusUnprocessableEntity, org.ErrLastOwner.Code())

	if status, body := send(http.MethodGet, "/v1/organizations", "", grace); status != http.StatusOK || items(body) != 1 {
		t.Errorf("list as a member = %d %v, want the one organization", status, body)
	}
	if status, _ := send(http.MethodPost, one+"/leave", "", grace); status != http.StatusNoContent {
		t.Errorf("leave = %d, want 204", status)
	}
	status, body = send(http.MethodGet, one, "", grace)
	refused("get after leaving", status, body, http.StatusNotFound, org.ErrNotFound.Code())
	if status, body := send(http.MethodGet, "/v1/organizations", "", grace); status != http.StatusOK || items(body) != 0 {
		t.Errorf("list after leaving = %d %v, want none", status, body)
	}

	if status, _ := send(http.MethodDelete, one, "", ada); status != http.StatusNoContent {
		t.Errorf("delete as the owner = %d, want 204", status)
	}
	status, body = send(http.MethodGet, one, "", ada)
	refused("get after the delete", status, body, http.StatusNotFound, org.ErrNotFound.Code())
}
