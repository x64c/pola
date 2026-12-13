package cookie

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/x64c/pola/base/kvdbs"
	"github.com/x64c/pola/base/locking"
	"github.com/x64c/pola/base/security"
	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/fwupstream"
)

// sessions is what a UserSessionManager and an AnonymousSessionManager have
// in common: where their sessions are stored, the one cookie they ride on and
// how its value is sealed, and the switch.
//
// The sessions are ONE SCOPE's (Scope): every stored key and the cookie's
// cipher context carry the scope's name, so a cookie taken from one manager
// opens nothing on another, even when both were given the same keyring.
//
// Reading a Domain cookie back. A browser may send several cookies with one
// name: the same name set for another domain or path, or by another hostname
// below the domain. The order is not ours to choose, so every cookie of the
// name is opened and the one that opens is taken; a cookie this manager did
// not seal never opens. Two that open to DIFFERENT sessions cannot be told
// apart and are refused together (ErrAmbiguousCookie). Whoever answers that
// refusal must leave the cookies alone: a deletion reaches only the cookie
// this manager set, which would leave the planted one as the session. A
// planted cookie that REPLACED the real one cannot be seen at all: see Scope.
type sessions struct {
	KVDB       kvdbs.DB
	Cipher     security.EncodedCipher // seals the cookie's value; set by whoever builds the manager
	FWUpstream *fwupstream.Hub        // nil when these sessions keep no upstream tokens

	appName        string
	scope          Scope
	lockingManager locking.Manager // guards each session's upstream refresh; every instance of the app must use the same one

	cookieName string
	cc         security.CipherContext // what the cookie's value is bound to
	enabled    atomic.Bool
}

// ErrAmbiguousCookie is why a request carrying two readable cookies of one
// name that name different sessions is refused.
var ErrAmbiguousCookie = errors.New("two cookies of this name open to different sessions")

// init sets what does not change after construction. hostOnlyName is the
// cookie's name when the scope has no domain, domainPrefix what its name
// begins with when it has one (see names.go).
func (s *sessions) init(appName string, scope Scope, kvdb kvdbs.DB, lockingManager locking.Manager, hostOnlyName, domainPrefix string) error {
	if appName == "" {
		return errors.New("cookie sessions: appName required")
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if kvdb == nil {
		return errors.New("cookie sessions: kvdb required")
	}
	if lockingManager == nil {
		return errors.New("cookie sessions: lockingManager required")
	}
	scope.Hosts = append([]string(nil), scope.Hosts...)
	scope.Hostnames = append([]string(nil), scope.Hostnames...)
	s.appName, s.scope, s.KVDB, s.lockingManager = appName, scope, kvdb, lockingManager
	s.cookieName = hostOnlyName
	if scope.Domain != "" {
		name, err := domainCookieName(domainPrefix, appName, scope.Name)
		if err != nil {
			return err
		}
		s.cookieName = name
	}
	s.cc = s.cookieCipherContext(s.cookieName)
	return nil
}

// cookieCipherContext is what the value of the cookie named cookieName is
// bound to: the app, the cookie's name, the session cookies' domain, and the
// name these sessions are kept under. The domain is in it so that a cookie
// sealed for one domain stops opening once the conf names another, while the
// browser may still hold the old one. The order of the parts is that of the
// cookies already issued: changing it logs every visitor out.
func (s *sessions) cookieCipherContext(cookieName string) security.CipherContext {
	return security.NewCipherContext(s.appName, cookieName, s.scope.Domain, s.scope.Name)
}

// storedKeyPrefix is what every stored key of one kind begins with:
// "<app>:<name>:<tag>:". Sessions kept under a domain take domainTag, so they
// never share keys with the host-only sessions of a host that has the same
// name. hostOnlyTag is the tag in use since before domains existed: changing
// it orphans every stored session.
func (s *sessions) storedKeyPrefix(hostOnlyTag, domainTag string) string {
	tag := hostOnlyTag
	if s.scope.Domain != "" {
		tag = domainTag
	}
	return s.appName + ":" + s.scope.Name + ":" + tag + ":"
}

// Name is the name the sessions are stored and sealed under (Scope.Name).
func (s *sessions) Name() string { return s.scope.Name }

// Hosts is the names of the web hosts the sessions are served on. Not to be changed.
func (s *sessions) Hosts() []string { return s.scope.Hosts }

func (s *sessions) ServesHost(hostName string) bool {
	for _, h := range s.scope.Hosts {
		if h == hostName {
			return true
		}
	}
	return false
}

// Domain is the Domain attribute the cookie carries, or empty when it is host-only.
func (s *sessions) Domain() string { return s.scope.Domain }

// CookieName is for telling the cookie apart, not for reading it: read it with OpenCookie.
func (s *sessions) CookieName() string { return s.cookieName }

func (s *sessions) CookieCipherContext() security.CipherContext { return s.cc }

// sessionCookie builds the session cookie. Setting, extending and deleting
// all go through it: a browser deletes only the cookie whose name, domain and
// path are the ones it was set with. maxAge < 0 deletes.
func (s *sessions) sessionCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     s.cookieName,
		Value:    value,
		Path:     "/",
		Domain:   s.scope.Domain,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

// openCookie reads the request's session cookie and opens it.
//
//   - Returns: the opened value and the sealed value it came from; present
//     false when the request carries no such cookie; present true with an
//     error when it carries one and none can be used — the cipher's error
//     when none opens, ErrAmbiguousCookie when two open to different values.
func (s *sessions) openCookie(r *http.Request) (plain []byte, sealed string, present bool, err error) {
	if s.scope.Domain == "" { // host-only: nothing else can set that name for the hostname
		c, cerr := r.Cookie(s.cookieName)
		if cerr != nil {
			return nil, "", false, nil
		}
		plain, err = s.Cipher.DecodeDecrypt(c.Value, s.cc)
		if err != nil {
			return nil, "", true, err
		}
		return plain, c.Value, true, nil
	}
	cookies := r.CookiesNamed(s.cookieName)
	if len(cookies) == 0 {
		return nil, "", false, nil
	}
	opened := false
	var firstErr error
	for _, c := range cookies {
		p, derr := s.Cipher.DecodeDecrypt(c.Value, s.cc)
		if derr != nil {
			if firstErr == nil {
				firstErr = derr
			}
			continue
		}
		if !opened {
			plain, sealed, opened = p, c.Value, true
		} else if !bytes.Equal(p, plain) {
			return nil, "", true, ErrAmbiguousCookie
		}
	}
	if !opened {
		return nil, "", true, firstErr
	}
	return plain, sealed, true, nil
}

// csrfToken is a session's CSRF token on host, from the value stored with the
// session. Sessions of one host have the stored value itself. Sessions kept
// under a domain are seen on several hosts, and a token all of them accepted
// would let a page of one act on another; so each host has its own, a hash of
// the stored value and the host's name: one host's token does not give
// another's, nor the stored value. With no host there is no token.
func (s *sessions) csrfToken(secret string, host *web.Host) string {
	if s.scope.Domain == "" || secret == "" {
		return secret
	}
	if host == nil {
		return ""
	}
	var buf [128]byte
	b := append(buf[:0], secret...)
	b = append(b, 0)
	b = append(b, host.Name...)
	sum := sha256.Sum256(b)
	var out [43]byte
	base64.RawURLEncoding.Encode(out[:], sum[:])
	return string(out[:])
}

// Enable / Disable / Enabled are the cookie protocol's own switch for these
// sessions (svc.Switchable). Enabled reports only this switch: whether the
// session SERVICE may be used is the caller's framework handle's to answer.
func (s *sessions) Enable()       { s.enabled.Store(true) }
func (s *sessions) Disable()      { s.enabled.Store(false) }
func (s *sessions) Enabled() bool { return s.enabled.Load() }
