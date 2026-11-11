package transport

import (
	"context"
	"errors"
	"net/http"

	"github.com/agentclouddrive/agent-clouddrive/internal/bff"
	"github.com/agentclouddrive/agent-clouddrive/internal/domain"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol"
)

func (a *API) bffCookie(c *app.RequestContext, name, value string, maxAge int, path string, httpOnly bool) {
	c.SetCookie(name, value, maxAge, path, "", protocol.CookieSameSiteLaxMode, a.BFF.CookieSecure(), httpOnly)
}

func (a *API) clearBFFCookie(c *app.RequestContext, name, path string, httpOnly bool) {
	a.bffCookie(c, name, "", -1, path, httpOnly)
}

func (a *API) bffError(c *app.RequestContext, e error) {
	switch {
	case errors.Is(e, bff.ErrInvalidTransaction):
		c.JSON(http.StatusBadRequest, map[string]any{"error": domain.NewError(domain.InvalidArgument, "invalid login transaction")})
	case errors.Is(e, bff.ErrUnauthenticated):
		c.JSON(http.StatusUnauthorized, map[string]any{"error": domain.NewError(domain.Unauthenticated, "authentication required")})
	case errors.Is(e, bff.ErrCSRF):
		c.JSON(http.StatusForbidden, map[string]any{"error": domain.NewError(domain.AccessDenied, "csrf validation failed")})
	case errors.Is(e, bff.ErrOrganizationScope):
		c.JSON(http.StatusServiceUnavailable, map[string]any{"error": domain.NewError(domain.DependencyUnavailable, "organization authorization is not ready")})
	default:
		c.JSON(http.StatusServiceUnavailable, map[string]any{"error": domain.NewError(domain.DependencyUnavailable, "authentication service unavailable")})
	}
}

func (a *API) bffLogin(ctx context.Context, c *app.RequestContext) {
	login, e := a.BFF.BeginLogin(ctx)
	if e != nil {
		a.bffError(c, e)
		return
	}
	a.bffCookie(c, bff.TransactionCookieName, login.Cookie, login.MaxAge, bff.TransactionCookiePath, true)
	c.Redirect(http.StatusFound, []byte(login.URL))
}

func (a *API) bffCallback(ctx context.Context, c *app.RequestContext) {
	if c.Query("error") != "" {
		a.clearBFFCookie(c, bff.TransactionCookieName, bff.TransactionCookiePath, true)
		a.clearBFFCookie(c, bff.ReauthCookieName, bff.TransactionCookiePath, true)
		a.bffError(c, bff.ErrInvalidTransaction)
		return
	}
	state := c.Query("state")
	code := c.Query("code")
	cookie := string(c.Cookie(bff.TransactionCookieName))
	result, e := a.BFF.CompleteLogin(ctx, cookie, state, code)
	if e != nil {
		a.clearBFFCookie(c, bff.TransactionCookieName, bff.TransactionCookiePath, true)
		if errors.Is(e, bff.ErrOrganizationScope) {
			// The first authorization grant was created before the personal
			// organization role existed. Repeat the authorization exactly
			// once with fresh state/nonce; it now sees the organization role.
			if string(c.Cookie(bff.ReauthCookieName)) == "1" {
				a.clearBFFCookie(c, bff.ReauthCookieName, bff.TransactionCookiePath, true)
				a.bffError(c, bff.ErrOrganizationScope)
				return
			}
			a.bffCookie(c, bff.ReauthCookieName, "1", 120, bff.TransactionCookiePath, true)
			c.Redirect(http.StatusFound, []byte("/drive/auth/login"))
			return
		}
		a.bffError(c, e)
		return
	}
	a.clearBFFCookie(c, bff.TransactionCookieName, bff.TransactionCookiePath, true)
	a.clearBFFCookie(c, bff.ReauthCookieName, bff.TransactionCookiePath, true)
	a.bffCookie(c, bff.SessionCookieName, result.SessionID, result.MaxAge, bff.SessionCookiePath, true)
	a.bffCookie(c, bff.CSRFCookieName, result.CSRF, result.MaxAge, bff.SessionCookiePath, false)
	c.Redirect(http.StatusFound, []byte("/drive/"))
}

func (a *API) bffLogout(ctx context.Context, c *app.RequestContext) {
	sessionID := string(c.Cookie(bff.SessionCookieName))
	csrf := string(c.GetHeader("X-CSRF-Token"))
	result, e := a.BFF.Logout(ctx, sessionID, csrf)
	if e != nil {
		a.bffError(c, e)
		return
	}
	// Deliberately no Set-Cookie here. Session and CSRF cookies are written only
	// by a successful /drive/auth/callback; a late logout response therefore
	// cannot clear a transaction or a session created by another tab. The
	// server-side row is deleted, so any residual cookie is a dead key.
	// The URL contains id_token_hint and must never be logged.
	c.JSON(http.StatusOK, map[string]any{
		"logged_out": true,
		"sso_logout": result.SSOLogout,
		"logout_url": result.URL,
		"state":      result.State,
	})
}

func (a *API) bffSession(ctx context.Context, c *app.RequestContext) {
	info, e := a.BFF.Session(ctx, string(c.Cookie(bff.SessionCookieName)))
	if e != nil {
		// No cookie mutation: a late 401 must not clear a session established by
		// another tab. Only the callback writes session/csrf cookies.
		a.bffError(c, e)
		return
	}
	c.JSON(http.StatusOK, map[string]any{
		"issuer":     info.Issuer,
		"subject":    info.Subject,
		"expires_at": info.ExpiresAt,
	})
}
