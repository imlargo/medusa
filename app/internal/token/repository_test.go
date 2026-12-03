package token_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

func newRepository(t *testing.T) (repo *token.Repository, pool postgres.Conn, subject string) {
	t.Helper()
	db := pgtest.New(t, migrations.FS)

	owner, err := user.NewRepository(db).Create(t.Context(), "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("create the token's user: %v", err)
	}
	return token.NewRepository(db), db, strconv.FormatInt(owner.ID, 10)
}

// The contract auth.OneTimeTokens relies on: a token is taken once, and a
// user has one per purpose.
func TestATokenIsTakenOnce(t *testing.T) {
	t.Parallel()
	repo, _, subject := newRepository(t)
	ctx := t.Context()

	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	stored := auth.OneTimeToken{Hash: "h1", Purpose: "password.reset", Subject: subject, ExpiresAt: expires}
	if err := repo.Replace(ctx, stored); err != nil {
		t.Fatalf("Replace() = %v", err)
	}

	got, err := repo.Take(ctx, "h1")
	if err != nil {
		t.Fatalf("Take() = %v", err)
	}
	if got.Hash != "h1" || got.Purpose != "password.reset" || got.Subject != subject || !got.ExpiresAt.Equal(expires) {
		t.Errorf("Take() = %+v, want what was stored", got)
	}
	if _, err := repo.Take(ctx, "h1"); !errors.Is(err, auth.ErrOneTimeTokenNotFound) {
		t.Errorf("a second Take() = %v, want ErrOneTimeTokenNotFound", err)
	}
	if _, err := repo.Take(ctx, "unknown"); !errors.Is(err, auth.ErrOneTimeTokenNotFound) {
		t.Errorf("Take() of an unknown hash = %v, want ErrOneTimeTokenNotFound", err)
	}
}

func TestANewTokenReplacesTheOneOfItsPurposeOnly(t *testing.T) {
	t.Parallel()
	repo, _, subject := newRepository(t)
	ctx := t.Context()
	expires := time.Now().Add(time.Hour)

	for _, stored := range []auth.OneTimeToken{
		{Hash: "reset-1", Purpose: "password.reset", Subject: subject, ExpiresAt: expires},
		{Hash: "verify-1", Purpose: "email.verify", Subject: subject, ExpiresAt: expires},
		{Hash: "reset-2", Purpose: "password.reset", Subject: subject, ExpiresAt: expires},
	} {
		if err := repo.Replace(ctx, stored); err != nil {
			t.Fatalf("Replace(%s) = %v", stored.Hash, err)
		}
	}

	if _, err := repo.Take(ctx, "reset-1"); !errors.Is(err, auth.ErrOneTimeTokenNotFound) {
		t.Errorf("Take() of the token that was replaced = %v, want ErrOneTimeTokenNotFound", err)
	}
	for _, hash := range []string{"reset-2", "verify-1"} {
		if _, err := repo.Take(ctx, hash); err != nil {
			t.Errorf("Take(%s) = %v, want the token", hash, err)
		}
	}
}

// Redeeming happens in the transaction of what the token allows. If that
// rolls back, the token is still there.
func TestATokenTakenInATransactionThatRollsBackIsStillThere(t *testing.T) {
	t.Parallel()
	repo, pool, subject := newRepository(t)
	ctx := t.Context()

	if err := repo.Replace(ctx, auth.OneTimeToken{Hash: "h1", Purpose: "password.reset", Subject: subject, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	failed := errors.New("the password could not be set")
	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if _, err := repo.Take(ctx, "h1"); err != nil {
			return err
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("Transact() = %v, want the error that rolled it back", err)
	}

	if _, err := repo.Take(ctx, "h1"); err != nil {
		t.Errorf("Take() after the rollback = %v, want the token", err)
	}
}

func TestDeleteExpiredRemovesOnlyWhatExpired(t *testing.T) {
	t.Parallel()
	repo, _, subject := newRepository(t)
	ctx := t.Context()

	for _, stored := range []auth.OneTimeToken{
		{Hash: "old", Purpose: "password.reset", Subject: subject, ExpiresAt: time.Now().Add(-time.Minute)},
		{Hash: "live", Purpose: "email.verify", Subject: subject, ExpiresAt: time.Now().Add(time.Hour)},
	} {
		if err := repo.Replace(ctx, stored); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := repo.DeleteExpired(ctx)
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteExpired() = %d, %v, want 1", deleted, err)
	}
	if _, err := repo.Take(ctx, "live"); err != nil {
		t.Errorf("Take() of the token that has not expired = %v, want it", err)
	}
}

func TestReplaceRefusesASubjectThatIsNotAUser(t *testing.T) {
	t.Parallel()
	repo, _, _ := newRepository(t)
	if err := repo.Replace(t.Context(), auth.OneTimeToken{Hash: "h", Purpose: "p", Subject: "not-a-number", ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
		t.Error("Replace() with a subject that is not a user ID = nil, want an error")
	}
}

// Single use rests on this: of the requests that present one token at the
// same moment, one gets it.
func TestOfTwoTakesAtOnceOneGetsTheToken(t *testing.T) {
	t.Parallel()
	repo, _, subject := newRepository(t)
	ctx := t.Context()

	stored := auth.OneTimeToken{Hash: "h1", Purpose: "password.reset", Subject: subject, ExpiresAt: time.Now().Add(time.Hour)}
	if err := repo.Replace(ctx, stored); err != nil {
		t.Fatalf("Replace() = %v", err)
	}

	const takers = 8
	results := make(chan error, takers)
	start := make(chan struct{})
	for range takers {
		go func() {
			<-start
			_, err := repo.Take(ctx, "h1")
			results <- err
		}()
	}
	close(start)

	taken := 0
	for range takers {
		switch err := <-results; {
		case err == nil:
			taken++
		case !errors.Is(err, auth.ErrOneTimeTokenNotFound):
			t.Errorf("Take() = %v, want the token or ErrOneTimeTokenNotFound", err)
		}
	}
	if taken != 1 {
		t.Errorf("%d of %d takes got the token, want 1", taken, takers)
	}
}
