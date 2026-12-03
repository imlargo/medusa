package user_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/user"
)

func newUsers(t *testing.T) *user.Repository {
	t.Helper()
	return user.NewRepository(pgtest.New(t, migrations.FS))
}

func TestRepositoryRoundTrip(t *testing.T) {
	t.Parallel()
	users := newUsers(t)
	ctx := t.Context()

	created, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("Create() = %v, want nil", err)
	}
	if created.ID == 0 || created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Errorf("Create() = %+v, want the id and timestamps set by the database", created)
	}

	byID, err := users.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get() = %v, want nil", err)
	}
	if byID.Email != "ada@example.com" || byID.Password != "hash" {
		t.Errorf("Get() = %+v, want the stored email and hash", byID)
	}

	byEmail, err := users.GetByEmail(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("GetByEmail() = %v, want nil", err)
	}
	if byEmail.ID != created.ID {
		t.Errorf("GetByEmail().ID = %d, want %d", byEmail.ID, created.ID)
	}

	if err := users.Delete(ctx, created.ID); err != nil {
		t.Fatalf("Delete() = %v, want nil", err)
	}
	if _, err := users.Get(ctx, created.ID); !errors.Is(err, user.ErrNotFound) {
		t.Errorf("Get() after Delete = %v, want ErrNotFound", err)
	}
}

// Driver errors never leave the repository: callers branch on the package's
// errors.
func TestRepositoryTranslatesDriverErrors(t *testing.T) {
	t.Parallel()
	users := newUsers(t)
	ctx := t.Context()

	if _, err := users.GetByEmail(ctx, "nobody@example.com"); !errors.Is(err, user.ErrNotFound) {
		t.Errorf("GetByEmail(missing) = %v, want ErrNotFound", err)
	}

	if _, err := users.Create(ctx, "taken@example.com", "hash"); err != nil {
		t.Fatalf("Create() = %v, want nil", err)
	}
	if _, err := users.Create(ctx, "taken@example.com", "hash"); !errors.Is(err, user.ErrEmailTaken) {
		t.Errorf("Create(duplicate) = %v, want ErrEmailTaken", err)
	}
}

// Emails are stored and looked up normalized, so letter case and spaces never
// create a second account or hide an existing one.
func TestRepositoryNormalizesEmails(t *testing.T) {
	t.Parallel()
	users := newUsers(t)
	ctx := t.Context()

	created, err := users.Create(ctx, "  Grace@Example.com ", "hash")
	if err != nil {
		t.Fatalf("Create() = %v, want nil", err)
	}
	if created.Email != "grace@example.com" {
		t.Errorf("stored email = %q, want it normalized", created.Email)
	}

	if _, err := users.GetByEmail(ctx, "GRACE@example.com"); err != nil {
		t.Errorf("GetByEmail(other case) = %v, want the account", err)
	}
	if _, err := users.Create(ctx, "grace@EXAMPLE.com", "hash"); !errors.Is(err, user.ErrEmailTaken) {
		t.Errorf("Create(other case) = %v, want ErrEmailTaken", err)
	}
}

// PasswordIs answers about the password that stays: it waits for a
// transaction that is replacing it.
func TestPasswordIsWaitsForAPasswordBeingReplaced(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	users := user.NewRepository(pool)
	ctx := t.Context()

	created, err := users.Create(ctx, "ada@example.com", "old-hash")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if same, err := users.PasswordIs(ctx, created.ID, "old-hash"); err != nil || !same {
		t.Fatalf("PasswordIs() = %v, %v, want true", same, err)
	}

	written, commit, replaced := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	// Also when the test fails early: the transaction must not stay open.
	release := sync.OnceFunc(func() { close(commit) })
	defer release()
	go func() {
		replaced <- postgres.Transact(ctx, pool, func(ctx context.Context) error {
			if err := users.SetPassword(ctx, created.ID, "new-hash"); err != nil {
				return err
			}
			close(written)
			<-commit
			return nil
		})
	}()
	select {
	case <-written:
	case err := <-replaced:
		t.Fatalf("the replacement ended before it wrote: %v", err)
	}

	type answer struct {
		same bool
		err  error
	}
	asked := make(chan answer, 1)
	go func() {
		same, err := users.PasswordIs(ctx, created.ID, "old-hash")
		asked <- answer{same, err}
	}()
	select {
	case got := <-asked:
		t.Fatalf("PasswordIs() = %+v while the password was being replaced, want it to wait", got)
	case <-time.After(300 * time.Millisecond):
	}

	release()
	if err := <-replaced; err != nil {
		t.Fatalf("the replacement = %v", err)
	}
	if got := <-asked; got.err != nil || got.same {
		t.Errorf("PasswordIs() after the replacement = %+v, want false", got)
	}
	if _, err := users.PasswordIs(ctx, created.ID+1000, "old-hash"); !errors.Is(err, user.ErrNotFound) {
		t.Errorf("PasswordIs() of nobody = %v, want ErrNotFound", err)
	}
}

// An address is verified once: the date is the first time, whatever comes
// after.
func TestMarkEmailVerifiedKeepsTheFirstDate(t *testing.T) {
	t.Parallel()
	repo := newUsers(t)
	ctx := t.Context()

	created, err := repo.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if created.EmailVerified() {
		t.Fatalf("a new user = %+v, want an address that is not verified", created)
	}

	if err := repo.MarkEmailVerified(ctx, created.ID); err != nil {
		t.Fatalf("MarkEmailVerified() = %v", err)
	}
	first, err := repo.Get(ctx, created.ID)
	if err != nil || !first.EmailVerified() {
		t.Fatalf("Get() = %+v, %v, want a verified address", first, err)
	}

	if err := repo.MarkEmailVerified(ctx, created.ID); err != nil {
		t.Fatalf("second MarkEmailVerified() = %v", err)
	}
	second, err := repo.Get(ctx, created.ID)
	if err != nil || !second.EmailVerifiedAt.Equal(*first.EmailVerifiedAt) {
		t.Errorf("Get() after a second mark = %+v, %v, want the first date %v", second, err, first.EmailVerifiedAt)
	}
}

// A change of address waits in the account until it is applied, and the
// address it becomes is a verified one.
func TestAPendingEmailReplacesTheAddressWhenApplied(t *testing.T) {
	t.Parallel()
	repo := newUsers(t)
	ctx := t.Context()

	created, err := repo.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if applied, err := repo.ApplyPendingEmail(ctx, created.ID, "ada@new.example.com"); err != nil || applied {
		t.Errorf("ApplyPendingEmail() with no change waiting = %v, %v, want false", applied, err)
	}

	if err := repo.SetPendingEmail(ctx, created.ID, " Ada@New.example.com"); err != nil {
		t.Fatalf("SetPendingEmail() = %v", err)
	}
	waiting, err := repo.Get(ctx, created.ID)
	if err != nil || waiting.PendingEmail != "ada@new.example.com" || waiting.Email != "ada@example.com" {
		t.Fatalf("Get() = %+v, %v, want the new address waiting, normalized, and the old one in use", waiting, err)
	}

	if applied, err := repo.ApplyPendingEmail(ctx, created.ID, "another@example.com"); err != nil || applied {
		t.Errorf("ApplyPendingEmail() of an address the account is not waiting on = %v, %v, want false", applied, err)
	}
	if applied, err := repo.ApplyPendingEmail(ctx, created.ID, "ada@new.example.com"); err != nil || !applied {
		t.Fatalf("ApplyPendingEmail() = %v, %v, want true", applied, err)
	}
	if settled, err := repo.Settled(ctx, created.ID); err != nil || settled.Email != "ada@new.example.com" {
		t.Errorf("Settled() = %+v, %v, want the account with its new address", settled, err)
	}
	changed, err := repo.Get(ctx, created.ID)
	if err != nil || changed.Email != "ada@new.example.com" || changed.PendingEmail != "" || !changed.EmailVerified() {
		t.Errorf("Get() after the change = %+v, %v, want the new address, verified, and none waiting", changed, err)
	}

	// The address was free when it was asked for and taken when applied.
	other, err := repo.Create(ctx, "grace@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetPendingEmail(ctx, other.ID, "ada@new.example.com"); err != nil {
		t.Fatalf("SetPendingEmail() = %v", err)
	}
	if _, err := repo.ApplyPendingEmail(ctx, other.ID, "ada@new.example.com"); !errors.Is(err, user.ErrEmailTaken) {
		t.Errorf("ApplyPendingEmail() of a taken address = %v, want ErrEmailTaken", err)
	}

	if err := repo.SetPendingEmail(ctx, other.ID, ""); err != nil {
		t.Fatalf("SetPendingEmail() with nothing = %v", err)
	}
	if cleared, err := repo.Get(ctx, other.ID); err != nil || cleared.PendingEmail != "" {
		t.Errorf("Get() = %+v, %v, want no change waiting", cleared, err)
	}
}

func TestRequestPendingEmailOnlyWithThePasswordThatWasProven(t *testing.T) {
	t.Parallel()
	repo := user.NewRepository(pgtest.New(t, migrations.FS))
	ctx := t.Context()

	created, err := repo.Create(ctx, "ada@example.com", "old-hash")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	// The password was replaced after the caller proved the old one.
	if err := repo.SetPassword(ctx, created.ID, "new-hash"); err != nil {
		t.Fatalf("SetPassword() = %v", err)
	}

	if requested, err := repo.RequestPendingEmail(ctx, created.ID, "old-hash", "mallory@example.com"); err != nil || requested {
		t.Errorf("RequestPendingEmail() with a hash that is not the stored one = %v, %v, want false", requested, err)
	}
	if after, err := repo.Get(ctx, created.ID); err != nil || after.PendingEmail != "" {
		t.Errorf("Get() = %+v, %v, want no address waiting", after, err)
	}

	if requested, err := repo.RequestPendingEmail(ctx, created.ID, "new-hash", " Ada@New.example.com"); err != nil || !requested {
		t.Errorf("RequestPendingEmail() with the stored hash = %v, %v, want true", requested, err)
	}
	if after, err := repo.Get(ctx, created.ID); err != nil || after.PendingEmail != "ada@new.example.com" {
		t.Errorf("Get() = %+v, %v, want the normalized address waiting", after, err)
	}
}

func TestReplacePasswordOnlyReplacesTheOneThatWasProven(t *testing.T) {
	t.Parallel()
	repo := newUsers(t)
	ctx := t.Context()

	created, err := repo.Create(ctx, "ada@example.com", "old-hash")
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if replaced, err := repo.ReplacePassword(ctx, created.ID, "another-hash", "new-hash"); err != nil || replaced {
		t.Errorf("ReplacePassword() of a hash that is not the stored one = %v, %v, want false", replaced, err)
	}
	if replaced, err := repo.ReplacePassword(ctx, created.ID, "old-hash", "new-hash"); err != nil || !replaced {
		t.Errorf("ReplacePassword() = %v, %v, want true", replaced, err)
	}
	if got, err := repo.Get(ctx, created.ID); err != nil || got.Password != "new-hash" {
		t.Errorf("Get() = %+v, %v, want the new hash", got, err)
	}
}
