package cookie

import "fmt"

// Cookie names. Which name a manager uses depends on its scope, so it is
// asked of the manager (CookieName), never assumed.
//
// Host-only cookies (Scope.Domain empty) have the `__Host-` names below, the
// same for every manager: a browser keeps a host-only cookie under the
// hostname that set it, so the hostname already tells one manager's cookie
// from another's. The browser refuses a `__Host-` cookie unless it is Secure,
// has Path=/ and carries no Domain, so nothing on another hostname can set or
// replace it.
//
// Domain cookies have the `__Secure-` names, each ending in "<app>.<name>" —
// the app's name and the name the sessions are kept under: every hostname
// below the domain shares a Domain cookie, other managers' hosts and other
// apps', so the name carries what tells one from every other. Neither part
// holds a '.', so the pair reads back one way only; and no two of the three
// prefixes begin alike, so no name built from one can equal a name built from
// another.
//
// The intended-URI cookie goes by where the login is, not by how far the
// session cookies reach: a host that serves its own login page keeps
// `__Host-intended-uri`; the `__Secure-` name is used only by a host that
// sends its visitors to another host's login page.
const (
	hostOnlyUserCookieName        = "__Host-session"
	hostOnlyIntendedURICookieName = "__Host-intended-uri"
	hostOnlyAnonymousCookieName   = "__Host-public-session"
)

const (
	domainUserCookiePrefix        = "__Secure-session-"
	domainAnonymousCookiePrefix   = "__Secure-public-session-"
	domainIntendedURICookiePrefix = "__Secure-intended-uri-"
)

// domainCookieName is the name of a Domain cookie: prefix, then the app's
// name, a dot, and the name the sessions are kept under. The app's name must
// be one a cookie name can hold.
func domainCookieName(prefix, appName, name string) (string, error) {
	if !validName(appName) {
		return "", fmt.Errorf("cookie sessions %q: the app's name %q cannot stand in a cookie's name, where a domain cookie carries it: lowercase letters, digits, '-' and '_'", name, appName)
	}
	return prefix + appName + "." + name, nil
}

// HostOnlyCookies is what a shape's conf names as its cookie when its
// sessions are its host's own, on cookies only that hostname receives.
const HostOnlyCookies = "__Host-"
