package cookie

import (
	"context"

	"github.com/x64c/pola/base/errs"
)

func (m *UserSessionManager) FetchUpstreamAccessToken(ctx context.Context, sid, clientID string) (string, *errs.Error) {
	return m.FWUpstream.FetchAccessToken(ctx, m.SessionRowKey(sid), clientID)
}

func (m *UserSessionManager) FetchUpstreamRefreshToken(ctx context.Context, sid, clientID string) (string, *errs.Error) {
	return m.FWUpstream.FetchRefreshToken(ctx, m.SessionRowKey(sid), clientID)
}

func (m *UserSessionManager) StoreUpstreamTokenPair(ctx context.Context, sid, clientID, accessTkn, refreshTkn string) *errs.Error {
	return m.FWUpstream.StoreTokenPair(ctx, m.SessionRowKey(sid), clientID, accessTkn, refreshTkn)
}

// UpstreamTokenPairFields returns the sealed token pair as row fields, for
// whoever writes them together with the session row (StoreSession's fields).
func (m *UserSessionManager) UpstreamTokenPairFields(sid, clientID, accessTkn, refreshTkn string) (map[string]any, *errs.Error) {
	return m.FWUpstream.TokenPairFields(m.SessionRowKey(sid), clientID, accessTkn, refreshTkn)
}

func (m *AnonymousSessionManager) FetchUpstreamAccessToken(ctx context.Context, sid, clientID string) (string, *errs.Error) {
	return m.FWUpstream.FetchAccessToken(ctx, m.SessionRowKey(sid), clientID)
}

func (m *AnonymousSessionManager) FetchUpstreamRefreshToken(ctx context.Context, sid, clientID string) (string, *errs.Error) {
	return m.FWUpstream.FetchRefreshToken(ctx, m.SessionRowKey(sid), clientID)
}

func (m *AnonymousSessionManager) StoreUpstreamTokenPair(ctx context.Context, sid, clientID, accessTkn, refreshTkn string) *errs.Error {
	return m.FWUpstream.StoreTokenPair(ctx, m.SessionRowKey(sid), clientID, accessTkn, refreshTkn)
}
