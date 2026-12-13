package oidc

import (
	"net/http"

	"github.com/x64c/pola/base/authn"
	"github.com/x64c/pola/base/errs"
	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/responses"
	"github.com/x64c/pola/base/web/session/cookie"
)

// DirectExchangeCallbackHandler is the HTTP handler for a Direct Code Exchange
// flow's callback endpoint: it consumes the flow ticket, exchanges the
// returned code with the provider itself, resolves the verified identity to
// the app's user through Resolve, opens a cookie session, and finishes the
// login (cookie set; redirect to the intended URI or SuccessPath).
//
// App side registers it like (login: the *oidc.WebLoginConf of this login):
//
//	router.Handle("GET <callback path>", &oidc.DirectExchangeCallbackHandler{
//	    Provider:    &login.Provider,
//	    RedirectURI: login.RedirectURI,
//	    Flow:        <flow manager>,
//	    Sessions:    <cookie session manager>,
//	    Resolve:     <uid resolver>,
//	    SuccessPath: "<path>",
//	})
//
// Refusals: 403 InvalidFlowTicket · 400 AuthCodeNotFound · 503 IDPUnavailable
// · 401 with the verify error (AuthCodeExchangeFailed, IDTokenInvalid) · 401
// with Resolve's error · 500 InternalError / KVDB (cookie seal / session row).
type DirectExchangeCallbackHandler struct {
	Provider    *Provider
	RedirectURI string
	Flow        *authn.FlowManager
	Sessions    *cookie.UserSessionManager
	Resolve     authn.UIDStrResolver
	SuccessPath string
}

var _ web.HostBinder = (*DirectExchangeCallbackHandler)(nil)

// BindHost refuses a host whose user cookie sessions are not Sessions.
func (h *DirectExchangeCallbackHandler) BindHost(host *web.Host) error {
	return cookie.CheckLoginSessions("oidc.DirectExchangeCallbackHandler", h.Sessions, host)
}

func (h *DirectExchangeCallbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()

	ticket, resErr := h.Flow.ConsumeTicket(w, r, query.Get("state"))
	if resErr != nil {
		responses.WriteErrorJSON(w, http.StatusForbidden, resErr)
		return
	}
	code := query.Get("code")
	if code == "" {
		responses.WriteErrorJSON(w, http.StatusBadRequest, errs.AuthCodeNotFound)
		return
	}

	verified, err := h.Provider.VerifyAuthCode(ctx, code, h.RedirectURI, ticket.Nonce, ticket.PKCEVerifier)
	if err != nil {
		e := errs.AsStructured(err, errs.IDTokenInvalid)
		status := http.StatusUnauthorized
		if e.IsSameCode(errs.IDPUnavailable) {
			status = http.StatusServiceUnavailable
		}
		responses.WriteErrorJSON(w, status, e)
		return
	}

	uidStr, resErr := h.Resolve(ctx, verified)
	if resErr != nil {
		responses.WriteErrorJSON(w, http.StatusUnauthorized, resErr)
		return
	}

	sessionID, sealedCookieValue, err := h.Sessions.NewSessionID()
	if err != nil {
		responses.WriteErrorJSON(w, http.StatusInternalServerError, errs.InternalError.WithDetail("failed to seal session cookie").WithCause(err))
		return
	}
	if err = h.Sessions.StoreSession(ctx, sessionID, uidStr, nil); err != nil {
		responses.WriteErrorJSON(w, http.StatusInternalServerError, errs.KVDB.WithDetail("failed to create session").WithCause(err))
		return
	}
	cookie.FinishLogin(w, r, h.Sessions, sealedCookieValue, h.SuccessPath)
}
