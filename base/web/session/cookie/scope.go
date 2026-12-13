package cookie

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Scope is what a manager's sessions belong to: the name they are
// stored and sealed under, the web hosts they are served on, and how far
// their cookies reach.
//
// There are two kinds, told apart by Domain:
//
//   - Domain empty — HOST-ONLY cookies. The browser returns each cookie to
//     the one hostname that set it and to no other, so the sessions are one
//     host's: Hosts names exactly one. A login on one hostname of that host
//     is not seen on another of its hostnames.
//   - Domain set — DOMAIN cookies. The browser returns each cookie to the
//     domain and to every hostname below it, so one session is seen on every
//     hostname in Hostnames: one host reached by several hostnames, or
//     several hosts sharing their sessions.
//
// A Domain cookie is weaker than a host-only one, and the weakness is the
// browser's, not something a server can close: EVERY hostname below the
// domain receives the cookie, whoever serves it, and any of them can set a
// cookie for the whole domain — so a hostname below the domain that is not
// trusted can read the sealed cookie (and replay it), or plant one of its
// own. What a manager does about it is in the sessions type's doc; what the
// deployment does is choose the narrowest domain that covers its hostnames,
// and use a domain only when every hostname below it is trusted.
type Scope struct {
	// Name is the name the sessions are stored and sealed under: it stands in
	// every stored key and every cookie cipher context, and in the names of
	// Domain cookies. Lowercase letters, digits, '-' and '_'. It is a host's
	// name for that host's own sessions, and whatever the conf calls the
	// sessions kept under a domain; the two may be equal, their stored keys
	// differ. Changing it orphans what was stored under the old one.
	Name string

	// Hosts is the names of the web hosts the sessions are served on. At
	// least one; exactly one when the cookies are host-only.
	Hosts []string

	// Hostnames is every hostname those hosts are reached by, as a request's
	// Host header carries it once the port is dropped: lowercase, no trailing
	// dot.
	Hostnames []string

	// Domain is the Domain attribute the cookies carry, or empty for
	// host-only cookies. Written as ValidateDomain requires, and covering
	// every hostname in Hostnames — a cookie is never returned to a hostname
	// its Domain does not cover, so a login there would set a cookie the
	// browser never sends back.
	Domain string
}

// Validate refuses a Scope with a value that is unset or cannot describe what
// it names.
//
//   - Returns: nil; an error saying what is wrong.
//   - Uses: ValidateDomain, domainCovers.
func (s Scope) Validate() error {
	if !validName(s.Name) {
		return fmt.Errorf("cookie sessions name %q: lowercase letters, digits, '-' and '_', and not empty", s.Name)
	}
	if len(s.Hosts) == 0 {
		return fmt.Errorf("cookie sessions %q: no host", s.Name)
	}
	seen := make(map[string]struct{}, len(s.Hosts))
	for _, h := range s.Hosts {
		if h == "" {
			return fmt.Errorf("cookie sessions %q: a host with an empty name", s.Name)
		}
		if _, dup := seen[h]; dup {
			return fmt.Errorf("cookie sessions %q: host %q is listed twice", s.Name, h)
		}
		seen[h] = struct{}{}
	}
	if len(s.Hostnames) == 0 {
		return fmt.Errorf("cookie sessions %q: no hostname", s.Name)
	}
	if s.Domain == "" {
		if len(s.Hosts) > 1 {
			return fmt.Errorf("cookie sessions %q: %d hosts and no domain — a host-only cookie is returned to the one hostname that set it, so sessions several hosts share need a domain", s.Name, len(s.Hosts))
		}
		return nil
	}
	if err := ValidateDomain(s.Domain); err != nil {
		return fmt.Errorf("cookie sessions %q: domain: %w", s.Name, err)
	}
	for _, hostname := range s.Hostnames {
		if !domainCovers(s.Domain, hostname) {
			return fmt.Errorf("cookie sessions %q: domain %q does not cover the hostname %q — a browser never returns the cookie there, so a login on it would be lost", s.Name, s.Domain, hostname)
		}
	}
	return nil
}

// CheckAnonymousConf refuses conf for this Scope: what Validate refuses and
// what the conf's own Validate refuses.
func (s Scope) CheckAnonymousConf(conf *AnonymousSessionConf) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if conf == nil {
		return fmt.Errorf("cookie sessions %q: no conf", s.Name)
	}
	if err := conf.Validate(); err != nil {
		return fmt.Errorf("cookie sessions %q: %w", s.Name, err)
	}
	return nil
}

// CheckUserConf refuses conf and logins for this Scope: what Validate
// refuses, what their own Validates refuse, a host of the Scope without a
// login or a login for a host that is not the Scope's, and a LoginHostname
// the Scope cannot serve — one without a domain, or that is none of the
// Scope's hostnames. A login on another hostname opens a session the
// request's hostname sees only when the cookie is a Domain cookie that
// reaches the login page's hostname.
func (s Scope) CheckUserConf(conf *UserSessionConf, logins map[string]HostLogin) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if conf == nil {
		return fmt.Errorf("cookie sessions %q: no conf", s.Name)
	}
	if err := conf.Validate(); err != nil {
		return fmt.Errorf("cookie sessions %q: %w", s.Name, err)
	}
	if len(logins) != len(s.Hosts) {
		return fmt.Errorf("cookie sessions %q: %d logins for %d hosts: each host has one", s.Name, len(logins), len(s.Hosts))
	}
	for _, host := range s.Hosts {
		login, ok := logins[host]
		if !ok {
			return fmt.Errorf("cookie sessions %q: no login for host %q", s.Name, host)
		}
		if err := login.Validate(); err != nil {
			return fmt.Errorf("cookie sessions %q: host %q: %w", s.Name, host, err)
		}
		if login.LoginHostname == "" {
			continue
		}
		if s.Domain == "" {
			return fmt.Errorf("cookie sessions %q: host %q uses another host's login page, which needs sessions kept under a domain: a login on another hostname opens a session this one never sees", s.Name, host)
		}
		if !slices.Contains(s.Hostnames, login.LoginHostname) {
			return fmt.Errorf("cookie sessions %q: host %q uses the login page on %q, which none of these sessions' hosts is reached by (%s)", s.Name, host, login.LoginHostname, strings.Join(s.Hostnames, ", "))
		}
	}
	return nil
}

// ValidateDomain refuses d unless it can be a cookie's Domain attribute as it
// is written here: a DNS name of at least two labels — lowercase letters,
// digits, '-' and '.', an international name in its punycode form — with
// no leading dot (the cookie's reach is the same with or without one; it is
// written once, without), no trailing dot, no scheme, no port, and not an IP
// address (a Domain attribute never matches one).
//
// Whether a cookie can carry d at all is net/http's to say, not this
// package's: it writes the cookie, and a domain it does not accept is left
// out of the cookie without an error — the cookie then goes out host-only.
// So d is put to net/http itself (http.Cookie.Valid), and what it refuses is
// refused here.
//
// It does not know which names are public suffixes ("com", "co.uk"). A
// browser refuses a cookie whose Domain is one, so a login would then set a
// cookie the browser drops; the domain is the deployment's own, never a
// suffix it shares with others.
//
//   - Returns: nil; an error saying what is wrong with d.
func ValidateDomain(d string) error {
	if d == "" {
		return errors.New(`must be set (e.g. "example.com")`)
	}
	if strings.Contains(d, "://") || strings.ContainsAny(d, "/?#@") {
		return fmt.Errorf("%q is an origin or a URL: write the domain alone, without scheme, port or path", d)
	}
	if strings.Contains(d, ":") {
		return fmt.Errorf("%q has a port or is an IPv6 address: a cookie's domain is a DNS name, with no port", d)
	}
	if strings.HasPrefix(d, ".") {
		return fmt.Errorf("%q begins with a dot: drop it — the cookie reaches the domain and every hostname below it either way", d)
	}
	if strings.HasSuffix(d, ".") {
		return fmt.Errorf("%q ends with a dot: drop it", d)
	}
	if d != strings.ToLower(d) {
		return fmt.Errorf("%q: lowercase it — hostnames are matched lowercased", d)
	}
	for i := 0; i < len(d); i++ {
		c := d[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return fmt.Errorf("%q has %q, which no cookie domain has: letters, digits, '-' and '.' (an international name in its punycode form)", d, c)
		}
	}
	labels := strings.Split(d, ".")
	for _, label := range labels {
		if label == "" {
			return fmt.Errorf("%q has an empty label", d)
		}
	}
	if len(labels) < 2 {
		return fmt.Errorf("%q is a single label: a browser does not share a cookie across a top-level name — write the domain the hostnames have in common (e.g. \"example.com\")", d)
	}
	last := labels[len(labels)-1]
	if strings.Trim(last, "0123456789") == "" {
		return fmt.Errorf("%q is an IP address, or ends in a number: a cookie's Domain never matches an IP address", d)
	}
	if err := (&http.Cookie{Name: "a", Value: "b", Domain: d}).Valid(); err != nil {
		return fmt.Errorf("%q cannot be written into a cookie (%v): a label is 1 to 63 letters, digits and '-', and neither begins nor ends with '-'", d, err)
	}
	return nil
}

// domainCovers reports whether a browser returns a cookie with
// Domain=domain to hostname: the hostname is the domain itself or a name
// below it (RFC 6265 §5.1.3). Both are lowercase, without a trailing dot.
func domainCovers(domain, hostname string) bool {
	if hostname == domain {
		return true
	}
	return len(hostname) > len(domain) && strings.HasSuffix(hostname, domain) && hostname[len(hostname)-len(domain)-1] == '.'
}

// validName reports whether n can be a Scope's Name: lowercase letters,
// digits, '-' and '_', at least one. The name is written into row keys
// between ':' separators and into cookie names, so it is held to characters
// that mean nothing in either.
func validName(n string) bool {
	if n == "" {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// validPort reports whether p, the port of a URL, is a port: digits only,
// 1 to 65535.
func validPort(p string) bool {
	if p == "" || len(p) > 5 || strings.Trim(p, "0123456789") != "" {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// urlHostname is the hostname of u in the form hostnames are matched by: the
// port dropped, lowercase, one trailing dot dropped, an IPv6 address without
// its brackets.
func urlHostname(u *url.URL) string {
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}
