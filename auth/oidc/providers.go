package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// Names of the providers this package knows.
const (
	NameGoogle    = "google"
	NameMicrosoft = "microsoft"
	NameGitHub    = "github"
)

const (
	googleIssuer    = "https://accounts.google.com"
	microsoftIssuer = "https://login.microsoftonline.com/%s/v2.0"
	githubAPI       = "https://api.github.com"
)

// Google signs users in with a Google account. Its identities are named
// [NameGoogle].
func Google(ctx context.Context, cfg Config, opts ...Option) (*Provider, error) {
	return New(ctx, NameGoogle, googleIssuer, cfg, opts...)
}

// Microsoft signs users in with an account of one Microsoft Entra tenant,
// given by its ID or its domain. Its identities are named [NameMicrosoft].
//
// The shared endpoints ("common", "organizations", "consumers") are
// refused: their tokens name the issuer of the user's own tenant, which
// cannot be checked against one configured here.
//
// An email is verified only when the token carries the "xms_edov" claim as
// true. Entra lets an administrator set a user's email to any value, so the
// address alone proves nothing; add the optional claim to the application's
// registration to link accounts by email.
func Microsoft(ctx context.Context, tenant string, cfg Config, opts ...Option) (*Provider, error) {
	switch strings.ToLower(tenant) {
	case "":
		return nil, errors.New("oidc: microsoft needs a tenant")
	case "common", "organizations", "consumers":
		return nil, fmt.Errorf("oidc: microsoft needs the ID or the domain of one tenant, not %q", tenant)
	}
	verified := func(claims idClaims) bool { return bool(claims.DomainVerified) }
	return discover(ctx, NameMicrosoft, fmt.Sprintf(microsoftIssuer, tenant), cfg, verified, opts)
}

// GitHub signs users in with a GitHub account, over OAuth2: GitHub issues
// no ID token, so who signed in is asked from its API. Its identities are
// named [NameGitHub]. The email is the account's primary address, and only
// when GitHub verified it.
func GitHub(cfg Config, opts ...Option) (*Provider, error) {
	p, err := newProvider(NameGitHub, cfg, opts)
	if err != nil {
		return nil, err
	}
	p.oauth.Endpoint = github.Endpoint
	p.oauth.Scopes = withScopes(cfg, "read:user", "user:email")
	p.identify = func(ctx context.Context, token *oauth2.Token) (Identity, error) {
		return p.githubIdentity(ctx, githubAPI, token)
	}
	return p, nil
}

// maxAPIResponse bounds what is read of an answer of a provider's API.
const maxAPIResponse = 1 << 20

func (p *Provider) githubIdentity(ctx context.Context, api string, token *oauth2.Token) (Identity, error) {
	var account struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := p.getJSON(ctx, api+"/user", token, &account); err != nil {
		return Identity{}, err
	}
	if account.ID == 0 {
		return Identity{}, ErrSignInFailed.WithCause(errors.New("oidc: github returned a user without an ID"))
	}

	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := p.getJSON(ctx, api+"/user/emails", token, &emails); err != nil {
		return Identity{}, err
	}

	identity := Identity{Subject: strconv.FormatInt(account.ID, 10), Name: account.Name}
	if identity.Name == "" {
		identity.Name = account.Login
	}
	for _, address := range emails {
		// Only the primary address that GitHub verified: any other one is
		// either unproven or not the one the user answers at.
		if address.Primary && address.Verified {
			identity.Email, identity.EmailVerified = address.Email, true
		}
	}
	return identity, nil
}

// getJSON reads one resource of a provider's API as the user token is for.
func (p *Provider) getJSON(ctx context.Context, url string, token *oauth2.Token, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("oidc: build the request to %s: %w", p.name, err)
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	req.Header.Set("Accept", "application/json")

	res, err := p.client.Do(req)
	if err != nil {
		return ErrProviderUnavailable.WithCause(fmt.Errorf("oidc: ask %s who signed in: %w", p.name, err))
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode >= http.StatusInternalServerError {
		return ErrProviderUnavailable.WithCause(fmt.Errorf("oidc: %s answered %d", p.name, res.StatusCode))
	}
	if res.StatusCode != http.StatusOK {
		return ErrSignInFailed.WithCause(fmt.Errorf("oidc: %s answered %d", p.name, res.StatusCode))
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAPIResponse)).Decode(into); err != nil {
		return ErrSignInFailed.WithCause(fmt.Errorf("oidc: read the answer of %s: %w", p.name, err))
	}
	return nil
}
