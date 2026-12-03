package account

import (
	"context"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/api"
	"github.com/imlargo/medusa/auth"

	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/user"
)

// Credentials are an email and a password, as registration takes them.
type Credentials struct {
	Email    string `json:"email" format:"email" doc:"The account's email, in any letter case"`
	Password string `json:"password" minLength:"1" doc:"The account's password"`
}

// LoginInput is the input of a password login.
type LoginInput struct {
	Body struct {
		Email       string `json:"email" format:"email" doc:"The account's email, in any letter case"`
		Password    string `json:"password" minLength:"1" doc:"The account's password"`
		DeviceToken string `json:"device_token,omitempty" maxLength:"128" doc:"The device_token of the last session this device got for the account, if it kept one. Right after a password reset, the token of the reset link."`
	}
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

// ChangePasswordInput is the input of a change of password.
type ChangePasswordInput struct {
	IdempotencyKey string `header:"Idempotency-Key" doc:"Not accepted on this route: its body carries a password"`
	Body           struct {
		CurrentPassword string `json:"current_password" minLength:"1" doc:"The password the account has now"`
		NewPassword     string `json:"new_password" minLength:"1" doc:"The password it will have"`
	}
}

// ChangeEmailInput is the input that starts a change of address.
type ChangeEmailInput struct {
	IdempotencyKey string `header:"Idempotency-Key" doc:"Not accepted on this route: its body carries a password"`
	Body           struct {
		CurrentPassword string `json:"current_password" minLength:"1" doc:"The account's password"`
		Email           string `json:"email" format:"email" maxLength:"254" doc:"The address the account will have once the link mailed to it is followed"`
	}
}

// ConfirmEmailChangeInput is the input that completes a change of address.
type ConfirmEmailChangeInput struct {
	Body struct {
		Token string `json:"token" minLength:"1" maxLength:"128" doc:"The token of the link that was mailed to the new address"`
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
	return h.service.Login(fromClient(ctx), in.Body.Email, in.Body.Password, in.Body.DeviceToken)
}

// Register creates an account and signs it in.
func (h *Handler) Register(ctx context.Context, in *RegisterInput) (*Session, error) {
	return h.service.Register(fromClient(ctx), in.Body.Email, in.Body.Password)
}

// Refresh trades a refresh token for new tokens.
func (h *Handler) Refresh(ctx context.Context, in *RefreshInput) (*Tokens, error) {
	return h.service.Refresh(fromClient(ctx), in.Body.RefreshToken)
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

// fromClient says what client the request comes from, for the session it
// starts or continues to be recognized by.
func fromClient(ctx context.Context) context.Context {
	if r := api.Request(ctx); r != nil {
		return session.WithUserAgent(ctx, r.UserAgent())
	}
	return ctx
}

// EndSessionInput names the session to end.
type EndSessionInput struct {
	ID string `path:"id" minLength:"1" maxLength:"64" doc:"The id of the session, from the list"`
}

// Sessions lists the signed-in user's sessions, the one of this request
// marked.
func (h *Handler) Sessions(ctx context.Context, _ *struct{}) (*api.List[ActiveSession], error) {
	caller, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}

	sessions, err := h.service.Sessions(ctx, userID, caller.Session)
	if err != nil {
		return nil, err
	}
	// All of them: a user has a handful.
	return api.NewList(sessions, 0, nil), nil
}

// EndSession signs one of the user's sessions out.
func (h *Handler) EndSession(ctx context.Context, in *EndSessionInput) (*api.Empty, error) {
	_, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.EndSession(ctx, userID, in.ID)
}

// EndOtherSessions signs the user out everywhere but here.
func (h *Handler) EndOtherSessions(ctx context.Context, _ *struct{}) (*api.Empty, error) {
	caller, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.EndOtherSessions(ctx, userID, caller.Session)
}

// signedIn returns the caller and its user ID.
func signedIn(ctx context.Context) (auth.Principal, int64, error) {
	caller, _ := auth.PrincipalFrom(ctx)
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		// Only reachable if the route is registered without auth.Middleware.
		return auth.Principal{}, 0, medusa.ErrMissingCredentials
	}
	return caller, userID, nil
}

// VerifyEmail verifies the address of the signed-in account, with the token
// of the link mailed to it.
func (h *Handler) VerifyEmail(ctx context.Context, in *VerifyEmailInput) (*api.Empty, error) {
	_, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.VerifyEmail(ctx, userID, in.Body.Token)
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

// ChangePassword replaces the signed-in user's password and signs the
// other sessions out.
func (h *Handler) ChangePassword(ctx context.Context, in *ChangePasswordInput) (*api.Empty, error) {
	caller, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	if in.IdempotencyKey != "" {
		return nil, ErrIdempotencyKeyWithPassword
	}
	return nil, h.service.ChangePassword(ctx, userID, caller.Session, in.Body.CurrentPassword, in.Body.NewPassword)
}

// ChangeEmail has a link mailed to the address the signed-in user wants
// the account to have.
func (h *Handler) ChangeEmail(ctx context.Context, in *ChangeEmailInput) (*api.Empty, error) {
	_, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	if in.IdempotencyKey != "" {
		return nil, ErrIdempotencyKeyWithPassword
	}
	return nil, h.service.RequestEmailChange(ctx, userID, in.Body.CurrentPassword, in.Body.Email)
}

// ConfirmEmailChange gives the signed-in account the address a link was
// mailed to.
func (h *Handler) ConfirmEmailChange(ctx context.Context, in *ConfirmEmailChangeInput) (*api.Empty, error) {
	_, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.ConfirmEmailChange(ctx, userID, in.Body.Token)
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
