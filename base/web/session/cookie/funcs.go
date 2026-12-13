package cookie

import (
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/x64c/pola/base/web"
)

// Where a visitor without a session is sent, and how they come back.
//
// Each host has its own HostLogin. A host that serves its own login page
// keeps the intended URI — what the refused request was for — in its own
// host-only cookie, as a path on itself. A host that uses another host's
// login page cannot: the login ends on that other hostname. It puts the
// intended URI, with the hostname to come back to, into a cookie of the
// sessions' domain, SEALED and with its expiry inside: any hostname below the
// domain can plant a cookie of that name, so only a value this manager sealed
// counts, only until it runs out, and only when it leads to one of these
// sessions' own hostnames.

// loginOf is the login of the host serving r. A manager of one host answers
// with that host's whatever the request; one of several needs the request to
// be one a web Service serves, for a host it has a login for.
func (m *UserSessionManager) loginOf(r *http.Request) *HostLogin {
	if m.soleLogin != nil {
		return m.soleLogin
	}
	if host, ok := web.RequestHost(r); ok {
		if l, ok := m.logins[host.Name]; ok {
			return l
		}
		panic("cookie: user sessions " + strconv.Quote(m.scope.Name) + " have no login for host " + strconv.Quote(host.Name) + ": they are not that host's")
	}
	panic("cookie: user sessions " + strconv.Quote(m.scope.Name) + " are served on several hosts, and this request names none: it did not come through a web Service")
}

// LoginLocation is where the host serving r sends a visitor to log in: its
// login path, or that path on another host. The other host is given without
// a scheme, so the browser keeps the one it is on, and with the port the
// request came in on, when it has one.
func (m *UserSessionManager) LoginLocation(r *http.Request) string {
	l := m.loginOf(r)
	if l.LoginHostname == "" {
		return l.LoginPath
	}
	return "//" + authority(l.LoginHostname, r) + l.LoginPath
}

// authority is hostname with the port r came in on, when it has a usable one.
func authority(hostname string, r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && validPort(port) {
		return net.JoinHostPort(hostname, port)
	}
	return hostname
}

// SetIntendedURICookie saves r's URI for the login to return to, for the
// host's intended_uri_expire_in seconds; at 0 nothing is saved. The login
// returns with a GET, so only a GET or HEAD request's URI is saved.
func (m *UserSessionManager) SetIntendedURICookie(w http.ResponseWriter, r *http.Request) {
	l := m.loginOf(r)
	maxAge := l.IntendedURIExpireIn
	if maxAge <= 0 {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return
	}
	uri := r.URL.RequestURI()
	if l.LoginHostname == "" {
		http.SetCookie(w, hostIntendedURICookie(url.QueryEscape(uri), maxAge))
		if m.domainIntendedURI {
			// The latest refusal is the one to return to: a login on this host
			// reads the domain's cookie first.
			http.SetCookie(w, m.domainIntendedURICookie("", -1))
		}
		return
	}
	hostname := web.AuthorityHostname(r.Host)
	if _, ours := m.hostnames[hostname]; !ours {
		return // an address this manager would not return to anyway
	}
	until := time.Now().Add(time.Duration(maxAge) * time.Second).Unix()
	plain := strconv.FormatInt(until, 10) + " //" + authority(hostname, r) + uri
	sealed, err := m.Cipher.EncryptEncode([]byte(plain), m.intendedURICC)
	if err != nil {
		return // nothing saved: the login goes to its success path
	}
	http.SetCookie(w, m.domainIntendedURICookie(sealed, maxAge))
}

// RemoveIntendedURICookie removes the host's own intended-URI cookie.
func (m *UserSessionManager) RemoveIntendedURICookie(w http.ResponseWriter) {
	http.SetCookie(w, hostIntendedURICookie("", -1))
}

func hostIntendedURICookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     hostOnlyIntendedURICookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

func (m *UserSessionManager) domainIntendedURICookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     m.domainIntendedURICookieName,
		Value:    value,
		Path:     "/",
		Domain:   m.scope.Domain,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

// TryRedirectIfIntendedURICookie sends the browser, after a login on the host
// serving r, back to the intended URI, and removes the cookie that held it.
//
// The domain's cookie is read first: a host that keeps its own cookie clears
// the domain's when it sets its own, so one that is present is the later of
// the two. Several of them that lead to different places are not followed.
//
//   - Returns: true when it redirected; false when there is nothing usable to
//     return to — the caller then goes to its success path.
func (m *UserSessionManager) TryRedirectIfIntendedURICookie(w http.ResponseWriter, r *http.Request) bool {
	l := m.loginOf(r)
	if m.domainIntendedURI {
		if cookies := r.CookiesNamed(m.domainIntendedURICookieName); len(cookies) > 0 {
			http.SetCookie(w, m.domainIntendedURICookie("", -1))
			target, agree := "", true
			for _, c := range cookies {
				t, ok := m.openIntendedURI(c.Value, l, r)
				if !ok {
					continue
				}
				if target != "" && t != target {
					agree = false
					break
				}
				target = t
			}
			if agree && target != "" {
				if _, err := r.Cookie(hostOnlyIntendedURICookieName); err == nil {
					m.RemoveIntendedURICookie(w) // older than the one followed
				}
				http.Redirect(w, r, target, http.StatusSeeOther)
				return true
			}
		}
	}
	intended, err := r.Cookie(hostOnlyIntendedURICookieName)
	if err != nil {
		return false
	}
	m.RemoveIntendedURICookie(w)
	decodedURI, err := url.QueryUnescape(intended.Value)
	if err != nil || decodedURI == "" || decodedURI == l.LoginPath {
		return false
	}
	if !isLocalPath(decodedURI) {
		return false // only a path on this site, never another host
	}
	http.Redirect(w, r, decodedURI, http.StatusSeeOther)
	return true
}

// openIntendedURI opens a sealed intended URI and returns where it leads:
// ok false when this manager did not seal it, when it has run out, or when it
// leads nowhere this manager returns to (returnLocation).
func (m *UserSessionManager) openIntendedURI(sealed string, l *HostLogin, r *http.Request) (string, bool) {
	plain, err := m.Cipher.DecodeDecrypt(sealed, m.intendedURICC)
	if err != nil {
		return "", false
	}
	until, uri, ok := strings.Cut(string(plain), " ")
	if !ok {
		return "", false
	}
	if n, err := strconv.ParseInt(until, 10, 64); err != nil || time.Now().Unix() > n {
		return "", false
	}
	return m.returnLocation(uri, l, r)
}

// returnLocation rebuilds v, "//<hostname>[:port]<path>[?query]", from the
// hostname it matched among these sessions' own: ok false for anything else,
// and for the login page the request is on, which is no place to return to.
func (m *UserSessionManager) returnLocation(v string, l *HostLogin, r *http.Request) (string, bool) {
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "" || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", false
	}
	if u.Path != "" && !strings.HasPrefix(u.Path, "/") {
		return "", false
	}
	hostname := urlHostname(u)
	if _, ours := m.hostnames[hostname]; !ours {
		return "", false
	}
	port := u.Port()
	if port != "" && !validPort(port) {
		return "", false
	}
	if hostname == web.AuthorityHostname(r.Host) && path.Clean("/"+u.Path) == path.Clean(l.LoginPath) {
		return "", false
	}
	u.Host = hostname
	if port != "" {
		u.Host = net.JoinHostPort(hostname, port)
	}
	return u.String(), true
}

// isLocalPath reports whether v is a path on this site and nothing a browser
// would read as another: one leading '/', no backslash before the query, no
// scheme, no host.
func isLocalPath(v string) bool {
	if !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") {
		return false
	}
	if path, _, _ := strings.Cut(v, "?"); strings.Contains(path, `\`) {
		return false
	}
	u, err := url.Parse(v)
	return err == nil && u.Scheme == "" && u.Host == ""
}
