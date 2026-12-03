package identity_test

import (
	"errors"
	"testing"

	"github.com/imlargo/medusa/postgres/pgtest"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/user"
)

func TestAnIdentityIsFoundByItsProviderAndSubject(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	ctx := t.Context()
	identities := identity.NewRepository(pool)

	ada, err := user.NewRepository(pool).Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}

	created, err := identities.Create(ctx, identity.Identity{Provider: "google", Subject: "g-1", UserID: ada.ID, Email: "ada@gmail.example"})
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if created.CreatedAt.IsZero() {
		t.Error("Create() returned no creation time")
	}

	got, err := identities.Get(ctx, "google", "g-1")
	if err != nil {
		t.Fatalf("Get() = %v", err)
	}
	if got.UserID != ada.ID || got.Email != "ada@gmail.example" {
		t.Errorf("Get() = %+v, want the identity of user %d", got, ada.ID)
	}

	// The same subject at another provider is another account.
	if _, err := identities.Get(ctx, "github", "g-1"); !errors.Is(err, identity.ErrNotFound) {
		t.Errorf("Get() of another provider = %v, want ErrNotFound", err)
	}
}

func TestAnAccountOfAProviderLinksToOneUserAndAUserToOneAccountOfIt(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	ctx := t.Context()
	identities, users := identity.NewRepository(pool), user.NewRepository(pool)

	ada, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	grace, err := users.Create(ctx, "grace@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.Create(ctx, identity.Identity{Provider: "google", Subject: "g-1", UserID: ada.ID, Email: "ada@example.com"}); err != nil {
		t.Fatalf("Create() = %v", err)
	}

	if _, err := identities.Create(ctx, identity.Identity{Provider: "google", Subject: "g-1", UserID: grace.ID, Email: "ada@example.com"}); !errors.Is(err, identity.ErrLinked) {
		t.Errorf("Create() of an account another user has = %v, want ErrLinked", err)
	}
	if _, err := identities.Create(ctx, identity.Identity{Provider: "google", Subject: "g-2", UserID: ada.ID, Email: "other@example.com"}); !errors.Is(err, identity.ErrProviderLinked) {
		t.Errorf("Create() of a second account of the provider = %v, want ErrProviderLinked", err)
	}
	if _, err := identities.Create(ctx, identity.Identity{Provider: "github", Subject: "g-1", UserID: ada.ID, Email: "ada@example.com"}); err != nil {
		t.Errorf("Create() of an account of another provider = %v", err)
	}
}

func TestAnIdentityGoesWithItsUser(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	ctx := t.Context()
	identities, users := identity.NewRepository(pool), user.NewRepository(pool)

	ada, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identities.Create(ctx, identity.Identity{Provider: "google", Subject: "g-1", UserID: ada.ID, Email: "ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := users.Delete(ctx, ada.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := identities.Get(ctx, "google", "g-1"); !errors.Is(err, identity.ErrNotFound) {
		t.Errorf("Get() after the user was deleted = %v, want ErrNotFound", err)
	}
}
