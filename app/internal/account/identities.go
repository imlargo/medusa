package account

import (
	"context"
	"errors"

	"github.com/imlargo/medusa/auth/oidc"

	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/user"
)

// SignInWith signs in the user of an account at an identity provider, as
// the provider vouched for it.
//
// An account that is linked signs in to its user, whatever its email says
// now. One that is not linked signs in by its email, and only when the
// provider verified it: to the user with that address when that user's
// address is verified too, which links the two from then on, or to a new
// user when the address has none. The new user has no password, and gets
// one through a password reset.
//
// A provider account with no verified email is ErrProviderEmailUnverified.
// One whose email belongs to a user that never verified it is
// ErrProviderNotLinked: that user may have been registered by someone
// else, who knows its password and would share the account from then on.
// In both cases the owner signs in with the password and calls Link.
func (s *Service) SignInWith(ctx context.Context, who oidc.Identity) (*Session, error) {
	account, err := s.accountOf(ctx, who)
	if errors.Is(err, user.ErrEmailTaken) || errors.Is(err, ErrProviderAccountTaken) {
		// Another request created the user or the link since this one
		// looked: the first two sign-ins of a provider account, or a
		// registration with its address. What it wrote is there now, and a
		// second look answers by it.
		account, err = s.accountOf(ctx, who)
	}
	if err != nil {
		return nil, err
	}
	return s.sessionFor(ctx, account)
}

// accountOf returns the user who signs in at a provider, linking or
// creating it as SignInWith says.
func (s *Service) accountOf(ctx context.Context, who oidc.Identity) (*user.User, error) {
	var account *user.User
	err := s.store.WithTx(ctx, func(ctx context.Context) error {
		linked, err := s.identities.Get(ctx, who.Provider, who.Subject)
		if err == nil {
			account, err = s.users.Get(ctx, linked.UserID)
			return err
		}
		if !errors.Is(err, identity.ErrNotFound) {
			return err
		}

		if who.Email == "" || !who.EmailVerified {
			return ErrProviderEmailUnverified
		}

		owner, err := s.users.GetByEmail(ctx, who.Email)
		switch {
		case errors.Is(err, user.ErrNotFound):
			if owner, err = s.users.CreateVerified(ctx, who.Email); err != nil {
				return err
			}
			if err := s.store.Publish(ctx, EventRegistered, Registered{UserID: owner.ID}); err != nil {
				return err
			}
		case err != nil:
			return err
		case !owner.EmailVerified():
			return ErrProviderNotLinked
		}

		if err := s.link(ctx, owner.ID, who); err != nil {
			return err
		}
		account = owner
		return nil
	})
	return account, err
}

// LinkIdentity makes an account at an identity provider sign in to the
// user from now on. The caller is signed in as userID, which is what
// allows it: the provider's email does not have to match or be verified.
// The route asks for a user whose own address is verified: one that is not
// may have been registered by someone who does not read that mailbox, and
// a link would outlive the password its owner resets.
//
// A password reset removes the links of the account (ResetPassword).
//
// Linking the account the user already has linked changes nothing. An
// account that signs in to another user is ErrProviderAccountTaken; a user
// who has another account of the provider linked gets
// ErrProviderAlreadyLinked.
func (s *Service) LinkIdentity(ctx context.Context, userID int64, who oidc.Identity) error {
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		linked, err := s.identities.Get(ctx, who.Provider, who.Subject)
		switch {
		case err == nil && linked.UserID == userID:
			return nil
		case err == nil:
			return ErrProviderAccountTaken
		case !errors.Is(err, identity.ErrNotFound):
			return err
		}
		return s.link(ctx, userID, who)
	})
}

// link stores that who signs in to userID, and turns what the table
// refuses into this feature's errors.
func (s *Service) link(ctx context.Context, userID int64, who oidc.Identity) error {
	_, err := s.identities.Create(ctx, identity.Identity{
		Provider: who.Provider,
		Subject:  who.Subject,
		UserID:   userID,
		Email:    user.NormalizeEmail(who.Email),
	})
	switch {
	case errors.Is(err, identity.ErrLinked):
		// Linked by another request since it was looked up.
		return ErrProviderAccountTaken.WithCause(err)
	case errors.Is(err, identity.ErrProviderLinked):
		return ErrProviderAlreadyLinked.WithCause(err)
	}
	return err
}
