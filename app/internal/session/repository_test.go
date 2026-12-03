package session_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/user"
)

func newRepository(t *testing.T) (*session.Repository, string) {
	t.Helper()
	pool := pgtest.New(t, migrations.FS)

	owner, err := user.NewRepository(pool).Create(t.Context(), "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("create the token's user: %v", err)
	}
	return session.NewRepository(pool), strconv.FormatInt(owner.ID, 10)
}

// The contract auth.Refresher relies on: the second use of a token is told
// apart from the first, and the token is still returned so its family can be
// revoked.
func TestConsumeReportsTheSecondUse(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	ctx := t.Context()

	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	token := auth.RefreshToken{Hash: "h1", Family: "f1", Subject: subject, ExpiresAt: expires}
	if err := repo.Create(ctx, token); err != nil {
		t.Fatalf("Create() = %v", err)
	}

	got, err := repo.Consume(ctx, "h1")
	if err != nil || got.Reused {
		t.Fatalf("first Consume() = reused %v, %v, want false, nil", got.Reused, err)
	}
	if got.Family != "f1" || got.Subject != subject || !got.ExpiresAt.Equal(expires) {
		t.Errorf("token = %+v, want what was stored", got)
	}

	again, err := repo.Consume(ctx, "h1")
	if err != nil || !again.Reused {
		t.Errorf("second Consume() = reused %v, %v, want true, nil", again.Reused, err)
	}
	if again.UsedAgo < 0 || again.UsedAgo > time.Minute {
		t.Errorf("UsedAgo = %s, want the moments since the first use", again.UsedAgo)
	}

	if _, err := repo.Consume(ctx, "unknown"); !errors.Is(err, auth.ErrRefreshTokenNotFound) {
		t.Errorf("Consume() of an unknown hash = %v, want ErrRefreshTokenNotFound", err)
	}
}

func TestRevokeFamilyRemovesOnlyThatFamily(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	ctx := t.Context()

	for hash, family := range map[string]string{"a1": "a", "a2": "a", "b1": "b"} {
		if err := repo.Create(ctx, auth.RefreshToken{Hash: hash, Family: family, Subject: subject, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}

	if err := repo.RevokeFamily(ctx, "a"); err != nil {
		t.Fatalf("RevokeFamily() = %v", err)
	}
	for _, hash := range []string{"a1", "a2"} {
		if _, err := repo.Consume(ctx, hash); !errors.Is(err, auth.ErrRefreshTokenNotFound) {
			t.Errorf("Consume(%s) after revoking its family = %v, want ErrRefreshTokenNotFound", hash, err)
		}
	}
	if _, err := repo.Consume(ctx, "b1"); err != nil {
		t.Errorf("Consume() of another family = %v, want nil", err)
	}
}

func TestDeleteExpiredKeepsLiveTokens(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	ctx := t.Context()

	_ = repo.Create(ctx, auth.RefreshToken{Hash: "old", Family: "f", Subject: subject, ExpiresAt: time.Now().Add(-time.Hour)})
	_ = repo.Create(ctx, auth.RefreshToken{Hash: "live", Family: "g", Subject: subject, ExpiresAt: time.Now().Add(time.Hour)})

	if deleted, err := repo.DeleteExpired(ctx); err != nil || deleted != 1 {
		t.Errorf("DeleteExpired() = %d, %v, want 1", deleted, err)
	}
	if _, err := repo.Consume(ctx, "live"); err != nil {
		t.Errorf("the live token is gone: %v", err)
	}
}

// The first use of a token retires the siblings it was issued with, so only
// one line of a session continues after a burst.
func TestConsumeRetiresTheTokensSiblings(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	ctx := t.Context()

	create := func(hash, parent string) {
		t.Helper()
		if err := repo.Create(ctx, auth.RefreshToken{Hash: hash, Family: "f", Parent: parent, Subject: subject, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	create("root", "")
	create("kept", "root")
	create("sibling", "root")
	create("other", "")
	create("cousin", "other")
	create("first", "") // no parent: nobody's sibling

	if got, err := repo.Consume(ctx, "kept"); err != nil || got.Reused {
		t.Fatalf("Consume(kept) = reused %v, %v, want a first use", got.Reused, err)
	}

	if got, err := repo.Consume(ctx, "sibling"); err != nil || !got.Reused {
		t.Errorf("Consume(sibling) = reused %v, %v, want it retired with its sibling", got.Reused, err)
	}
	for _, hash := range []string{"cousin", "root", "first"} {
		if got, err := repo.Consume(ctx, hash); err != nil || got.Reused {
			t.Errorf("Consume(%s) = reused %v, %v, want it untouched", hash, got.Reused, err)
		}
	}
}

// A changed credential ends every session of its user, and nobody else's.
func TestRevokeUserRemovesEveryTokenOfTheUserOnly(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	users := user.NewRepository(pool)
	repo := session.NewRepository(pool)
	ctx := t.Context()

	ada, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	grace, err := users.Create(ctx, "grace@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	for hash, owner := range map[string]int64{"phone": ada.ID, "laptop": ada.ID, "other": grace.ID} {
		token := auth.RefreshToken{Hash: hash, Family: hash, Subject: strconv.FormatInt(owner, 10), ExpiresAt: time.Now().Add(time.Hour)}
		if err := repo.Create(ctx, token); err != nil {
			t.Fatal(err)
		}
	}

	if err := repo.RevokeUser(ctx, ada.ID); err != nil {
		t.Fatalf("RevokeUser() = %v", err)
	}

	for _, hash := range []string{"phone", "laptop"} {
		if _, err := repo.Consume(ctx, hash); !errors.Is(err, auth.ErrRefreshTokenNotFound) {
			t.Errorf("Consume(%s) after RevokeUser = %v, want ErrRefreshTokenNotFound", hash, err)
		}
	}
	if _, err := repo.Consume(ctx, "other"); err != nil {
		t.Errorf("Consume() of another user's token = %v, want it untouched", err)
	}
}

// What a user sees of a session: started at the sign-in, used at each
// refresh, and named by the client that last used it.
func TestASessionIsListedWithWhatDescribesIt(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	userID, _ := strconv.ParseInt(subject, 10, 64)
	ctx := t.Context()
	expires := time.Now().Add(time.Hour)

	phone := session.WithUserAgent(ctx, "phone")
	if err := repo.Create(phone, auth.RefreshToken{Hash: "p1", Family: "phone-session", Subject: subject, ExpiresAt: expires}); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if err := repo.Create(session.WithUserAgent(ctx, "laptop"), auth.RefreshToken{Hash: "l1", Family: "laptop-session", Subject: subject, ExpiresAt: expires}); err != nil {
		t.Fatalf("Create() = %v", err)
	}

	before, err := repo.List(ctx, userID)
	if err != nil || len(before) != 2 {
		t.Fatalf("List() = %+v, %v, want two sessions", before, err)
	}

	// The phone refreshes: a rotation with no client named keeps the name,
	// keeps the start and moves the last use.
	if _, err := repo.Consume(ctx, "p1"); err != nil {
		t.Fatalf("Consume() = %v", err)
	}
	if err := repo.Create(ctx, auth.RefreshToken{Hash: "p2", Family: "phone-session", Parent: "p1", Subject: subject, ExpiresAt: expires}); err != nil {
		t.Fatalf("Create() of the next token = %v", err)
	}

	sessions, err := repo.List(ctx, userID)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("List() after a refresh = %+v, %v, want the same two sessions", sessions, err)
	}
	// The most recently used first.
	if sessions[0].ID != "phone-session" || sessions[0].UserAgent != "phone" || sessions[1].ID != "laptop-session" || sessions[1].UserAgent != "laptop" {
		t.Errorf("List() = %+v, want the phone, just used, before the laptop", sessions)
	}
	var started time.Time
	for _, one := range before {
		if one.ID == "phone-session" {
			started = one.StartedAt
		}
	}
	if !sessions[0].StartedAt.Equal(started) || sessions[0].LastUsedAt.Before(sessions[0].StartedAt) {
		t.Errorf("the phone's session = %+v, want it started at %v and used since", sessions[0], started)
	}

	// The next refresh comes from an updated client.
	if _, err := repo.Consume(ctx, "p2"); err != nil {
		t.Fatalf("Consume() = %v", err)
	}
	if err := repo.Create(session.WithUserAgent(ctx, "phone 2.0"), auth.RefreshToken{Hash: "p3", Family: "phone-session", Parent: "p2", Subject: subject, ExpiresAt: expires}); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if sessions, err = repo.List(ctx, userID); err != nil || sessions[0].UserAgent != "phone 2.0" {
		t.Errorf("List() = %+v, %v, want the phone under its new name", sessions, err)
	}
}

// One session ends, or every one but the caller's, and never someone
// else's.
func TestRevokeEndsTheSessionsOfTheUserOnly(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	users := user.NewRepository(pool)
	repo := session.NewRepository(pool)
	ctx := t.Context()

	ada, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	grace, err := users.Create(ctx, "grace@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	for hash, owner := range map[string]int64{"a1": ada.ID, "a2": ada.ID, "a3": ada.ID, "g1": grace.ID} {
		token := auth.RefreshToken{Hash: hash, Family: "session-" + hash, Subject: strconv.FormatInt(owner, 10), ExpiresAt: time.Now().Add(time.Hour)}
		if err := repo.Create(ctx, token); err != nil {
			t.Fatal(err)
		}
	}

	if err := repo.Revoke(ctx, ada.ID, "session-g1"); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("Revoke() of someone else's session = %v, want ErrNotFound", err)
	}
	if err := repo.Revoke(ctx, ada.ID, "session-a1"); err != nil {
		t.Errorf("Revoke() = %v", err)
	}
	if err := repo.Revoke(ctx, ada.ID, "session-a1"); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("Revoke() of a session that ended = %v, want ErrNotFound", err)
	}

	if err := repo.RevokeOthers(ctx, ada.ID, "session-a2"); err != nil {
		t.Fatalf("RevokeOthers() = %v", err)
	}
	left, err := repo.List(ctx, ada.ID)
	if err != nil || len(left) != 1 || left[0].ID != "session-a2" {
		t.Errorf("List() = %+v, %v, want only the session that was kept", left, err)
	}
	if others, err := repo.List(ctx, grace.ID); err != nil || len(others) != 1 {
		t.Errorf("List() of the other user = %+v, %v, want her session untouched", others, err)
	}
}

// A refresh in flight must not outlive a revocation. The next token is not
// stored once its parent is gone, and it waits for a revocation that has
// not committed yet instead of slipping in beside it.
func TestTheNextTokenIsNotStoredOnceItsSessionWasRevoked(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	owner, err := user.NewRepository(pool).Create(t.Context(), "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	repo := session.NewRepository(pool)
	subject := strconv.FormatInt(owner.ID, 10)
	ctx := t.Context()
	expires := time.Now().Add(time.Hour)

	if err := repo.Create(ctx, auth.RefreshToken{Hash: "h1", Family: "f", Subject: subject, ExpiresAt: expires}); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if _, err := repo.Consume(ctx, "h1"); err != nil {
		t.Fatalf("Consume() = %v", err)
	}

	// The revocation deletes inside a transaction that stays open while the
	// rotation tries to store the next token.
	deleted, commit, created := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	// Also when the test fails early: the transaction must not stay open.
	release := sync.OnceFunc(func() { close(commit) })
	defer release()
	revoked := make(chan error, 1)
	go func() {
		revoked <- postgres.Transact(ctx, pool, func(ctx context.Context) error {
			if err := repo.RevokeUser(ctx, owner.ID); err != nil {
				return err
			}
			close(deleted)
			<-commit
			return nil
		})
	}()
	select {
	case <-deleted:
	case err := <-revoked:
		t.Fatalf("the revocation ended before it deleted: %v", err)
	}
	go func() {
		created <- repo.Create(ctx, auth.RefreshToken{Hash: "h2", Family: "f", Parent: "h1", Subject: subject, ExpiresAt: expires})
	}()

	select {
	case err := <-created:
		t.Fatalf("Create() returned %v while the revocation was open, want it to wait", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-revoked; err != nil {
		t.Fatalf("the revocation = %v", err)
	}
	if err := <-created; !errors.Is(err, auth.ErrRefreshTokenNotFound) {
		t.Errorf("Create() after the revocation = %v, want ErrRefreshTokenNotFound", err)
	}
	if left, err := repo.List(ctx, owner.ID); err != nil || len(left) != 0 {
		t.Errorf("List() = %+v, %v, want no session left", left, err)
	}
}

// The other order: the next token is stored first, in a transaction that
// has not committed when the revocation starts. The revocation waits for
// it, and then deletes the new token with the rest.
func TestARevocationWaitsForATokenBeingStoredAndDeletesIt(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	owner, err := user.NewRepository(pool).Create(t.Context(), "ada@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	repo := session.NewRepository(pool)
	subject := strconv.FormatInt(owner.ID, 10)
	ctx := t.Context()
	expires := time.Now().Add(time.Hour)

	if err := repo.Create(ctx, auth.RefreshToken{Hash: "h1", Family: "f", Subject: subject, ExpiresAt: expires}); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if _, err := repo.Consume(ctx, "h1"); err != nil {
		t.Fatalf("Consume() = %v", err)
	}

	stored, commit := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(commit) })
	defer release()
	rotated, revoked := make(chan error, 1), make(chan error, 1)
	go func() {
		rotated <- postgres.Transact(ctx, pool, func(ctx context.Context) error {
			if err := repo.Create(ctx, auth.RefreshToken{Hash: "h2", Family: "f", Parent: "h1", Subject: subject, ExpiresAt: expires}); err != nil {
				return err
			}
			close(stored)
			<-commit
			return nil
		})
	}()
	select {
	case <-stored:
	case err := <-rotated:
		t.Fatalf("the rotation ended before it stored the token: %v", err)
	}

	for name, revoke := range map[string]func() error{
		"RevokeUser":   func() error { return repo.RevokeUser(ctx, owner.ID) },
		"RevokeFamily": func() error { return repo.RevokeFamily(ctx, "f") },
		"Revoke":       func() error { return repo.Revoke(ctx, owner.ID, "f") },
	} {
		go func() { revoked <- revoke() }()
		select {
		case err := <-revoked:
			t.Fatalf("%s returned %v while the rotation was open, want it to wait", name, err)
		case <-time.After(200 * time.Millisecond):
		}
	}

	release()
	if err := <-rotated; err != nil {
		t.Fatalf("the rotation = %v", err)
	}
	// The first one to run deletes the session; Revoke may then find none.
	for range 3 {
		if err := <-revoked; err != nil && !errors.Is(err, session.ErrNotFound) {
			t.Errorf("a revocation = %v", err)
		}
	}
	if left, err := repo.List(ctx, owner.ID); err != nil || len(left) != 0 {
		t.Errorf("List() = %+v, %v, want the token stored during the revocation gone with its session", left, err)
	}
	if _, err := repo.Consume(ctx, "h2"); !errors.Is(err, auth.ErrRefreshTokenNotFound) {
		t.Errorf("Consume() of the token stored during the revocation = %v, want ErrRefreshTokenNotFound", err)
	}
}

// A session whose token was used and never replaced cannot be refreshed: it
// is not listed, and it is not one to keep.
func TestASessionWithNoTokenLeftToUseIsNotListed(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	userID, _ := strconv.ParseInt(subject, 10, 64)
	ctx := t.Context()
	expires := time.Now().Add(time.Hour)

	for _, hash := range []string{"dead", "live"} {
		if err := repo.Create(ctx, auth.RefreshToken{Hash: hash, Family: hash + "-session", Subject: subject, ExpiresAt: expires}); err != nil {
			t.Fatalf("Create() = %v", err)
		}
	}
	if _, err := repo.Consume(ctx, "dead"); err != nil {
		t.Fatalf("Consume() = %v", err)
	}

	sessions, err := repo.List(ctx, userID)
	if err != nil || len(sessions) != 1 || sessions[0].ID != "live-session" {
		t.Errorf("List() = %+v, %v, want only the session that can be refreshed", sessions, err)
	}
	if err := repo.RevokeOthers(ctx, userID, "dead-session"); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("RevokeOthers() keeping a session that ended = %v, want ErrNotFound", err)
	}
	if sessions, err = repo.List(ctx, userID); err != nil || len(sessions) != 1 {
		t.Errorf("List() = %+v, %v, want the live session untouched by the refused call", sessions, err)
	}
}

// The User-Agent header is the client's bytes. What the database would
// refuse is dropped, so a strange header does not fail a sign-in.
func TestAUserAgentTheDatabaseWouldRefuseIsCleaned(t *testing.T) {
	t.Parallel()
	repo, subject := newRepository(t)
	userID, _ := strconv.ParseInt(subject, 10, 64)

	ctx := session.WithUserAgent(t.Context(), "curl\xff/8\x00.0 "+strings.Repeat("é", 400))
	if err := repo.Create(ctx, auth.RefreshToken{Hash: "h", Family: "f", Subject: subject, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("Create() with a User-Agent that is not text = %v", err)
	}
	sessions, err := repo.List(ctx, userID)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("List() = %+v, %v, want the session", sessions, err)
	}
	got := sessions[0].UserAgent
	if !strings.HasPrefix(got, "curl/8.0 é") || !utf8.ValidString(got) || len(got) > 512 {
		t.Errorf("the stored User-Agent = %q (%d bytes), want the text of it, cut to 512 bytes", got, len(got))
	}
}
