package account

import (
	"context"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/api"
	"github.com/imlargo/medusa/auth"

	"github.com/imlargo/medusa/app/internal/user"
)

// Credentials are an email and a password, as login and registration take
// them.
type Credentials struct {
	Email    string `json:"email" format:"email" doc:"The account's email, in any letter case"`
	Password string `json:"password" minLength:"1" doc:"The account's password"`
}

// LoginInput is the input of a password login.
type LoginInput struct {
	Body Credentials
}

// RegisterInput is the input of a registration.
type RegisterInput struct {
	Body Credentials
}

// RefreshInput is the input of a token refresh and of a logout.
type RefreshInput struct {
	Body struct {
		RefreshToken string `json:"refresh_token" minLength:"1" doc:"The refresh token of the session"`
	}
}

// ForgotPasswordInput is the input of a password reset request.
type ForgotPasswordInput struct {
	Body struct {
		Email string `json:"email" format:"email" maxLength:"254" doc:"The email of the account whose password was forgotten"`
	}
}

// ResetPasswordInput is the input that completes a password reset.
type ResetPasswordInput struct {
	Body struct {
		Token    string `json:"token" minLength:"1" maxLength:"128" doc:"The token of the link that was mailed"`
		Password string `json:"password" minLength:"1" doc:"The new password"`
	}
}

// VerifyEmailInput is the input that verifies an address.
type VerifyEmailInput struct {
	Body struct {
		Token string `json:"token" minLength:"1" maxLength:"128" doc:"The token of the link that was mailed"`
	}
}

// Handler serves the account routes. Each method takes its typed input and
// returns the resource or an error; the api battery binds, validates,
// documents and renders them.
type Handler struct {
	service *Service
}

// NewHandler serves the account routes through service.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// Login exchanges credentials for a session.
func (h *Handler) Login(ctx context.Context, in *LoginInput) (*Session, error) {
	return h.service.Login(ctx, in.Body.Email, in.Body.Password)
}

// Register creates an account and signs it in.
func (h *Handler) Register(ctx context.Context, in *RegisterInput) (*Session, error) {
	return h.service.Register(ctx, in.Body.Email, in.Body.Password)
}

// Refresh trades a refresh token for new tokens.
func (h *Handler) Refresh(ctx context.Context, in *RefreshInput) (*Tokens, error) {
	return h.service.Refresh(ctx, in.Body.RefreshToken)
}

// Logout ends the session a refresh token belongs to.
func (h *Handler) Logout(ctx context.Context, in *RefreshInput) (*api.Empty, error) {
	return nil, h.service.Logout(ctx, in.Body.RefreshToken)
}

// ForgotPassword has a reset link mailed to the address, if it has an
// account. The answer does not say whether it has one.
func (h *Handler) ForgotPassword(ctx context.Context, in *ForgotPasswordInput) (*api.Empty, error) {
	return nil, h.service.RequestPasswordReset(ctx, in.Body.Email)
}

// ResetPassword sets a new password with the token of a mailed link.
func (h *Handler) ResetPassword(ctx context.Context, in *ResetPasswordInput) (*api.Empty, error) {
	return nil, h.service.ResetPassword(ctx, in.Body.Token, in.Body.Password)
}

// VerifyEmail verifies the address a link was mailed to.
func (h *Handler) VerifyEmail(ctx context.Context, in *VerifyEmailInput) (*api.Empty, error) {
	return nil, h.service.VerifyEmail(ctx, in.Body.Token)
}

// ResendVerification has the verification link mailed again to the
// signed-in user.
func (h *Handler) ResendVerification(ctx context.Context, _ *struct{}) (*api.Empty, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		return nil, medusa.ErrMissingCredentials
	}
	return nil, h.service.RequestEmailVerification(ctx, userID)
}

// Me returns the signed-in user.
func (h *Handler) Me(ctx context.Context, _ *struct{}) (*user.User, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		// Only reachable if the route is registered without auth.Middleware.
		return nil, medusa.ErrMissingCredentials
	}

	return h.service.Me(ctx, userID)
}
