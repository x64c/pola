package cookie

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/x64c/pola/base/errs"
	"github.com/x64c/pola/base/kvdbs"
	"github.com/x64c/pola/base/locking"
	"github.com/x64c/pola/base/security"
)

// AnonymousSessionManager owns the cookie sessions of visitors who are not
// logged in, of one Scope.
type AnonymousSessionManager struct {
	sessions
	Conf *AnonymousSessionConf

	rowKeyPrefix string // "<app>:<name>:ca:" — ":fa:" for sessions kept under a domain; see storedKeyPrefix
}

// NewAnonymousSessionManager builds the manager of scope's anonymous
// sessions. Cipher and FWUpstream are the caller's to set afterwards.
func NewAnonymousSessionManager(appName string, scope Scope, conf *AnonymousSessionConf, kvdb kvdbs.DB, lockingManager locking.Manager) (*AnonymousSessionManager, error) {
	if err := scope.CheckAnonymousConf(conf); err != nil {
		return nil, err
	}
	m := &AnonymousSessionManager{Conf: conf}
	if err := m.init(appName, scope, kvdb, lockingManager, hostOnlyAnonymousCookieName, domainAnonymousCookiePrefix); err != nil {
		return nil, err
	}
	m.rowKeyPrefix = m.storedKeyPrefix("ca", "fa")
	return m, nil
}

func (m *AnonymousSessionManager) SessionRowKey(sessionID string) string {
	return m.rowKeyPrefix + sessionID
}

func (m *AnonymousSessionManager) SessionRowExists(ctx context.Context, sessionID string) (bool, error) {
	return m.KVDB.Exists(ctx, m.SessionRowKey(sessionID))
}

func (m *AnonymousSessionManager) CreateSession(ctx context.Context, w http.ResponseWriter) (string, error) {
	sid, err := m.StoreSession(ctx)
	if err != nil {
		return "", err
	}
	if err := m.SetCookie(w, sid); err != nil {
		return "", err
	}
	return sid, nil
}

func (m *AnonymousSessionManager) StoreSession(ctx context.Context) (string, error) {
	sessionID := security.GenerateHex(16)
	csrfTkn := security.GenerateBase64RawURL(32)
	slidingExpiration := time.Duration(m.Conf.ExpireIn) * time.Second
	key := m.SessionRowKey(sessionID)
	fields := map[string]any{"csrf": csrfTkn}
	if err := m.KVDB.HashSetFieldsWithKeyTTL(ctx, key, fields, slidingExpiration); err != nil {
		return "", err
	}
	return sessionID, nil
}

func (m *AnonymousSessionManager) FetchSession(ctx context.Context, sessionID string) (*AnonymousSessionRow, error) {
	fields, err := m.KVDB.HashGetFields(ctx, m.SessionRowKey(sessionID), "csrf")
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return &AnonymousSessionRow{
		CSRF: fields["csrf"],
	}, nil
}

func (m *AnonymousSessionManager) DestroySession(ctx context.Context, w http.ResponseWriter, sessionID string) error {
	err := m.DeleteSessionKVDB(ctx, sessionID)
	m.DeleteCookie(w)
	return err
}

func (m *AnonymousSessionManager) DeleteSessionKVDB(ctx context.Context, sessionID string) error {
	_, _ = m.KVDB.Delete(ctx, m.SessionRowKey(sessionID))
	return nil
}

func (m *AnonymousSessionManager) ExtendSession(ctx context.Context, w http.ResponseWriter, sessionID, encCookieValue string) {
	m.ExtendSessionKVDB(ctx, sessionID)
	m.ExtendCookie(w, encCookieValue)
}

func (m *AnonymousSessionManager) ExtendSessionKVDB(ctx context.Context, sessionID string) {
	m.ExtendSessionKVDBWithTTL(ctx, sessionID,
		time.Duration(m.Conf.ExpireIn)*time.Second)
}

func (m *AnonymousSessionManager) ExtendSessionKVDBWithTTL(ctx context.Context, sessionID string, ttl time.Duration) {
	_, _ = m.KVDB.Expire(ctx, m.SessionRowKey(sessionID), ttl)
}

func (m *AnonymousSessionManager) SetCookie(w http.ResponseWriter, sessionID string) error {
	encSessionID, err := m.Cipher.EncryptEncode([]byte(sessionID), m.cc)
	if err != nil {
		return fmt.Errorf("failed to encrypt anonymous session id. %v", err)
	}
	http.SetCookie(w, m.sessionCookie(encSessionID, m.Conf.ExpireIn))
	return nil
}

func (m *AnonymousSessionManager) ExtendCookie(w http.ResponseWriter, encValue string) {
	m.ExtendCookieWithMaxAge(w, encValue, m.Conf.ExpireIn)
}

func (m *AnonymousSessionManager) ExtendCookieWithMaxAge(w http.ResponseWriter, encValue string, maxAge int) {
	http.SetCookie(w, m.sessionCookie(encValue, maxAge)) // SAME encrypted value
}

func (m *AnonymousSessionManager) DeleteCookie(w http.ResponseWriter) {
	http.SetCookie(w, m.sessionCookie("", -1)) // Delete
}

func (m *AnonymousSessionManager) OpenCookie(r *http.Request) (sessionID, sealedCookieValue string, present bool, err error) {
	plain, sealed, present, err := m.openCookie(r)
	if !present || err != nil {
		return "", "", present, err
	}
	return string(plain), sealed, true, nil
}

func (m *AnonymousSessionManager) VerifyCookie(ctx context.Context, r *http.Request) *errs.Error {
	cookieSessionID, _, present, err := m.OpenCookie(r)
	if !present {
		return errs.CookieNotFound
	}
	if err != nil {
		return errs.InvalidCookie.WithCause(err)
	}
	found, err := m.SessionRowExists(ctx, cookieSessionID)
	if err != nil {
		return errs.KVDB.WithDetail("verify anonymous session cookie").WithCause(err)
	}
	if !found {
		return errs.CookieSessionNotFound
	}
	return nil
}
