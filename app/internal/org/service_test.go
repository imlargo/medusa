package org_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/user"
)

// world is a database with the org feature on it and a way to make users.
type world struct {
	pool    postgres.Conn
	service *org.Service
	orgs    *org.Repository
	users   *user.Repository
}

func newWorld(t *testing.T) world {
	t.Helper()
	pool := pgtest.New(t, migrations.FS)
	// An invitation enqueues its mail, and an answer publishes an event.
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	orgs := org.NewRepository(pool)
	return world{pool: pool, service: org.NewService(store.New(pool), orgs), orgs: orgs, users: user.NewRepository(pool)}
}

// user creates a user and returns its ID.
func (w world) user(t *testing.T, email string) int64 {
	t.Helper()
	id := w.unverified(t, email)
	if err := w.users.MarkEmailVerified(t.Context(), id); err != nil {
		t.Fatalf("verify %s: %v", email, err)
	}
	return id
}

// unverified creates a user who registered and has not followed the link
// that verifies the address.
func (w world) unverified(t *testing.T, email string) int64 {
	t.Helper()
	created, err := w.users.Create(t.Context(), email, "hash")
	if err != nil {
		t.Fatalf("create %s: %v", email, err)
	}
	return created.ID
}

// organization creates one owned by owner, with the others as members of
// the roles given.
func (w world) organization(t *testing.T, owner int64, others map[int64]org.Role) int64 {
	t.Helper()
	created, err := w.service.Create(t.Context(), owner, "Analytical Engines")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	for userID, role := range others {
		if err := w.orgs.AddMember(t.Context(), created.ID, userID, role); err != nil {
			t.Fatalf("AddMember(%d, %s) = %v", userID, role, err)
		}
	}
	return created.ID
}

func TestTheCreatorOwnsTheOrganization(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")

	created, err := w.service.Create(ctx, ada, "  Analytical Engines ")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if created.Name != "Analytical Engines" || created.Role != org.RoleOwner || created.CreatedAt.IsZero() {
		t.Errorf("Create() = %+v, want the trimmed name and the creator as owner", created)
	}

	if role, err := w.service.RoleOf(ctx, created.ID, ada); err != nil || role != org.RoleOwner {
		t.Errorf("RoleOf() of the creator = %q, %v, want owner", role, err)
	}

	// Someone outside it cannot tell it from one that does not exist.
	if _, err := w.service.Get(ctx, created.ID, grace); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("Get() as a stranger = %v, want %v", err, org.ErrNotFound)
	}
	if _, err := w.service.RoleOf(ctx, created.ID, grace); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("RoleOf() of a stranger = %v, want %v", err, org.ErrNotFound)
	}
	if _, err := w.service.RoleOf(ctx, created.ID+1, ada); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("RoleOf() in an organization that does not exist = %v, want %v", err, org.ErrNotFound)
	}

	if _, err := w.service.Create(ctx, ada, "   "); !errors.Is(err, org.ErrNameRequired) {
		t.Errorf("Create() without a name = %v, want %v", err, org.ErrNameRequired)
	}
}

func TestAUserListsTheirOrganizationsInPages(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")

	first := w.organization(t, ada, nil)
	second := w.organization(t, grace, map[int64]org.Role{ada: org.RoleMember})
	third := w.organization(t, ada, nil)
	w.organization(t, grace, nil) // not ada's

	page, err := w.service.List(ctx, ada, 0, 2)
	if err != nil {
		t.Fatalf("List() = %v", err)
	}
	if len(page) != 2 || page[0].ID != first || page[1].ID != second || page[1].Role != org.RoleMember {
		t.Fatalf("List() = %+v, want the first two of ada's, with her role in each", page)
	}

	rest, err := w.service.List(ctx, ada, page[1].ID, 2)
	if err != nil {
		t.Fatalf("List() after the first page = %v", err)
	}
	if len(rest) != 1 || rest[0].ID != third {
		t.Errorf("List() after the first page = %+v, want the third", rest)
	}
}

func TestNobodyChangesARoleAboveTheirOwn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	owner, admin, member, other := w.user(t, "owner@example.com"), w.user(t, "admin@example.com"), w.user(t, "member@example.com"), w.user(t, "other@example.com")
	stranger := w.user(t, "stranger@example.com")
	id := w.organization(t, owner, map[int64]org.Role{admin: org.RoleAdmin, member: org.RoleMember, other: org.RoleMember})

	refused := []struct {
		name          string
		actor, target int64
		role          org.Role
		want          error
	}{
		{"an admin demotes an owner", admin, owner, org.RoleMember, org.ErrRoleNotAllowed},
		{"an admin makes an owner", admin, member, org.RoleOwner, org.ErrRoleNotAllowed},
		{"an admin makes themselves an owner", admin, admin, org.RoleOwner, org.ErrRoleNotAllowed},
		{"a member promotes a member", member, other, org.RoleAdmin, org.ErrRoleNotAllowed},
		{"a member demotes themselves", member, member, org.RoleMember, org.ErrRoleNotAllowed},
		{"someone who is not a member", owner, stranger, org.RoleAdmin, org.ErrMemberNotFound},
		{"on behalf of someone who is not a member", stranger, member, org.RoleAdmin, org.ErrNotFound},
		{"something that is not a role", owner, member, org.Role("guest"), org.ErrRoleNotAllowed},
	}
	for _, tt := range refused {
		if _, err := w.service.SetRole(ctx, id, tt.actor, tt.target, tt.role); !errors.Is(err, tt.want) {
			t.Errorf("SetRole() when %s = %v, want %v", tt.name, err, tt.want)
		}
	}
	if err := w.service.RemoveMember(ctx, id, admin, owner); !errors.Is(err, org.ErrRoleNotAllowed) {
		t.Errorf("RemoveMember() of an owner by an admin = %v, want %v", err, org.ErrRoleNotAllowed)
	}
	if err := w.service.RemoveMember(ctx, id, member, other); !errors.Is(err, org.ErrRoleNotAllowed) {
		t.Errorf("RemoveMember() by a member = %v, want %v", err, org.ErrRoleNotAllowed)
	}
	if err := w.service.RemoveMember(ctx, id, owner, stranger); !errors.Is(err, org.ErrMemberNotFound) {
		t.Errorf("RemoveMember() of someone who is not a member = %v, want %v", err, org.ErrMemberNotFound)
	}

	// What the roles do allow.
	promoted, err := w.service.SetRole(ctx, id, admin, member, org.RoleAdmin)
	if err != nil || promoted.Role != org.RoleAdmin || promoted.Email != "member@example.com" {
		t.Errorf("SetRole() of a member by an admin = %+v, %v, want them an admin", promoted, err)
	}
	if err := w.service.RemoveMember(ctx, id, admin, other); err != nil {
		t.Errorf("RemoveMember() of a member by an admin = %v", err)
	}
	if _, err := w.service.SetRole(ctx, id, owner, admin, org.RoleOwner); err != nil {
		t.Errorf("SetRole() to owner by an owner = %v", err)
	}

	members, err := w.service.Members(ctx, id, 0, 10)
	if err != nil {
		t.Fatalf("Members() = %v", err)
	}
	got := map[int64]org.Role{}
	for _, m := range members {
		got[m.UserID] = m.Role
	}
	want := map[int64]org.Role{owner: org.RoleOwner, admin: org.RoleOwner, member: org.RoleAdmin}
	if len(got) != len(want) || got[owner] != want[owner] || got[admin] != want[admin] || got[member] != want[member] {
		t.Errorf("Members() = %v, want %v", got, want)
	}
}

func TestAnOrganizationKeepsAnOwner(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")
	id := w.organization(t, ada, map[int64]org.Role{grace: org.RoleAdmin})

	if err := w.service.Leave(ctx, id, ada); !errors.Is(err, org.ErrLastOwner) {
		t.Errorf("Leave() of the only owner = %v, want %v", err, org.ErrLastOwner)
	}
	if _, err := w.service.SetRole(ctx, id, ada, ada, org.RoleAdmin); !errors.Is(err, org.ErrLastOwner) {
		t.Errorf("SetRole() that demotes the only owner = %v, want %v", err, org.ErrLastOwner)
	}
	if err := w.service.RemoveMember(ctx, id, ada, ada); !errors.Is(err, org.ErrLastOwner) {
		t.Errorf("RemoveMember() of the only owner = %v, want %v", err, org.ErrLastOwner)
	}
	// Staying an owner is not a change that needs another one.
	if _, err := w.service.SetRole(ctx, id, ada, ada, org.RoleOwner); err != nil {
		t.Errorf("SetRole() of the only owner to owner = %v", err)
	}

	if _, err := w.service.SetRole(ctx, id, ada, grace, org.RoleOwner); err != nil {
		t.Fatalf("SetRole() to owner = %v", err)
	}
	if err := w.service.Leave(ctx, id, ada); err != nil {
		t.Errorf("Leave() of one of two owners = %v", err)
	}
	if _, err := w.service.RoleOf(ctx, id, ada); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("RoleOf() after leaving = %v, want %v", err, org.ErrNotFound)
	}
	if err := w.service.Leave(ctx, id, ada); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("Leave() a second time = %v, want %v", err, org.ErrNotFound)
	}
}

// Two owners who step down at the same moment each see the other as the
// owner who stays, unless they take turns.
func TestTwoOwnersDoNotBothStepDown(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")

	for round := range 5 {
		id := w.organization(t, ada, map[int64]org.Role{grace: org.RoleOwner})

		var wg sync.WaitGroup
		errs := make([]error, 2)
		leave := []func(ctx context.Context) error{
			func(ctx context.Context) error { return w.service.Leave(ctx, id, ada) },
			func(ctx context.Context) error {
				_, err := w.service.SetRole(ctx, id, grace, grace, org.RoleMember)
				return err
			},
		}
		for i, step := range leave {
			wg.Go(func() { errs[i] = step(t.Context()) })
		}
		wg.Wait()

		refused := 0
		for _, err := range errs {
			switch {
			case errors.Is(err, org.ErrLastOwner):
				refused++
			case err != nil:
				t.Fatalf("round %d: stepping down = %v", round, err)
			}
		}
		if refused != 1 {
			t.Fatalf("round %d: %d of two owners were refused, want exactly one", round, refused)
		}
	}
}

func TestRenamingAndDeleting(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")
	id := w.organization(t, ada, map[int64]org.Role{grace: org.RoleMember})

	renamed, err := w.service.Rename(ctx, id, ada, " Difference Engines ")
	if err != nil || renamed.Name != "Difference Engines" || renamed.Role != org.RoleOwner {
		t.Errorf("Rename() = %+v, %v, want the new name as its owner sees it", renamed, err)
	}
	if _, err := w.service.Rename(ctx, id, ada, " "); !errors.Is(err, org.ErrNameRequired) {
		t.Errorf("Rename() to nothing = %v, want %v", err, org.ErrNameRequired)
	}

	if err := w.service.Delete(ctx, id); err != nil {
		t.Fatalf("Delete() = %v", err)
	}
	if _, err := w.service.RoleOf(ctx, id, grace); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("RoleOf() in a deleted organization = %v, want %v", err, org.ErrNotFound)
	}
	if err := w.service.Delete(ctx, id); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("Delete() a second time = %v, want %v", err, org.ErrNotFound)
	}
	if _, err := w.service.Rename(ctx, id, ada, "Gone"); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("Rename() of a deleted organization = %v, want %v", err, org.ErrNotFound)
	}
	if err := w.service.Leave(ctx, id, grace); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("Leave() of a deleted organization = %v, want %v", err, org.ErrNotFound)
	}

	if err := w.orgs.AddMember(ctx, w.organization(t, ada, nil), ada, org.RoleMember); !errors.Is(err, org.ErrAlreadyMember) {
		t.Errorf("AddMember() of a member = %v, want %v", err, org.ErrAlreadyMember)
	}
}
