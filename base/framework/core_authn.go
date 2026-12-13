package framework

import (
	"errors"
	"fmt"

	"github.com/x64c/pola/base/authn"
	"github.com/x64c/pola/base/security"
	"github.com/x64c/pola/base/web"
)

// PrepareAuthnFlowManager prepares the authn flow-ticket manager of ONE HOST.
// A flow leaves from a host and returns to that same host, so its tickets are
// that host's — also when the session the flow ends in is one the host shares
// with others: call this once per host that offers a browser-mediated login,
// with the Host WebHost returned. The cipher is derived under
// authn.FlowCipherPurpose from the keyring of the cookie sessions served on
// that host — those that give it its user shape, the ones a login opens, or
// its anonymous ones when it has no user shape. A flow ticket is a cookie and
// lives under cookie custody. Prerequisite: those cookie sessions prepared
// (PrepareUserCookieSessions, else PrepareAnonymousCookieSessions).
func (c *Core) PrepareAuthnFlowManager(host *web.Host) (*authn.FlowManager, error) {
	if host == nil {
		return nil, errors.New("authn flow: host required — take it from WebHost")
	}
	// The keyring is that of the host's user cookie sessions, the ones a
	// login opens, or of its anonymous ones when it has no user sessions.
	var keyring *security.KeyringConf
	if c.sessionService != nil {
		if c.sessionService.UserCookieSessionManagers[host.Name] != nil {
			keyring = c.cookieUserSetOf[host.Name].keyring
		} else if c.sessionService.AnonymousCookieSessionManagers[host.Name] != nil {
			keyring = c.cookieAnonymousSetOf[host.Name].keyring
		}
	}
	if keyring == nil {
		return nil, fmt.Errorf("authn flow: cookie sessions of host %q not prepared — call PrepareUserCookieSessions (or PrepareAnonymousCookieSessions) for it first", host.Name)
	}
	cipher, err := security.NewKeyringCipher(keyring, c.appName, authn.FlowCipherPurpose)
	if err != nil {
		return nil, fmt.Errorf("authn flow cipher: %v", err)
	}
	return authn.NewFlowManager(c.appName, host.Name, cipher)
}
