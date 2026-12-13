package cookie

import (
	"context"

	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/fwupstream"
)

// UserSessionData is one request's view of the user session it came with.
type UserSessionData[UID comparable] struct {
	ID     string // the session's id
	UIDStr string // the user id as stored
	UID    UID    // the user id, parsed
	Mgr    *UserSessionManager

	csrfSecret string    // the session's stored CSRF value
	host       *web.Host // the host the request is served on

	upATknSlots fwupstream.TknSlots // cached upstream access-token reads, lazy, keyed by client id
	upRTknSlots fwupstream.TknSlots // cached upstream refresh-token reads, lazy, keyed by client id
}

// NewUserSessionData is the data of the session id, user uid, for a request
// served on host. csrfSecret is the session row's CSRF value
// (UserSessionRow.CSRF).
func NewUserSessionData[UID comparable](mgr *UserSessionManager, host *web.Host, id, uidStr string, uid UID, csrfSecret string) *UserSessionData[UID] {
	return &UserSessionData[UID]{ID: id, UIDStr: uidStr, UID: uid, Mgr: mgr, csrfSecret: csrfSecret, host: host}
}

// CSRFToken is the session's CSRF token on the host the request is served
// on: what that host's pages carry, and what its CSRF check accepts.
func (sd *UserSessionData[UID]) CSRFToken() string {
	return sd.Mgr.csrfToken(sd.csrfSecret, sd.host)
}

// CSRFTokenFor is the token host accepts for this session — for a page of
// this host that sends a request to another host of the same cookie family.
// Empty when the session is not served on host.
func (sd *UserSessionData[UID]) CSRFTokenFor(host *web.Host) string {
	if host == nil || !sd.Mgr.ServesHost(host.Name) {
		return ""
	}
	return sd.Mgr.csrfToken(sd.csrfSecret, host)
}

func (sd *UserSessionData[UID]) SessionID() string { return sd.ID }

type ctxKeyUserSession[UID comparable] struct{}

func WithUserSessionData[UID comparable](ctx context.Context, sd *UserSessionData[UID]) context.Context {
	return context.WithValue(ctx, ctxKeyUserSession[UID]{}, sd)
}

func UserSessionDataFromContext[UID comparable](ctx context.Context) (*UserSessionData[UID], bool) {
	sd, ok := ctx.Value(ctxKeyUserSession[UID]{}).(*UserSessionData[UID])
	return sd, ok
}
