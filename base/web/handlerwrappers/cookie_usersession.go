package handlerwrappers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/x64c/pola/base/errs"
	"github.com/x64c/pola/base/framework"
	"github.com/x64c/pola/base/kvdbs"
	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/responses"
	"github.com/x64c/pola/base/web/session"
	"github.com/x64c/pola/base/web/session/cookie"
)

type CookieUserSession[UID comparable] struct {
	AppProvider framework.AppProviderFunc
	// ParseUID converts the stored identity into the app's UID type. What is
	// stored is always a string — that is what a KVDB holds — so this is where
	// a string becomes an identity.
	//
	// It MUST return an error for any string that does not name one, the empty
	// string included. Nothing else can make that judgement: only the app knows
	// what its UID type admits, and a ParseUID that accepts "" turns a session
	// carrying no identity into an authenticated principal.
	//
	// The middleware deliberately does NOT pre-check "" before calling this.
	// ParseUID must already reject it — apps call ParseUID from their own
	// sites too, so it can never assume a sanitized caller — and a
	// middleware-side guard would therefore be a second check of the same
	// string on every authenticated request, while teaching parser authors
	// that someone else handles the empty case. There is one judge, it is
	// this function, and its contract is total. (A parse failure is answered
	// as an invalid session — cookie cleared, redirect to login — never a
	// bare error page; see authenticateCookieSession.)
	ParseUID func(string) (UID, error)
}

func (m *CookieUserSession[UID]) Wrap(inner http.Handler) (http.Handler, error) {
	appCore := m.AppProvider().AppCore()
	return &cookieUserSessionHandler[UID]{m: m, appCore: appCore, sessHandle: appCore.SessionHandle(), inner: inner}, nil
}

// cookieUserSessionHandler is one mounted CookieUserSession: for each host it
// serves, the cookie session manager that host has its user sessions from and
// the authenticating handler its expiry mode calls for.
type cookieUserSessionHandler[UID comparable] struct {
	m          *CookieUserSession[UID]
	appCore    *framework.Core
	sessHandle framework.ServiceHandle[*session.Service]
	inner      http.Handler
	hosts      perHost[cookieUserSessionOfHost]
}

// cookieUserSessionOfHost is what cookieUserSessionHandler holds for one host.
type cookieUserSessionOfHost struct {
	mgr  *cookie.UserSessionManager
	auth http.Handler // authenticates against mgr, then calls the handler behind
}

var _ web.HostBinder = (*cookieUserSessionHandler[string])(nil)

// BindHost takes the cookie session manager host has its user sessions from
// and builds the handler that authenticates against it: on a router that
// serves two hosts, each host's requests are authenticated against that
// host's sessions — the same sessions, when the two hosts share them.
func (h *cookieUserSessionHandler[UID]) BindHost(host *web.Host) error {
	mgr, _, err := cookieSessionManagersOfHost(h.appCore, host, "CookieUserSession")
	if err != nil {
		return err
	}
	if mgr == nil {
		return fmt.Errorf("CookieUserSession: host %q has no user cookie sessions prepared — it needs a \"user\" shape in .web-cookie-session.json and a PrepareUserCookieSessions call", host.Name)
	}
	var auth http.Handler
	switch mgr.Conf.ExpireMode {
	case cookie.ExpireAbsolute:
		auth = h.m.absoluteExpHandler(h.inner, mgr, host)
	case cookie.ExpireSliding:
		auth = h.m.slidingExpHandler(h.inner, mgr, host)
	default:
		// Unreachable with valid config — ExpireMode is validated when the sessions are prepared.
		return fmt.Errorf("CookieUserSession: invalid cookie session expiration mode %q", mgr.Conf.ExpireMode)
	}
	h.hosts.bind(host, cookieUserSessionOfHost{mgr: mgr, auth: auth})
	return nil
}

// ServeHTTP gates, then authenticates. Gate: reject when the cookie protocol
// isn't serving. Lifecycle comes from the framework handle (un-admitted =
// stopped, terminating, or never wired); the protocol's own on/off switch
// stays the manager's. Additive protocol → can't attach identity → 503.
func (h *cookieUserSessionHandler[UID]) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	of, ok := h.hosts.forRequest(r)
	if !ok {
		refuseUnbound(w, r, "CookieUserSession")
		return
	}
	if _, ok := h.sessHandle.Get(); !ok || !of.mgr.Enabled() {
		responses.WriteErrorJSON(w, http.StatusServiceUnavailable, errs.SessionServiceUnavailable.WithDetail("cookie user session"))
		return
	}
	of.auth.ServeHTTP(w, r)
}

// authenticateCookieSession resolves the request's user session against mgr.
// sealedCookieValue is the session cookie's value as the request carried it:
// what a sliding extension sets again.
func (m *CookieUserSession[UID]) authenticateCookieSession(
	w http.ResponseWriter, r *http.Request, mgr *cookie.UserSessionManager, host *web.Host,
) (
	ctx context.Context, sealedCookieValue string, sessionID string, uidStr string, ok bool, // ok to proceed
) {
	ctx = r.Context()
	sessionID, sealedCookieValue, present, err := mgr.OpenCookie(r)
	if !present {
		// Session Cookie Not Found = Non-login Hit to Auth-protected Endpoints
		// Redirect to Login page setting Intended URI Cookie
		mgr.SetIntendedURICookie(w, r)
		http.Redirect(w, r, mgr.LoginLocation(r)+"?endpoint=protected", http.StatusSeeOther)
		return nil, "", "", "", false
	}
	if err != nil {
		if errors.Is(err, cookie.ErrAmbiguousCookie) {
			// Two cookies name different sessions: one was planted. Refused
			// with every cookie left as it is — clearing would remove only
			// the genuine one and make the planted one the session.
			responses.WriteErrorJSON(w, http.StatusBadRequest, errs.InvalidCookie.WithDetail("conflicting session cookies").WithCause(err))
			return nil, "", "", "", false
		}
		// The cookie names no readable session (garbage, or sealed under a
		// retired key). Answered like any other invalid session: end it and
		// send the human back to login. A bare error here would strand the
		// browser — the cookie would be re-presented on every request.
		mgr.DeleteCookie(w)
		mgr.SetIntendedURICookie(w, r)
		http.Redirect(w, r, mgr.LoginLocation(r)+"?session=invalid", http.StatusSeeOther)
		return nil, "", "", "", false
	}

	row, err := mgr.FetchSession(ctx, sessionID)
	if err != nil {
		responses.WriteErrorJSON(w, http.StatusInternalServerError, errs.KVDB.WithDetail("failed to check session").WithCause(err))
		return nil, "", "", "", false
	}
	if row == nil {
		// Session Not Found. Session might have been Expired.
		// Redirect to Login page Clearing Session Cookie
		mgr.DeleteCookie(w)
		mgr.SetIntendedURICookie(w, r)
		http.Redirect(w, r, mgr.LoginLocation(r)+"?session=expired", http.StatusSeeOther)
		return nil, "", "", "", false
	}
	uidStr = row.UID

	uid, err := m.ParseUID(uidStr)
	if err != nil {
		// The row exists but its identity does not parse — a corrupt session,
		// not a server fault. Answered like any other invalid session: end it
		// (row + cookie) and send the human back to login. A bare error here
		// would strand the browser in a loop — the cookie would re-present
		// the same corrupt row on every request with no way back.
		_ = mgr.DeleteSessionKVDB(ctx, sessionID)
		mgr.DeleteCookie(w)
		mgr.SetIntendedURICookie(w, r)
		http.Redirect(w, r, mgr.LoginLocation(r)+"?session=invalid", http.StatusSeeOther)
		return nil, "", "", "", false
	}

	ctx = cookie.WithUserSessionData(ctx, cookie.NewUserSessionData(mgr, host, sessionID, uidStr, uid, row.CSRF))
	return ctx, sealedCookieValue, sessionID, uidStr, true
}

func (m *CookieUserSession[UID]) absoluteExpHandler(inner http.Handler, mgr *cookie.UserSessionManager, host *web.Host) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, _, _, _, ok := m.authenticateCookieSession(w, r, mgr, host)
		if !ok {
			return
		}
		inner.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (m *CookieUserSession[UID]) slidingExpHandler(inner http.Handler, mgr *cookie.UserSessionManager, host *web.Host) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, sealedCookieValue, sessionID, uidStr, ok := m.authenticateCookieSession(w, r, mgr, host)
		if !ok {
			return
		}

		ttl, state, err := mgr.KVDB.TTL(ctx, mgr.SessionRowKey(sessionID))
		if err == nil && state == kvdbs.TTLExpiring && ttl < time.Duration(mgr.Conf.ExtendThreshold)*time.Second {
			mgr.ExtendSession(ctx, w, sessionID, uidStr, sealedCookieValue)
		}

		inner.ServeHTTP(w, r.WithContext(ctx))
	})
}
