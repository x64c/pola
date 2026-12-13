package framework

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/x64c/pola/base/security"
	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/fwupstream"
	"github.com/x64c/pola/base/web/session/cookie"
)

// .web-cookie-session.json:
//
//	{
//	  "keyrings":        {"<keyring>": {"active": …, "keys": {…}}},
//	  "cookie_families": {"<family>":  {"domain": "<domain>", "keyring": "<keyring>"}},
//	  "hosts": {
//	    "<host>": {
//	      "user":      {"cookie": "__Host-" | "<family>", "keyring": "<keyring>", "login_path": …, "login_host": "<host>", …},
//	      "anonymous": {"cookie": "__Host-" | "<family>", "keyring": "<keyring>", …}
//	    }
//	  }
//	}
//
// A host lists the shapes of cookie sessions it uses, and each shape names
// the cookie it rides on. "__Host-" is the host's own: its cookie goes to the
// one hostname that set it, and the shape names its keyring. A cookie family
// is a name and a domain: its cookies carry Domain=<domain>, so every host
// whose shape names the family shares those sessions; the family names the
// keyring, and the shape must not. See cookie.Scope for what a domain cookie
// gives up.
//
// Hosts that share sessions have the same conf for them, except where each
// sends a visitor to log in: "login_path" on itself, or with "login_host" on
// another host of the same family.
type cookieSessionFile struct {
	Keyrings       map[string]*security.KeyringConf  `json:"keyrings"`
	CookieFamilies map[string]*cookieFamilyConf      `json:"cookie_families"`
	Hosts          map[string]*cookieSessionHostConf `json:"hosts"`
}

type cookieFamilyConf struct {
	Domain  string `json:"domain"`
	Keyring string `json:"keyring"`
}

type cookieSessionHostConf struct {
	User      *userCookieSessionConf      `json:"user"`
	Anonymous *anonymousCookieSessionConf `json:"anonymous"`
}

type userCookieSessionConf struct {
	Cookie  string `json:"cookie"`
	Keyring string `json:"keyring"`
	cookie.UserSessionConf
	LoginPath           string `json:"login_path"`             // the login page's path: on this host, or on login_host
	LoginHost           string `json:"login_host"`             // optional: the name of another host of the same cookie family, whose login page this host uses
	IntendedURIExpireIn *int   `json:"intended_uri_expire_in"` // seconds; 0 = the intended URI is not kept
}

type anonymousCookieSessionConf struct {
	Cookie  string `json:"cookie"`
	Keyring string `json:"keyring"`
	cookie.AnonymousSessionConf
}

const cookieSessionFileName = ".web-cookie-session.json"

// cookieSessionSet is the cookie sessions of ONE shape kept under one name:
// a host's own, or a cookie family's, which every host that names the family
// for that shape shares. It gets one manager, built at the first Prepare call
// for one of its hosts.
type cookieSessionSet struct {
	scope   cookie.Scope
	keyring *security.KeyringConf
	user    *cookie.UserSessionConf      // set for a set of user sessions
	logins  map[string]cookie.HostLogin  // with user: each host's login, by host name
	anon    *cookie.AnonymousSessionConf // set for a set of anonymous sessions

	userManager      *cookie.UserSessionManager
	anonymousManager *cookie.AnonymousSessionManager
}

// PrepareUserCookieSessions prepares the user cookie sessions of host and
// returns their manager. Hosts that share those sessions get the same
// manager, and must pass the same useFWUpstream. Call it once per host that
// uses user cookie sessions, with the Host WebHost returned.
// Prerequisite: MainKVDB, SessionService, LoadWebServerConf.
//
// A host the file gives no "user" shape is an error. A shape the file gives a
// host and that is never prepared is unused conf (see StrictConf), reported
// at PrepareWebService.
//
// Pass useFWUpstream=true if the sessions store upstream tokens; the manager
// then takes c.FWUpstream, which PrepareFWUpstream must have prepared.
func (c *Core) PrepareUserCookieSessions(host *web.Host, useFWUpstream bool) (*cookie.UserSessionManager, error) {
	set, err := c.cookieSessionSetOf(host, "user")
	if err != nil {
		return nil, err
	}
	if _, prepared := c.sessionService.UserCookieSessionManagers[host.Name]; prepared {
		return nil, fmt.Errorf("user cookie sessions: host %q is already prepared", host.Name)
	}
	if set.userManager == nil {
		mgr, err := cookie.NewUserSessionManager(c.appName, set.scope, set.user, set.logins, c.MainKVDB, c.sessionService.LockingManager())
		if err != nil {
			return nil, err
		}
		if mgr.Cipher, err = security.NewKeyringCipher(set.keyring, c.appName, cookie.UserCookieCipherPurpose); err != nil {
			return nil, fmt.Errorf("cookie sessions %q: user cookie cipher: %v", set.scope.Name, err)
		}
		if mgr.FWUpstream, err = c.cookieSessionsUpstream(useFWUpstream); err != nil {
			return nil, err
		}
		mgr.Enable()
		set.userManager = mgr
	} else if (set.userManager.FWUpstream != nil) != useFWUpstream {
		return nil, fmt.Errorf("user cookie sessions: host %q asks useFWUpstream=%v for sessions %q, which another host prepared with %v: hosts that share sessions say the same", host.Name, useFWUpstream, set.scope.Name, !useFWUpstream)
	}
	if c.sessionService.UserCookieSessionManagers == nil {
		c.sessionService.UserCookieSessionManagers = make(map[string]*cookie.UserSessionManager, len(c.cookieUserSetOf))
	}
	c.sessionService.UserCookieSessionManagers[host.Name] = set.userManager
	return set.userManager, nil
}

// PrepareAnonymousCookieSessions is PrepareUserCookieSessions for the
// "anonymous" shape.
func (c *Core) PrepareAnonymousCookieSessions(host *web.Host, useFWUpstream bool) (*cookie.AnonymousSessionManager, error) {
	set, err := c.cookieSessionSetOf(host, "anonymous")
	if err != nil {
		return nil, err
	}
	if _, prepared := c.sessionService.AnonymousCookieSessionManagers[host.Name]; prepared {
		return nil, fmt.Errorf("anonymous cookie sessions: host %q is already prepared", host.Name)
	}
	if set.anonymousManager == nil {
		mgr, err := cookie.NewAnonymousSessionManager(c.appName, set.scope, set.anon, c.MainKVDB, c.sessionService.LockingManager())
		if err != nil {
			return nil, err
		}
		if mgr.Cipher, err = security.NewKeyringCipher(set.keyring, c.appName, cookie.AnonymousCookieCipherPurpose); err != nil {
			return nil, fmt.Errorf("cookie sessions %q: anonymous cookie cipher: %v", set.scope.Name, err)
		}
		if mgr.FWUpstream, err = c.cookieSessionsUpstream(useFWUpstream); err != nil {
			return nil, err
		}
		mgr.Enable()
		set.anonymousManager = mgr
	} else if (set.anonymousManager.FWUpstream != nil) != useFWUpstream {
		return nil, fmt.Errorf("anonymous cookie sessions: host %q asks useFWUpstream=%v for sessions %q, which another host prepared with %v: hosts that share sessions say the same", host.Name, useFWUpstream, set.scope.Name, !useFWUpstream)
	}
	if c.sessionService.AnonymousCookieSessionManagers == nil {
		c.sessionService.AnonymousCookieSessionManagers = make(map[string]*cookie.AnonymousSessionManager, len(c.cookieAnonymousSetOf))
	}
	c.sessionService.AnonymousCookieSessionManagers[host.Name] = set.anonymousManager
	return set.anonymousManager, nil
}

// cookieSessionSetOf is the set the file gives host for shape ("user" or
// "anonymous"), loading the file at the first call.
func (c *Core) cookieSessionSetOf(host *web.Host, shape string) (*cookieSessionSet, error) {
	if c.sessionService == nil {
		return nil, errors.New("session service not ready")
	}
	if host == nil || c.WebServerConf.Hosts[host.Name] != host {
		return nil, fmt.Errorf("%s cookie sessions: host must be a Host of the loaded web server conf — take it from WebHost", shape)
	}
	if err := c.loadCookieSessionConf(); err != nil {
		return nil, err
	}
	setOf := c.cookieUserSetOf
	if shape == "anonymous" {
		setOf = c.cookieAnonymousSetOf
	}
	set, ok := setOf[host.Name]
	if !ok {
		return nil, fmt.Errorf("%s cookie sessions: %s gives host %q none (hosts it gives them: %s)", shape, cookieSessionFileName, host.Name, strings.Join(slices.Sorted(maps.Keys(setOf)), ", "))
	}
	return set, nil
}

// cookieSessionsUpstream is the upstream subsystem cookie sessions take when
// they store upstream tokens, nil when they do not.
func (c *Core) cookieSessionsUpstream(use bool) (*fwupstream.Hub, error) {
	if !use {
		return nil, nil
	}
	if c.FWUpstream == nil {
		return nil, errors.New("cookie sessions: useFWUpstream=true but FWUpstream not prepared — call PrepareFWUpstream first")
	}
	return c.FWUpstream, nil
}

// loadCookieSessionConf reads config/.web-cookie-session.json once and judges
// ALL of it, not only what the calling Prepare asks for: conf that is wrong
// in itself is an error whoever asks; a keyring or a cookie family that
// nothing in the file uses is unused conf (see StrictConf).
func (c *Core) loadCookieSessionConf() error {
	if c.cookieSessionsLoaded {
		return nil
	}
	const file = cookieSessionFileName
	confBytes, err := os.ReadFile(filepath.Join(c.AppRoot, "config", file))
	if err != nil {
		return err
	}
	// The members are named before the strict decode, so that a file of
	// another shape is told what this one has.
	var top map[string]jsontext.Value
	if err = json.Unmarshal(confBytes, &top); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	for _, member := range slices.Sorted(maps.Keys(top)) {
		if member != "keyrings" && member != "cookie_families" && member != "hosts" {
			return fmt.Errorf(`%s: unknown member %q: the file has "keyrings", "cookie_families" and "hosts"`, file, member)
		}
	}
	var f cookieSessionFile
	if err = json.Unmarshal(confBytes, &f, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if len(f.Hosts) == 0 {
		return fmt.Errorf(`%s: no host under "hosts"`, file)
	}

	usedKeyrings := make(map[string]bool, len(f.Keyrings))
	keyring := func(name, where string) (*security.KeyringConf, error) {
		kr, ok := f.Keyrings[name]
		if !ok || kr == nil {
			return nil, fmt.Errorf(`%s: %s names the keyring %q, which "keyrings" does not have (it has: %s)`, file, where, name, strings.Join(slices.Sorted(maps.Keys(f.Keyrings)), ", "))
		}
		usedKeyrings[name] = true
		return kr, nil
	}
	for _, name := range slices.Sorted(maps.Keys(f.Keyrings)) {
		if _, err = security.NewKeyringCipher(f.Keyrings[name], c.appName, "conf-check"); err != nil {
			return fmt.Errorf("%s: keyrings: %q: %w", file, name, err)
		}
	}

	// A family's sets: its user sessions and its anonymous ones, each filled
	// with the hosts that name it for that shape.
	type familySets struct{ user, anon *cookieSessionSet }
	families := make(map[string]*familySets, len(f.CookieFamilies))
	for _, name := range slices.Sorted(maps.Keys(f.CookieFamilies)) {
		fam := f.CookieFamilies[name]
		where := fmt.Sprintf("cookie_families: %q", name)
		if fam == nil || fam.Domain == "" {
			return fmt.Errorf(`%s: %s: "domain" required — a cookie that goes to one hostname only needs no family: its shape says "cookie": %q`, file, where, cookie.HostOnlyCookies)
		}
		if err = cookie.ValidateDomain(fam.Domain); err != nil {
			return fmt.Errorf("%s: %s: domain: %w", file, where, err)
		}
		if fam.Keyring == "" {
			return fmt.Errorf(`%s: %s: "keyring" required`, file, where)
		}
		kr, err := keyring(fam.Keyring, where)
		if err != nil {
			return err
		}
		scope := cookie.Scope{Name: name, Domain: fam.Domain}
		families[name] = &familySets{
			user: &cookieSessionSet{scope: scope, keyring: kr},
			anon: &cookieSessionSet{scope: scope, keyring: kr},
		}
	}

	userOf := make(map[string]*cookieSessionSet, len(f.Hosts))
	anonymousOf := make(map[string]*cookieSessionSet, len(f.Hosts))
	// setFor returns the set a shape of host rides on, by what its conf
	// names as cookie and keyring: a new one of the host's own, or the
	// family's, joined.
	setFor := func(host *web.Host, where, cookieName, keyringName string, ofFamily func(*familySets) *cookieSessionSet) (*cookieSessionSet, error) {
		hostnames := append([]string{host.Hostname}, host.ExtraHostnames...)
		switch cookieName {
		case "":
			return nil, fmt.Errorf(`%s: %s: "cookie" required: %q for the host's own cookies, or the name of a cookie family`, file, where, cookie.HostOnlyCookies)
		case cookie.HostOnlyCookies:
			if keyringName == "" {
				return nil, fmt.Errorf(`%s: %s: "keyring" required with "cookie": %q`, file, where, cookie.HostOnlyCookies)
			}
			kr, err := keyring(keyringName, where)
			if err != nil {
				return nil, err
			}
			return &cookieSessionSet{scope: cookie.Scope{Name: host.Name, Hosts: []string{host.Name}, Hostnames: hostnames}, keyring: kr}, nil
		}
		fam, ok := families[cookieName]
		if !ok {
			return nil, fmt.Errorf(`%s: %s names the cookie %q, which is neither %q nor a family in "cookie_families" (it has: %s)`, file, where, cookieName, cookie.HostOnlyCookies, strings.Join(slices.Sorted(maps.Keys(families)), ", "))
		}
		if keyringName != "" {
			return nil, fmt.Errorf(`%s: %s names the keyring %q and the cookie family %q: a family has its own keyring (%q), so the shape names none`, file, where, keyringName, cookieName, f.CookieFamilies[cookieName].Keyring)
		}
		set := ofFamily(fam)
		set.scope.Hosts = append(set.scope.Hosts, host.Name)
		set.scope.Hostnames = append(set.scope.Hostnames, hostnames...)
		return set, nil
	}
	hostNames := strings.Join(slices.Sorted(maps.Keys(c.WebServerConf.Hosts)), ", ")
	for _, name := range slices.Sorted(maps.Keys(f.Hosts)) {
		host, ok := c.WebServerConf.Hosts[name]
		if !ok {
			return fmt.Errorf("%s: hosts: %q is not a host in .web-server.json (hosts: %s)", file, name, hostNames)
		}
		hc := f.Hosts[name]
		if hc == nil || (hc.User == nil && hc.Anonymous == nil) {
			return fmt.Errorf(`%s: hosts: %q has neither "user" nor "anonymous" — a host with no cookie sessions is left out`, file, name)
		}
		if hc.User != nil {
			where := fmt.Sprintf("hosts: %q: user", name)
			set, err := setFor(host, where, hc.User.Cookie, hc.User.Keyring, func(fam *familySets) *cookieSessionSet { return fam.user })
			if err != nil {
				return err
			}
			if set.user == nil {
				set.user, set.logins = &hc.User.UserSessionConf, make(map[string]cookie.HostLogin, 1)
			} else if *set.user != hc.User.UserSessionConf {
				return fmt.Errorf(`%s: %s differs from host %q's, and both name the cookie family %q: hosts that share sessions have the same conf for them (all but "login_path", "login_host" and "intended_uri_expire_in")`, file, where, set.scope.Hosts[0], hc.User.Cookie)
			}
			if hc.User.IntendedURIExpireIn == nil {
				return fmt.Errorf(`%s: %s: "intended_uri_expire_in" required (0 = off, > 0 = seconds)`, file, where)
			}
			set.logins[name] = cookie.HostLogin{LoginPath: hc.User.LoginPath, IntendedURIExpireIn: *hc.User.IntendedURIExpireIn}
			userOf[name] = set
		}
		if hc.Anonymous != nil {
			where := fmt.Sprintf("hosts: %q: anonymous", name)
			set, err := setFor(host, where, hc.Anonymous.Cookie, hc.Anonymous.Keyring, func(fam *familySets) *cookieSessionSet { return fam.anon })
			if err != nil {
				return err
			}
			if set.anon == nil {
				set.anon = &hc.Anonymous.AnonymousSessionConf
			} else if *set.anon != hc.Anonymous.AnonymousSessionConf {
				return fmt.Errorf(`%s: %s differs from host %q's, and both name the cookie family %q: hosts that share sessions have the same conf for them`, file, where, set.scope.Hosts[0], hc.Anonymous.Cookie)
			}
			anonymousOf[name] = set
		}
	}
	// login_host: another host that has its user sessions from the same family.
	for _, name := range slices.Sorted(maps.Keys(userOf)) {
		loginHost := f.Hosts[name].User.LoginHost
		if loginHost == "" {
			continue
		}
		where := fmt.Sprintf("hosts: %q: user", name)
		set := userOf[name]
		switch other, isHost := c.WebServerConf.Hosts[loginHost]; {
		case set.scope.Domain == "":
			return fmt.Errorf(`%s: %s: "login_host" with "cookie": %q — a login on another host opens a session this host never sees: only hosts of one cookie family can send to each other's login page`, file, where, cookie.HostOnlyCookies)
		case loginHost == name:
			return fmt.Errorf(`%s: %s: "login_host" names the host itself: leave it out for a login page on the host`, file, where)
		case !isHost:
			return fmt.Errorf(`%s: %s: "login_host" %q is not a host in .web-server.json (hosts: %s)`, file, where, loginHost, hostNames)
		case userOf[loginHost] != set:
			return fmt.Errorf(`%s: %s: "login_host" %q does not have its user sessions from the cookie family %q: a login there would not open this host's session`, file, where, loginHost, set.scope.Name)
		default:
			login := set.logins[name]
			login.LoginHostname = other.Hostname
			set.logins[name] = login
		}
	}
	// Each set against its scope: the domain covers every hostname, and the
	// conf is one the scope can serve.
	for _, name := range slices.Sorted(maps.Keys(userOf)) {
		if err = userOf[name].scope.CheckUserConf(userOf[name].user, userOf[name].logins); err != nil {
			return fmt.Errorf("%s: hosts: %q: user: %w", file, name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(anonymousOf)) {
		if err = anonymousOf[name].scope.CheckAnonymousConf(anonymousOf[name].anon); err != nil {
			return fmt.Errorf("%s: hosts: %q: anonymous: %w", file, name, err)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(families)) {
		if fam := families[name]; len(fam.user.scope.Hosts) == 0 && len(fam.anon.scope.Hosts) == 0 {
			if err = c.unusedConf("CookieSession", "%s: no host names the cookie family %q", file, name); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(f.Keyrings)) {
		if !usedKeyrings[name] {
			if err = c.unusedConf("CookieSession", "%s: nothing names the keyring %q", file, name); err != nil {
				return err
			}
		}
	}
	c.cookieUserSetOf, c.cookieAnonymousSetOf, c.cookieSessionsLoaded = userOf, anonymousOf, true
	return nil
}

// checkCookieSessionsPrepared reports each shape .web-cookie-session.json
// gives a host that no Prepare call prepared: conf nothing uses.
func (c *Core) checkCookieSessionsPrepared() error {
	for _, h := range slices.Sorted(maps.Keys(c.cookieUserSetOf)) {
		if c.sessionService == nil || c.sessionService.UserCookieSessionManagers[h] == nil {
			if err := c.unusedConf("CookieSession", "%s gives host %q user cookie sessions, but PrepareUserCookieSessions was never called for it", cookieSessionFileName, h); err != nil {
				return err
			}
		}
	}
	for _, h := range slices.Sorted(maps.Keys(c.cookieAnonymousSetOf)) {
		if c.sessionService == nil || c.sessionService.AnonymousCookieSessionManagers[h] == nil {
			if err := c.unusedConf("CookieSession", "%s gives host %q anonymous cookie sessions, but PrepareAnonymousCookieSessions was never called for it", cookieSessionFileName, h); err != nil {
				return err
			}
		}
	}
	return nil
}
