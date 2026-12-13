package cookie

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"time"

	"github.com/x64c/pola/base/errs"
	"github.com/x64c/pola/base/kvdbs"
	"github.com/x64c/pola/base/locking"
	"github.com/x64c/pola/base/security"
	"github.com/x64c/pola/base/web/session/caplist"
)

// UserSessionManager owns the cookie sessions of logged-in users of one
// Scope: one is created when a login finishes, read back from its cookie on
// every request, listed per user under a cap, and ended at logout. It also
// knows where each of its hosts sends a visitor without one to log in.
type UserSessionManager struct {
	sessions
	Conf *UserSessionConf

	rowKeyPrefix  string // "<app>:<name>:cu:" — ":fu:" for sessions kept under a domain; see storedKeyPrefix
	listKeyPrefix string // the same with "cul" / "ful": a user's list of sessions

	logins    map[string]*HostLogin // by host name
	soleLogin *HostLogin            // the one login of a manager that serves one host

	// Set when a host uses another host's login page: the intended URI then
	// travels in a cookie of the sessions' domain.
	domainIntendedURI           bool
	domainIntendedURICookieName string
	intendedURICC               security.CipherContext
	hostnames                   map[string]struct{} // scope.Hostnames as a set: where such a login may return the browser to
}

// NewUserSessionManager builds the manager of scope's user sessions. logins
// has the login of every host of the scope, by host name. Cipher and
// FWUpstream are the caller's to set afterwards.
func NewUserSessionManager(appName string, scope Scope, conf *UserSessionConf, logins map[string]HostLogin, kvdb kvdbs.DB, lockingManager locking.Manager) (*UserSessionManager, error) {
	if err := scope.CheckUserConf(conf, logins); err != nil {
		return nil, err
	}
	m := &UserSessionManager{Conf: conf, logins: make(map[string]*HostLogin, len(logins))}
	if err := m.init(appName, scope, kvdb, lockingManager, hostOnlyUserCookieName, domainUserCookiePrefix); err != nil {
		return nil, err
	}
	for host, login := range logins {
		m.logins[host] = &login
		if login.LoginHostname != "" {
			m.domainIntendedURI = true
		}
	}
	if len(m.logins) == 1 {
		m.soleLogin = m.logins[scope.Hosts[0]]
	}
	if m.domainIntendedURI {
		name, err := domainCookieName(domainIntendedURICookiePrefix, appName, scope.Name)
		if err != nil {
			return nil, err
		}
		m.domainIntendedURICookieName = name
		m.intendedURICC = m.cookieCipherContext(name)
		m.hostnames = make(map[string]struct{}, len(scope.Hostnames))
		for _, hostname := range scope.Hostnames {
			m.hostnames[hostname] = struct{}{}
		}
	}
	m.rowKeyPrefix, m.listKeyPrefix = m.storedKeyPrefix("cu", "fu"), m.storedKeyPrefix("cul", "ful")
	return m, nil
}

func (m *UserSessionManager) SessionRowKey(sessionID string) string {
	return m.rowKeyPrefix + sessionID
}

func (m *UserSessionManager) sessionListKey(uidStr string) string { return m.listKeyPrefix + uidStr }

func (m *UserSessionManager) SessionRowExists(ctx context.Context, sessionID string) (bool, error) {
	return m.KVDB.Exists(ctx, m.SessionRowKey(sessionID))
}

func (m *UserSessionManager) CreateSession(ctx context.Context, w http.ResponseWriter, uidStr string) (string, error) {
	sid, sealedCookieValue, err := m.NewSessionID()
	if err != nil {
		return "", err
	}
	if err = m.StoreSession(ctx, sid, uidStr, nil); err != nil {
		return "", err
	}
	m.SetCookie(w, sealedCookieValue)
	return sid, nil
}

func (m *UserSessionManager) NewSessionID() (string, string, error) {
	sessionID := security.GenerateHex(16)
	sealedCookieValue, err := m.Cipher.EncryptEncode([]byte(sessionID), m.cc)
	if err != nil {
		return "", "", fmt.Errorf("failed to encrypt user session id. %v", err)
	}
	return sessionID, sealedCookieValue, nil
}

func (m *UserSessionManager) StoreSession(ctx context.Context, sessionID, uidStr string, fields map[string]any) error {
	if _, ok := fields["uid"]; ok {
		return errors.New("StoreSession: fields may not name uid")
	}
	if _, ok := fields["csrf"]; ok {
		return errors.New("StoreSession: fields may not name csrf")
	}
	row := make(map[string]any, len(fields)+2)
	maps.Copy(row, fields)
	row["uid"] = uidStr
	row["csrf"] = security.GenerateBase64RawURL(32)
	slidingExpiration := time.Duration(m.Conf.ExpireIn) * time.Second
	key := m.SessionRowKey(sessionID)
	if err := m.KVDB.HashSetFieldsWithKeyTTL(ctx, key, row, slidingExpiration); err != nil {
		return err
	}

	if m.Conf.MaxSessionsPerUser > 0 {
		usrSessionListKey := m.sessionListKey(uidStr)
		if err := caplist.PushEvictOverCap(ctx, m.KVDB, usrSessionListKey, sessionID, m.Conf.MaxSessionsPerUser, slidingExpiration, m.SessionRowKey("")); err != nil {
			_, _ = m.KVDB.Delete(ctx, key)
			return err
		}
	}

	return nil
}

func (m *UserSessionManager) FetchSession(ctx context.Context, sessionID string) (*UserSessionRow, error) {
	fields, err := m.KVDB.HashGetFields(ctx, m.SessionRowKey(sessionID), "uid", "csrf")
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return &UserSessionRow{
		UID:  fields["uid"],
		CSRF: fields["csrf"],
	}, nil
}

func (m *UserSessionManager) DestroySession(ctx context.Context, w http.ResponseWriter, sessionID string) error {
	err := m.DeleteSessionKVDB(ctx, sessionID)
	m.DeleteCookie(w)
	return err
}

func (m *UserSessionManager) DeleteSessionKVDB(ctx context.Context, sessionID string) error {
	row, err := m.FetchSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if row == nil {
		return nil
	}

	if m.Conf.MaxSessionsPerUser > 0 {
		usrSessionListKey := m.sessionListKey(row.UID)
		_, _ = m.KVDB.ListRemove(ctx, usrSessionListKey, 0, sessionID)
	}

	_, _ = m.KVDB.Delete(ctx, m.SessionRowKey(sessionID))
	return nil
}

func (m *UserSessionManager) ExtendSession(ctx context.Context, w http.ResponseWriter, sessionID, uidStr, encCookieValue string) {
	m.ExtendSessionKVDB(ctx, sessionID, uidStr)
	m.ExtendCookie(w, encCookieValue)
}

func (m *UserSessionManager) ExtendSessionKVDB(ctx context.Context, sessionID, uidStr string) {
	m.ExtendSessionKVDBWithTTL(ctx, sessionID, uidStr,
		time.Duration(m.Conf.ExpireIn)*time.Second)
}

func (m *UserSessionManager) ExtendSessionKVDBWithTTL(ctx context.Context, sessionID, uidStr string, ttl time.Duration) {
	_, _ = m.KVDB.Expire(ctx, m.SessionRowKey(sessionID), ttl)
	if m.Conf.MaxSessionsPerUser > 0 {
		usrSessionListKey := m.sessionListKey(uidStr)
		_, _ = m.KVDB.Expire(ctx, usrSessionListKey, ttl)
	}
}

func (m *UserSessionManager) SetCookie(w http.ResponseWriter, sealedCookieValue string) {
	http.SetCookie(w, m.sessionCookie(sealedCookieValue, m.Conf.ExpireIn))
}

func (m *UserSessionManager) ExtendCookie(w http.ResponseWriter, encValue string) {
	m.ExtendCookieWithMaxAge(w, encValue, m.Conf.ExpireIn)
}

func (m *UserSessionManager) ExtendCookieWithMaxAge(w http.ResponseWriter, encValue string, maxAge int) {
	http.SetCookie(w, m.sessionCookie(encValue, maxAge)) // SAME encrypted value
}

func (m *UserSessionManager) DeleteCookie(w http.ResponseWriter) {
	http.SetCookie(w, m.sessionCookie("", -1)) // Delete
}

func (m *UserSessionManager) OpenCookie(r *http.Request) (sessionID, sealedCookieValue string, present bool, err error) {
	plain, sealed, present, err := m.openCookie(r)
	if !present || err != nil {
		return "", "", present, err
	}
	return string(plain), sealed, true, nil
}

func (m *UserSessionManager) VerifyCookie(ctx context.Context, r *http.Request) *errs.Error {
	cookieSessionID, _, present, err := m.OpenCookie(r)
	if !present {
		return errs.CookieNotFound
	}
	if err != nil {
		return errs.InvalidCookie.WithCause(err)
	}
	found, err := m.SessionRowExists(ctx, cookieSessionID)
	if err != nil {
		return errs.KVDB.WithDetail("verify user session cookie").WithCause(err)
	}
	if !found {
		return errs.CookieSessionNotFound
	}
	return nil
}

func (m *UserSessionManager) SessionIDFromCookie(r *http.Request) (sessionID string, ok bool) {
	sessionID, _, present, err := m.OpenCookie(r)
	if !present || err != nil {
		return "", false
	}
	return sessionID, true
}

func (m *UserSessionManager) LogoutRedirect(w http.ResponseWriter, r *http.Request, redirectPath string) {
	if m.scope.Domain == "" {
		if sessionID, ok := m.SessionIDFromCookie(r); ok {
			_ = m.DeleteSessionKVDB(r.Context(), sessionID)
		}
	} else {
		for _, c := range r.CookiesNamed(m.cookieName) {
			if sessionID, err := m.Cipher.DecodeDecrypt(c.Value, m.cc); err == nil {
				_ = m.DeleteSessionKVDB(r.Context(), string(sessionID))
			}
		}
	}
	m.DeleteCookie(w)
	http.Redirect(w, r, redirectPath, http.StatusSeeOther)
}
