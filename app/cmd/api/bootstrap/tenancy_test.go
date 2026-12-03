package bootstrap

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/user"
)

// Broken object level authorization, tried on the real router: the owner of
// one organization names, under the path of their own, a resource that
// belongs to another. The answer is the one for a resource that does not
// exist, and nothing changes.
//
// The resource is a membership, which is named by its user: the app has no
// table yet whose rows have an ID of their own and an organization.
func TestAResourceOfAnotherOrganizationIsNotFound(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	// An invitation enqueues its mail.
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	orgs := org.NewService(store.New(pool), org.NewRepository(pool))
	container := newTestContainer(t, func(c *Container) {
		c.Handlers.Org = org.NewHandler(orgs)
	})
	router := newRouter(container)

	// owner creates a user with an organization of their own, and returns
	// the user's ID, the organization's and an access token.
	owner := func(email string) (userID, organizationID int64, access string) {
		t.Helper()
		created, err := user.NewRepository(pool).Create(t.Context(), email, "hash")
		if err != nil {
			t.Fatalf("create %s: %v", email, err)
		}
		organization, err := orgs.Create(t.Context(), created.ID, "The organization of "+email)
		if err != nil {
			t.Fatalf("Create() = %v", err)
		}
		access, err = container.JWT.Sign(created.ID, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatalf("sign a token: %v", err)
		}
		return created.ID, organization.ID, access
	}
	send := func(method, path, body, access string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+access)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		var problem struct {
			Code string `json:"code"`
		}
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
				t.Fatalf("%s %s: body is not JSON: %s", method, path, rec.Body)
			}
		}
		return rec.Code, problem.Code
	}

	_, adas, ada := owner("ada@example.com")
	graceID, graces, _ := owner("grace@example.com")

	// Grace's membership, named under Ada's organization.
	graceInAdas := fmt.Sprintf("/v1/organizations/%d/members/%d", adas, graceID)
	if status, code := send(http.MethodPatch, graceInAdas, `{"role":"member"}`, ada); status != http.StatusNotFound || code != org.ErrMemberNotFound.Code() {
		t.Errorf("change a member of another organization = %d %s, want 404 %s", status, code, org.ErrMemberNotFound.Code())
	}
	if status, code := send(http.MethodDelete, graceInAdas, "", ada); status != http.StatusNotFound || code != org.ErrMemberNotFound.Code() {
		t.Errorf("remove a member of another organization = %d %s, want 404 %s", status, code, org.ErrMemberNotFound.Code())
	}

	// Grace's organization itself, with Ada's token.
	for _, request := range []struct{ method, path, body string }{
		{http.MethodGet, fmt.Sprintf("/v1/organizations/%d/members", graces), ""},
		{http.MethodPatch, fmt.Sprintf("/v1/organizations/%d/members/%d", graces, graceID), `{"role":"member"}`},
		{http.MethodPatch, fmt.Sprintf("/v1/organizations/%d", graces), `{"name":"Ada's"}`},
		{http.MethodDelete, fmt.Sprintf("/v1/organizations/%d", graces), ""},
	} {
		if status, code := send(request.method, request.path, request.body, ada); status != http.StatusNotFound || code != org.ErrNotFound.Code() {
			t.Errorf("%s %s as the owner of another organization = %d %s, want 404 %s", request.method, request.path, status, code, org.ErrNotFound.Code())
		}
	}

	// An invitation of Grace's organization, named under Ada's.
	invited, err := orgs.Invite(t.Context(), graces, graceID, "someone@example.com", org.RoleMember)
	if err != nil {
		t.Fatalf("Invite() = %v", err)
	}
	if status, code := send(http.MethodDelete, fmt.Sprintf("/v1/organizations/%d/invitations/%d", adas, invited.ID), "", ada); status != http.StatusNotFound || code != org.ErrInvitationNotFound.Code() {
		t.Errorf("revoke an invitation of another organization = %d %s, want 404 %s", status, code, org.ErrInvitationNotFound.Code())
	}
	if waiting, err := orgs.Invitations(t.Context(), graces, 0, 10); err != nil || len(waiting) != 1 {
		t.Errorf("Invitations() of the other organization, after that = %+v, %v, want the one it had", waiting, err)
	}

	if role, err := orgs.RoleOf(t.Context(), graces, graceID); err != nil || role != org.RoleOwner {
		t.Errorf("RoleOf() of the other organization's owner, after all that = %q, %v, want owner", role, err)
	}
}
