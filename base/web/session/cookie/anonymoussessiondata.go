package cookie

import (
	"context"

	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/fwupstream"
)

// AnonymousSessionData is one request's view of the anonymous session it came with.
type AnonymousSessionData struct {
	ID  string // the session's id
	Mgr *AnonymousSessionManager

	csrfSecret string    // the session's stored CSRF value
	host       *web.Host // the host the request is served on

	upATknSlots fwupstream.TknSlots // cached upstream access-token reads, lazy, keyed by client id
	upRTknSlots fwupstream.TknSlots // cached upstream refresh-token reads, lazy, keyed by client id
}

// NewAnonymousSessionData is the data of the session id for a request served
// on host. csrfSecret is the session row's CSRF value
// (AnonymousSessionRow.CSRF).
func NewAnonymousSessionData(mgr *AnonymousSessionManager, host *web.Host, id, csrfSecret string) *AnonymousSessionData {
	return &AnonymousSessionData{ID: id, Mgr: mgr, csrfSecret: csrfSecret, host: host}
}

// CSRFToken and CSRFTokenFor are as UserSessionData's.
func (sd *AnonymousSessionData) CSRFToken() string {
	return sd.Mgr.csrfToken(sd.csrfSecret, sd.host)
}

func (sd *AnonymousSessionData) CSRFTokenFor(host *web.Host) string {
	if host == nil || !sd.Mgr.ServesHost(host.Name) {
		return ""
	}
	return sd.Mgr.csrfToken(sd.csrfSecret, host)
}

func (sd *AnonymousSessionData) SessionID() string { return sd.ID }

type ctxKeyAnonymousSession struct{}

func WithAnonymousSessionData(ctx context.Context, sd *AnonymousSessionData) context.Context {
	return context.WithValue(ctx, ctxKeyAnonymousSession{}, sd)
}

func AnonymousSessionDataFromContext(ctx context.Context) (*AnonymousSessionData, bool) {
	sd, ok := ctx.Value(ctxKeyAnonymousSession{}).(*AnonymousSessionData)
	return sd, ok
}
