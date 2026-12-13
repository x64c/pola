package cookie

import (
	"errors"
	"fmt"
	"strings"
)

type ExpireMode string

// The two expiry policies are alternatives, chosen per shape: ExpireAbsolute
// sets the session's TTL once at creation — it ends ExpireIn seconds later
// regardless of activity — while ExpireSliding extends the TTL on activity
// (see ExtendThreshold), so a session in regular use stays alive and only an
// idle gap of ExpireIn seconds ends it.
//
// There is deliberately no third policy stacking an absolute TTL on top of
// sliding. Sliding's contract is "activity buys a full ExpireIn from now";
// under an absolute TTL, the last extension can only deliver whatever remains
// of it — an arbitrarily short stub, handed out silently. Cookie
// sessions carry a human at a browser, and that hybrid fires on exactly the
// most regular users: today's visit looks like every other visit, the
// extension appears to fire, and the session ends minutes in with no visible
// reason. A deployment that wants hard-scheduled logout chooses
// absolute; one that wants activity-based lifetime chooses sliding and bounds
// it with the idle timeout. (Bearer's refresh_chain_ttl caps a machine
// credential — the API client re-authenticates programmatically and no human
// sees it. The asymmetry is per principal type, and intentional.)
//
//	simple absolute — ok:
//	|start-------------------absttl------------------ends|
//
//	sliding with absttl — the rejected hybrid:
//	|start---------|.............absttl..............|
//	          |ext---------|
//	                     |ext----------|
//	                                |ext-----------|
//	                                              |--|  ← today's "extension"
//	                                                      is a stub: kicked out
//	                                                      after a very short
//	                                                      period of normal
//	                                                      daily use
const (
	ExpireAbsolute ExpireMode = "absolute"
	ExpireSliding  ExpireMode = "sliding"
)

// HKDF purpose labels the cookie ciphers are derived under — distinct from
// every other purpose even when keyring master keys are shared or reused
// across config sections.
const (
	UserCookieCipherPurpose      = "user-cookie"
	AnonymousCookieCipherPurpose = "anonymous-cookie"
)

// UserSessionConf is what holds for user sessions themselves. Hosts that
// share their user sessions have the same one.
type UserSessionConf struct {
	ExpireIn           int        `json:"expire_in"` // seconds
	ExpireMode         ExpireMode `json:"expire_mode"`
	ExtendThreshold    int        `json:"extend_threshold"` // seconds; for sliding
	MaxSessionsPerUser int64      `json:"max_sessions_per_user"`
}

// HostLogin is where ONE host sends a visitor who has no session to log in,
// and how long it keeps what the visitor asked for. Hosts that share their
// user sessions may each have their own.
type HostLogin struct {
	// LoginPath is the login page's path: on the host itself, or on the host
	// LoginHostname names.
	LoginPath string
	// LoginHostname is the hostname of ANOTHER host these sessions are served
	// on, whose login page this host uses; empty when the host serves its own.
	// Only sessions kept under a domain can have it: the login then opens the
	// session on that hostname, and the browser carries it back.
	LoginHostname string
	// IntendedURIExpireIn is how long the intended URI is kept, in seconds;
	// 0 = it is not kept, and a login ends at its success path.
	IntendedURIExpireIn int
}

// AnonymousSessionConf is the conf of anonymous sessions — sessions for
// visitors not logged in (cart, A/B bucket, view tracker, etc.).
type AnonymousSessionConf struct {
	ExpireIn        int        `json:"expire_in"` // seconds
	ExpireMode      ExpireMode `json:"expire_mode"`
	ExtendThreshold int        `json:"extend_threshold"` // seconds; for sliding
}

// validateExpiry checks the expiry members both shapes have. ExtendThreshold
// is checked only in sliding mode.
func validateExpiry(label string, expireIn int, mode ExpireMode, extendThreshold int) error {
	if expireIn <= 0 {
		return fmt.Errorf("%s: expire_in must be > 0 (got %d)", label, expireIn)
	}
	switch mode {
	case ExpireAbsolute, ExpireSliding:
		// ok
	default:
		return fmt.Errorf("%s: expire_mode must be %q or %q (got %q)", label, ExpireAbsolute, ExpireSliding, mode)
	}
	if mode == ExpireSliding && (extendThreshold <= 0 || extendThreshold >= expireIn) {
		return fmt.Errorf("%s: extend_threshold must be in (0, %d) for sliding mode (got %d)", label, expireIn, extendThreshold)
	}
	return nil
}

func (c *UserSessionConf) Validate() error {
	if err := validateExpiry("user cookie session", c.ExpireIn, c.ExpireMode, c.ExtendThreshold); err != nil {
		return err
	}
	if c.MaxSessionsPerUser < 0 {
		return fmt.Errorf("user cookie session: max_sessions_per_user must be >= 0 (got %d)", c.MaxSessionsPerUser)
	}
	return nil
}

func (l HostLogin) Validate() error {
	switch {
	case l.LoginPath == "":
		return errors.New("user cookie session: login_path must not be empty")
	case !strings.HasPrefix(l.LoginPath, "/"):
		return fmt.Errorf("user cookie session: login_path must begin with '/' (got %q)", l.LoginPath)
	case !isLocalPath(l.LoginPath):
		return fmt.Errorf("user cookie session: login_path must be a path on this site — one leading '/', no backslash (got %q): a browser would read it as another site", l.LoginPath)
	}
	if l.IntendedURIExpireIn < 0 {
		return fmt.Errorf("user cookie session: intended_uri_expire_in must be >= 0 (got %d)", l.IntendedURIExpireIn)
	}
	return nil
}

func (c *AnonymousSessionConf) Validate() error {
	return validateExpiry("anonymous cookie session", c.ExpireIn, c.ExpireMode, c.ExtendThreshold)
}
