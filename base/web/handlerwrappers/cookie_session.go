package handlerwrappers

import (
	"fmt"
	"net/http"

	"github.com/x64c/pola/base/errs"
	"github.com/x64c/pola/base/framework"
	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/responses"
	"github.com/x64c/pola/base/web/session"
	"github.com/x64c/pola/base/web/session/cookie"
)

// CookieSession gates an endpoint on the cookie session protocol being in
// service. It rejects with 503 SessionServiceUnavailable when the protocol
// isn't serving — the session service is not admitted for use (its framework
// handle answers the lifecycle question), or the cookie protocol is disabled
// (the manager's own switch) — and otherwise passes the request through
// unchanged.
//
// It produces no SessionData. CookieUserSession is this gate plus user-identity
// resolution; use CookieSession on routes that depend on the cookie subsystem
// but carry no user identity — so a disabled/stopped protocol closes them up
// front instead of doing work that can't complete.
type CookieSession struct {
	AppProvider framework.AppProviderFunc
}

func (m *CookieSession) Wrap(inner http.Handler) (http.Handler, error) {
	appCore := m.AppProvider().AppCore()
	return &cookieSessionHandler{appCore: appCore, sessHandle: appCore.SessionHandle(), inner: inner}, nil
}

// cookieSessionHandler is one mounted CookieSession: the cookie session
// managers of each host it serves, and the handler behind it.
type cookieSessionHandler struct {
	appCore    *framework.Core
	sessHandle framework.ServiceHandle[*session.Service]
	inner      http.Handler
	mgrs       perHost[cookieSessionsOfHost]
}

// cookieSessionsOfHost is the cookie session managers of one host; nil for a
// shape the host does not have.
type cookieSessionsOfHost struct {
	user      *cookie.UserSessionManager
	anonymous *cookie.AnonymousSessionManager
}

var _ web.HostBinder = (*cookieSessionHandler)(nil)

// BindHost takes host's cookie session managers: on a router that serves two
// hosts, each host's requests are gated on that host's managers.
func (h *cookieSessionHandler) BindHost(host *web.Host) error {
	user, anonymous, err := cookieSessionManagersOfHost(h.appCore, host, "CookieSession")
	if err != nil {
		return err
	}
	of := cookieSessionsOfHost{user: user, anonymous: anonymous}
	h.mgrs.bind(host, of)
	return nil
}

// ServeHTTP gates on every cookie session manager of the request's host: the
// cookie protocol is in service on a host when all of that host's cookie
// sessions are.
func (h *cookieSessionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	of, ok := h.mgrs.forRequest(r)
	if !ok {
		refuseUnbound(w, r, "CookieSession")
		return
	}
	if _, ok := h.sessHandle.Get(); !ok || (of.user != nil && !of.user.Enabled()) || (of.anonymous != nil && !of.anonymous.Enabled()) {
		responses.WriteErrorJSON(w, http.StatusServiceUnavailable, errs.SessionServiceUnavailable.WithDetail("cookie session"))
		return
	}
	h.inner.ServeHTTP(w, r)
}

// cookieSessionManagersOfHost returns the cookie session managers prepared
// for host, at boot: an error when the session service is missing or the
// host has neither shape prepared. who names the wrapper in the error.
func cookieSessionManagersOfHost(appCore *framework.Core, host *web.Host, who string) (user *cookie.UserSessionManager, anonymous *cookie.AnonymousSessionManager, err error) {
	sessSvc, _ := appCore.SessionHandle().Node().Service().(*session.Service)
	if sessSvc == nil {
		return nil, nil, fmt.Errorf("%s: session service missing — prepare it before wiring this middleware", who)
	}
	user, anonymous = sessSvc.CookieSessionManagersOf(host.Name)
	if user == nil && anonymous == nil {
		return nil, nil, fmt.Errorf("%s: host %q has no cookie sessions prepared — it needs a shape in .web-cookie-session.json and a PrepareUserCookieSessions or PrepareAnonymousCookieSessions call", who, host.Name)
	}
	return user, anonymous, nil
}
