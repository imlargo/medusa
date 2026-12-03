package org

import (
	"context"
	"errors"

	"github.com/imlargo/medusa/auth"

	"github.com/imlargo/medusa/app/internal/store"
)

// Service holds the rules of organizations and their members.
type Service struct {
	store *store.Store
	orgs  *Repository

	// invitations are the tokens of the links of invitations.
	invitations *auth.OneTimeTokens
}

// NewService builds the service on its repository.
func NewService(store *store.Store, orgs *Repository) *Service {
	return &Service{
		store:       store,
		orgs:        orgs,
		invitations: auth.NewOneTimeTokens(invitationTokens{r: orgs}, purposeInvitation, InvitationTTL),
	}
}

// Create starts an organization that the user owns.
func (s *Service) Create(ctx context.Context, userID int64, name string) (*Organization, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return nil, err
	}

	var created *Organization
	err = s.store.WithTx(ctx, func(ctx context.Context) error {
		id, err := s.orgs.Create(ctx, name)
		if err != nil {
			return err
		}
		if err := s.orgs.AddMember(ctx, id, userID, RoleOwner); err != nil {
			return err
		}
		created, err = s.orgs.Get(ctx, id, userID)
		return err
	})
	return created, err
}

// List returns up to limit organizations the user belongs to, by ID,
// starting after the one with the ID after.
func (s *Service) List(ctx context.Context, userID, after int64, limit int) ([]Organization, error) {
	return s.orgs.ListOfUser(ctx, userID, after, limit)
}

// Get returns the organization as the user sees it, and ErrNotFound when
// the user is not a member of it.
func (s *Service) Get(ctx context.Context, id, userID int64) (*Organization, error) {
	return s.orgs.Get(ctx, id, userID)
}

// RoleOf returns what the user is in the organization. It is ErrNotFound
// when there is no such organization or the user is not in it: the two
// read the same from outside.
func (s *Service) RoleOf(ctx context.Context, id, userID int64) (Role, error) {
	role, err := s.orgs.Role(ctx, id, userID)
	if errors.Is(err, ErrMemberNotFound) {
		return "", ErrNotFound.WithCause(err)
	}
	return role, err
}

// Rename gives the organization another name, and returns it as the user
// sees it.
func (s *Service) Rename(ctx context.Context, id, userID int64, name string) (*Organization, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return nil, err
	}

	var renamed *Organization
	err = s.store.WithTx(ctx, func(ctx context.Context) error {
		if err := s.orgs.Rename(ctx, id, name); err != nil {
			return err
		}
		renamed, err = s.orgs.Get(ctx, id, userID)
		return err
	})
	return renamed, err
}

// Delete removes the organization, with the memberships and the
// invitations in it. Who may is the route's to say, from the role read
// when the request came in. It holds the organization as a change of
// members does, for the order of its locks and not for a role.
func (s *Service) Delete(ctx context.Context, id int64) error {
	// The invitations first, and not by the cascade: an accept holds its
	// invitation and then needs the organization for the membership, so a
	// delete that held the organization and waited for the invitation
	// would meet it in a deadlock.
	return s.changeMembers(ctx, id, func(ctx context.Context) error {
		if err := s.orgs.DeleteInvitations(ctx, id); err != nil {
			return err
		}
		return s.orgs.Delete(ctx, id)
	})
}

// Members returns up to limit members of the organization, by user ID,
// starting after the user with the ID after.
func (s *Service) Members(ctx context.Context, id, after int64, limit int) ([]Member, error) {
	return s.orgs.Members(ctx, id, after, limit)
}

// SetRole makes the member userID a role, on behalf of the member actorID.
// It is ErrRoleNotAllowed when the actor's own role does not reach the
// member or the new role, and ErrLastOwner when the organization would be
// left without an owner.
func (s *Service) SetRole(ctx context.Context, id, actorID, userID int64, role Role) (*Member, error) {
	var changed *Member
	err := s.changeMembers(ctx, id, func(ctx context.Context) error {
		current, err := s.orgs.Role(ctx, id, userID)
		if err != nil {
			return err
		}
		if err := s.reach(ctx, id, actorID, current, role); err != nil {
			return err
		}
		if role != RoleOwner {
			if err := s.keepsAnOwner(ctx, id, current); err != nil {
				return err
			}
		}
		if err := s.orgs.SetRole(ctx, id, userID, role); err != nil {
			return err
		}
		changed, err = s.orgs.Member(ctx, id, userID)
		return err
	})
	return changed, err
}

// RemoveMember ends the membership of userID, on behalf of the member
// actorID. It refuses what SetRole refuses.
func (s *Service) RemoveMember(ctx context.Context, id, actorID, userID int64) error {
	return s.changeMembers(ctx, id, func(ctx context.Context) error {
		current, err := s.orgs.Role(ctx, id, userID)
		if err != nil {
			return err
		}
		if err := s.reach(ctx, id, actorID, current, current); err != nil {
			return err
		}
		if err := s.keepsAnOwner(ctx, id, current); err != nil {
			return err
		}
		return s.orgs.RemoveMember(ctx, id, userID)
	})
}

// Leave ends the user's own membership, which any member may do. It is
// ErrLastOwner for the only owner.
func (s *Service) Leave(ctx context.Context, id, userID int64) error {
	return s.changeMembers(ctx, id, func(ctx context.Context) error {
		current, err := s.RoleOf(ctx, id, userID)
		if err != nil {
			return err
		}
		if err := s.keepsAnOwner(ctx, id, current); err != nil {
			return err
		}
		return s.orgs.RemoveMember(ctx, id, userID)
	})
}

// changeMembers runs fn in a transaction that holds the organization, so
// the roles fn reads are the ones its write is decided on: two owners who
// step down at once take turns, and the second finds itself the last.
func (s *Service) changeMembers(ctx context.Context, id int64, fn func(ctx context.Context) error) error {
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		if err := s.orgs.Lock(ctx, id); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// reach checks that the actor may turn a member who is current into role.
// The actor's role is read here, in the transaction of the change, and not
// taken from the request: it may have changed since the request was let in.
func (s *Service) reach(ctx context.Context, id, actorID int64, current, role Role) error {
	actor, err := s.RoleOf(ctx, id, actorID)
	if err != nil {
		return err
	}
	if !actor.mayChange(current, role) {
		return ErrRoleNotAllowed
	}
	return nil
}

// keepsAnOwner refuses a change that takes the owner role from the only
// member who has it. leaving is the role the member has before the change.
func (s *Service) keepsAnOwner(ctx context.Context, id int64, leaving Role) error {
	if leaving != RoleOwner {
		return nil
	}
	owners, err := s.orgs.CountWithRole(ctx, id, RoleOwner)
	if err != nil {
		return err
	}
	if owners <= 1 {
		return ErrLastOwner
	}
	return nil
}
