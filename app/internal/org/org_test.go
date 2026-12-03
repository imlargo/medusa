package org_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/imlargo/medusa/app/internal/org"
)

func TestARoleAllowsWhatTheOnesBelowItAllow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		role org.Role
		want []string
	}{
		{org.RoleOwner, []string{org.ScopeManage, org.ScopeManageMembers, org.ScopeDelete}},
		{org.RoleAdmin, []string{org.ScopeManage, org.ScopeManageMembers}},
		{org.RoleMember, nil},
		{org.Role("guest"), nil},
	}
	for _, tt := range tests {
		if got := tt.role.Scopes(); !slices.Equal(got, tt.want) {
			t.Errorf("%q.Scopes() = %v, want %v", tt.role, got, tt.want)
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
	if _, err := org.NormalizeName(" \t "); !errors.Is(err, org.ErrNameRequired) {
		t.Errorf("NormalizeName() of blanks = %v, want %v", err, org.ErrNameRequired)
	}
}
