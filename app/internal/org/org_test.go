package org_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/imlargo/medusa/auth"

	"github.com/imlargo/medusa/app/internal/org"
)

func TestARoleAllowsWhatTheOnesBelowItAllow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		role org.Role
		want []string
	}{
		{org.RoleOwner, []string{org.PermissionWrite, org.PermissionWriteMembers, org.PermissionDelete}},
		{org.RoleAdmin, []string{org.PermissionWrite, org.PermissionWriteMembers}},
		{org.RoleMember, nil},
		{org.Role("guest"), nil},
	}
	for _, tt := range tests {
		if got := tt.role.Permissions(); !slices.Equal(got, tt.want) {
			t.Errorf("%q.Permissions() = %v, want %v", tt.role, got, tt.want)
		}
	}

	if org.Role("guest").Valid() || org.Role("").Valid() {
		t.Error("Valid() = true for something that is not a role")
	}
}

func TestANameIsStoredWithoutTheSpaceAroundIt(t *testing.T) {
	t.Parallel()

	if got, err := org.NormalizeName("  Analytical Engines \n"); err != nil || got != "Analytical Engines" {
		t.Errorf("NormalizeName() = %q, %v, want the name trimmed", got, err)
	}
	// A name goes into the subject of a mail: it is one line.
	if got, err := org.NormalizeName("Analytical\r\nEngines\x00  Ltd"); err != nil || got != "Analytical Engines Ltd" {
		t.Errorf("NormalizeName() of a name with line breaks = %q, %v, want it on one line", got, err)
	}
	if _, err := org.NormalizeName(" \t "); !errors.Is(err, org.ErrNameRequired) {
		t.Errorf("NormalizeName() of blanks = %v, want %v", err, org.ErrNameRequired)
	}

	// Counted in characters, as the API's document says.
	longest := strings.Repeat("é", org.MaxNameLength)
	if got, err := org.NormalizeName(longest); err != nil || got != longest {
		t.Errorf("NormalizeName() of %d characters = %v, want it kept", org.MaxNameLength, err)
	}
	if _, err := org.NormalizeName(longest + "é"); !errors.Is(err, org.ErrNameTooLong) {
		t.Errorf("NormalizeName() of %d characters = %v, want %v", org.MaxNameLength+1, err, org.ErrNameTooLong)
	}
}

// A tenant in the principal is not a membership: a token or a job can
// carry one. Only a request Enter let in has an organization.
func TestOnlyARequestThatEnteredHasAnOrganization(t *testing.T) {
	t.Parallel()

	ctx := auth.WithPrincipal(t.Context(), auth.Principal{Kind: auth.KindUser, Subject: "1", Tenant: "5", Method: auth.MethodJWT})
	if id, userID, err := org.Entered(ctx); err == nil {
		t.Errorf("Entered() on a request that did not enter = %d, %d, want an error", id, userID)
	}
}
