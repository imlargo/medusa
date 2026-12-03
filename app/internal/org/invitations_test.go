package org_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/mail/mailtest"
	"github.com/imlargo/medusa/postgres/events/eventstest"
	"github.com/imlargo/medusa/postgres/queue/queuetest"

	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/org"
)

// link returns the token of a new link for the invitation, as the job that
// mails it gets it.
func (w world) link(t *testing.T, invitationID int64) string {
	t.Helper()
	issued, err := w.service.IssueInvitation(t.Context(), invitationID)
	if err != nil {
		t.Fatalf("IssueInvitation() = %v", err)
	}
	return issued.Token
}

func TestAnInvitedAddressJoinsWithItsLink(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada := w.user(t, "ada@example.com")
	id := w.organization(t, ada, nil)

	// The address has no account yet, and is written as someone types it.
	invited, err := w.service.Invite(ctx, id, ada, " Grace@Example.com ", org.RoleAdmin)
	if err != nil {
		t.Fatalf("Invite() = %v", err)
	}
	if invited.Email != "grace@example.com" || invited.Role != org.RoleAdmin || invited.InvitedBy == nil || *invited.InvitedBy != ada {
		t.Errorf("Invite() = %+v, want the normalized address, the role and who invited", invited)
	}
	if jobs := queuetest.Enqueued[org.InvitationJob](t, w.pool, org.KindInvitation.Name); len(jobs) != 1 || jobs[0].InvitationID != invited.ID {
		t.Errorf("the jobs that mail the invitation = %+v, want one for it", jobs)
	}

	token := w.link(t, invited.ID)

	// The link in other hands: an account with another address.
	mallory := w.user(t, "mallory@example.com")
	if _, err := w.service.Accept(ctx, mallory, token); !errors.Is(err, org.ErrInvitationForAnotherAddress) {
		t.Fatalf("Accept() with the account of another address = %v, want %v", err, org.ErrInvitationForAnotherAddress)
	}

	// Refused, so it still works for the account it was sent to.
	grace := w.user(t, "grace@example.com")
	joined, err := w.service.Accept(ctx, grace, token)
	if err != nil {
		t.Fatalf("Accept() = %v", err)
	}
	if joined.ID != id || joined.Role != org.RoleAdmin {
		t.Errorf("Accept() = %+v, want the organization with the invited role", joined)
	}

	accepted := eventstest.Published[org.InvitationAccepted](t, w.pool, org.EventInvitationAccepted)
	if len(accepted) != 1 || accepted[0].Data.UserID != grace || accepted[0].Data.OrganizationID != id || accepted[0].Data.Role != org.RoleAdmin {
		t.Errorf("the events of the answer = %+v, want one for the new member", accepted)
	}

	if _, err := w.service.Accept(ctx, grace, token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Accept() a second time = %v, want %v", err, auth.ErrInvalidOneTimeToken)
	}
	if waiting, err := w.service.Invitations(ctx, id, 0, 10); err != nil || len(waiting) != 0 {
		t.Errorf("Invitations() after the answer = %+v, %v, want none", waiting, err)
	}
	if _, err := w.service.Invite(ctx, id, ada, "GRACE@example.com", org.RoleMember); !errors.Is(err, org.ErrAlreadyMember) {
		t.Errorf("Invite() of a member = %v, want %v", err, org.ErrAlreadyMember)
	}
}

func TestNobodyInvitesAboveTheirOwnRole(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	owner, admin, member := w.user(t, "owner@example.com"), w.user(t, "admin@example.com"), w.user(t, "member@example.com")
	id := w.organization(t, owner, map[int64]org.Role{admin: org.RoleAdmin, member: org.RoleMember})

	if _, err := w.service.Invite(ctx, id, admin, "new@example.com", org.RoleOwner); !errors.Is(err, org.ErrRoleNotAllowed) {
		t.Errorf("Invite() as owner by an admin = %v, want %v", err, org.ErrRoleNotAllowed)
	}
	if _, err := w.service.Invite(ctx, id, member, "new@example.com", org.RoleMember); !errors.Is(err, org.ErrRoleNotAllowed) {
		t.Errorf("Invite() by a member = %v, want %v", err, org.ErrRoleNotAllowed)
	}
	if _, err := w.service.Invite(ctx, id, owner, "new@example.com", org.Role("guest")); !errors.Is(err, org.ErrRoleNotAllowed) {
		t.Errorf("Invite() as something that is not a role = %v, want %v", err, org.ErrRoleNotAllowed)
	}
	if _, err := w.service.Invite(ctx, id, admin, "new@example.com", org.RoleAdmin); err != nil {
		t.Errorf("Invite() as admin by an admin = %v", err)
	}
	if _, err := w.service.Invite(ctx, id, owner, "other@example.com", org.RoleOwner); err != nil {
		t.Errorf("Invite() as owner by an owner = %v", err)
	}
}

func TestInvitingAgainReplacesTheInvitationAndItsLink(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")
	id := w.organization(t, ada, nil)

	first, err := w.service.Invite(ctx, id, ada, "grace@example.com", org.RoleMember)
	if err != nil {
		t.Fatalf("Invite() = %v", err)
	}
	mailed := w.link(t, first.ID)
	// The job ran twice: the first mail's link is void.
	mailedAgain := w.link(t, first.ID)
	if _, err := w.service.Accept(ctx, grace, mailed); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Accept() with the link of the first of two mails = %v, want %v", err, auth.ErrInvalidOneTimeToken)
	}

	second, err := w.service.Invite(ctx, id, ada, "grace@example.com", org.RoleAdmin)
	if err != nil {
		t.Fatalf("Invite() again = %v", err)
	}
	if second.ID != first.ID || second.Role != org.RoleAdmin {
		t.Errorf("Invite() again = %+v, want the same invitation with the new role", second)
	}
	if _, err := w.service.Accept(ctx, grace, mailedAgain); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Accept() with a link from before the address was invited again = %v, want %v", err, auth.ErrInvalidOneTimeToken)
	}

	joined, err := w.service.Accept(ctx, grace, w.link(t, second.ID))
	if err != nil || joined.Role != org.RoleAdmin {
		t.Errorf("Accept() with the new link = %+v, %v, want the new role", joined, err)
	}
}

func TestAnInvitationIsDeclinedRevokedOrExpires(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")
	id := w.organization(t, ada, nil)
	other := w.organization(t, grace, nil)

	invite := func(email string) *org.Invitation {
		t.Helper()
		invited, err := w.service.Invite(ctx, id, ada, email, org.RoleMember)
		if err != nil {
			t.Fatalf("Invite(%s) = %v", email, err)
		}
		return invited
	}
	gone := func(what, token string) {
		t.Helper()
		if _, err := w.service.Accept(ctx, grace, token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
			t.Errorf("Accept() of an invitation that was %s = %v, want %v", what, err, auth.ErrInvalidOneTimeToken)
		}
	}

	// Declined, which needs no account.
	declined := w.link(t, invite("grace@example.com").ID)
	if err := w.service.Decline(ctx, declined); err != nil {
		t.Fatalf("Decline() = %v", err)
	}
	gone("declined", declined)
	if err := w.service.Decline(ctx, declined); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Decline() a second time = %v, want %v", err, auth.ErrInvalidOneTimeToken)
	}

	// Revoked, by its organization only.
	revoked := invite("grace@example.com")
	token := w.link(t, revoked.ID)
	if err := w.service.Revoke(ctx, other, revoked.ID); !errors.Is(err, org.ErrInvitationNotFound) {
		t.Errorf("Revoke() from another organization = %v, want %v", err, org.ErrInvitationNotFound)
	}
	if err := w.service.Revoke(ctx, id, revoked.ID); err != nil {
		t.Fatalf("Revoke() = %v", err)
	}
	gone("revoked", token)
	if err := w.service.Revoke(ctx, id, revoked.ID); !errors.Is(err, org.ErrInvitationNotFound) {
		t.Errorf("Revoke() a second time = %v, want %v", err, org.ErrInvitationNotFound)
	}

	// Expired: not listed, not mailed, not accepted, and purged.
	expired := invite("grace@example.com")
	token = w.link(t, expired.ID)
	kept := invite("someone@example.com")
	if _, err := w.pool.Exec(ctx, "UPDATE invitations SET expires_at = now() - interval '1 minute' WHERE id = $1", expired.ID); err != nil {
		t.Fatalf("expire the invitation: %v", err)
	}
	gone("left to expire", token)
	if _, err := w.service.IssueInvitation(ctx, expired.ID); !errors.Is(err, org.ErrInvitationNotFound) {
		t.Errorf("IssueInvitation() of an expired invitation = %v, want %v", err, org.ErrInvitationNotFound)
	}
	if waiting, err := w.service.Invitations(ctx, id, 0, 10); err != nil || len(waiting) != 1 || waiting[0].ID != kept.ID {
		t.Errorf("Invitations() = %+v, %v, want only the one that has not expired", waiting, err)
	}
	if purged, err := w.service.PurgeInvitations(ctx); err != nil || purged != 1 {
		t.Errorf("PurgeInvitations() = %d, %v, want the expired one", purged, err)
	}
}

func TestAnOrganizationHasALimitedNumberOfInvitationsWaiting(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada := w.user(t, "ada@example.com")
	id := w.organization(t, ada, nil)

	for i := range org.MaxInvitations {
		if _, err := w.service.Invite(ctx, id, ada, fmt.Sprintf("guest%d@example.com", i), org.RoleMember); err != nil {
			t.Fatalf("Invite() number %d = %v", i+1, err)
		}
	}
	if _, err := w.service.Invite(ctx, id, ada, "one-more@example.com", org.RoleMember); !errors.Is(err, org.ErrTooManyInvitations) {
		t.Errorf("Invite() past the limit = %v, want %v", err, org.ErrTooManyInvitations)
	}
}

// Inviting an address again takes no new place: at the limit, an invitation
// that waits can still be sent again or get another role.
func TestInvitingAgainAtTheLimitIsNotRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada := w.user(t, "ada@example.com")
	id := w.organization(t, ada, nil)

	for i := range org.MaxInvitations {
		if _, err := w.service.Invite(ctx, id, ada, fmt.Sprintf("guest%d@example.com", i), org.RoleMember); err != nil {
			t.Fatalf("Invite() number %d = %v", i+1, err)
		}
	}
	again, err := w.service.Invite(ctx, id, ada, "guest0@example.com", org.RoleAdmin)
	if err != nil || again.Role != org.RoleAdmin {
		t.Errorf("Invite() again at the limit = %+v, %v, want the invitation with its new role", again, err)
	}
}

// Mail is forwarded, and registering an address proves nothing: whoever
// has the link and makes an account with the invited address does not
// join until the mailbox is proved.
func TestAnAccountThatDidNotVerifyTheAddressDoesNotJoin(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada := w.user(t, "ada@example.com")
	id := w.organization(t, ada, nil)

	invited, err := w.service.Invite(ctx, id, ada, "grace@example.com", org.RoleAdmin)
	if err != nil {
		t.Fatalf("Invite() = %v", err)
	}
	token := w.link(t, invited.ID)

	grace := w.unverified(t, "grace@example.com")
	if _, err := w.service.Accept(ctx, grace, token); !errors.Is(err, org.ErrAddressNotVerified) {
		t.Fatalf("Accept() with an address that is not verified = %v, want %v", err, org.ErrAddressNotVerified)
	}
	if _, err := w.service.RoleOf(ctx, id, grace); !errors.Is(err, org.ErrNotFound) {
		t.Errorf("RoleOf() after the refusal = %v, want %v", err, org.ErrNotFound)
	}

	// The link still works once the address is verified.
	if err := w.users.MarkEmailVerified(ctx, grace); err != nil {
		t.Fatalf("MarkEmailVerified() = %v", err)
	}
	joined, err := w.service.Accept(ctx, grace, token)
	if err != nil || joined.Role != org.RoleAdmin {
		t.Errorf("Accept() once verified = %+v, %v, want the organization as an admin", joined, err)
	}
}

// A link is not mailed for an invitation that is gone, and deleting an
// organization takes its invitations with it.
func TestNoLinkIsMadeForAnInvitationThatIsGone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada := w.user(t, "ada@example.com")
	id := w.organization(t, ada, nil)

	invited, err := w.service.Invite(ctx, id, ada, "grace@example.com", org.RoleMember)
	if err != nil {
		t.Fatalf("Invite() = %v", err)
	}
	token := w.link(t, invited.ID)

	if err := w.service.Delete(ctx, id); err != nil {
		t.Fatalf("Delete() = %v", err)
	}
	if _, err := w.service.IssueInvitation(ctx, invited.ID); !errors.Is(err, org.ErrInvitationNotFound) {
		t.Errorf("IssueInvitation() after the organization is deleted = %v, want %v", err, org.ErrInvitationNotFound)
	}
	if err := w.service.Decline(ctx, token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Decline() after the organization is deleted = %v, want %v", err, auth.ErrInvalidOneTimeToken)
	}
}

// The job that mails an invitation, down to the link in the message: the
// token in it is the one that accepts.
func TestTheMailOfAnInvitationCarriesItsLink(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := t.Context()
	ada, grace := w.user(t, "ada@example.com"), w.user(t, "grace@example.com")
	id := w.organization(t, ada, nil)

	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	outbox := &mailtest.Sender{}
	const page = "https://app.example.com/invitation"
	send := org.SendInvitation(w.service, outbox, templates, page)

	invited, err := w.service.Invite(ctx, id, ada, "grace@example.com", org.RoleMember)
	if err != nil {
		t.Fatalf("Invite() = %v", err)
	}
	if err := send(ctx, org.InvitationJob{InvitationID: invited.ID}); err != nil {
		t.Fatalf("the job = %v", err)
	}

	sent := outbox.Sent().To("grace@example.com").Subject("You are invited to Analytical Engines")
	if len(outbox.Sent()) != 1 || len(sent) != 1 {
		t.Fatalf("sent = %+v, want one invitation, to the invited address", outbox.Sent())
	}
	_, token, found := strings.Cut(sent[0].Text, page+"#token=")
	if !found {
		t.Fatalf("the message has no link to %s: %s", page, sent[0].Text)
	}
	token, _, _ = strings.Cut(token, "\n")
	if _, err := w.service.Accept(ctx, grace, strings.TrimSpace(token)); err != nil {
		t.Fatalf("Accept() with the token of the mail = %v", err)
	}

	// The job of an invitation that was answered mails nothing.
	if err := send(ctx, org.InvitationJob{InvitationID: invited.ID}); err != nil {
		t.Errorf("the job of an answered invitation = %v, want nil", err)
	}
	if len(outbox.Sent()) != 1 {
		t.Errorf("sent = %+v, want nothing more", outbox.Sent())
	}
}
