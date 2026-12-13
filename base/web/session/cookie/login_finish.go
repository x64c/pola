package cookie

import (
	"fmt"
	"net/http"

	"github.com/x64c/pola/base/web"
)

// FinishLogin completes a browser login for an already-stored user session:
// sets the session cookie carrying sealedCookieValue (NewUserSessionID), then
// redirects — to the intended URI saved by the login redirect, if one is
// present, else to successPath (303). Nothing in it can fail: every step of a
// login that can comes before StoreSession.
func FinishLogin(w http.ResponseWriter, r *http.Request, mgr *UserSessionManager, sealedCookieValue, successPath string) {
	mgr.SetCookie(w, sealedCookieValue)
	if mgr.TryRedirectIfIntendedURICookie(w, r) {
		return
	}
	http.Redirect(w, r, successPath, http.StatusSeeOther)
}

// CheckLoginSessions refuses, at boot, a login handler mounted on host whose
// sessions are not that host's user sessions: a login it made would open a
// session the host never reads. who names the handler in the error. A login
// handler calls it from its BindHost (web.HostBinder).
func CheckLoginSessions(who string, sessions *UserSessionManager, host *web.Host) error {
	if sessions == nil {
		return fmt.Errorf("%s: Sessions is nil — give it host %q's user cookie sessions (PrepareUserCookieSessions)", who, host.Name)
	}
	if !sessions.ServesHost(host.Name) {
		return fmt.Errorf("%s: Sessions are the cookie sessions %q, which are not host %q's", who, sessions.Name(), host.Name)
	}
	return nil
}
