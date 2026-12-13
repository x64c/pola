# Session Service

A **host** for the per-protocol session managers (cookie, bearer, future
flavors). Owns the shared state those managers coordinate against —
the `SessionLocks` store and the `KVDB` reference — and runs nothing in
the background: the lock store manages its own memory (entries exist only
while held or waited for; see `base/locking`), so there is nothing left for
this service to tick over.

This service is not independent infrastructure that does its own work —
it's a container that becomes useful only when at least one session
manager is attached, plus the admission gate the session middleware
checks per request.

What it holds:

- `SessionLocks` (`locking.Store`) — the per-session critical-section
  lock store, shared with every attached manager. Which implementation
  fills the seat is the app's, given when the Service is constructed.
- The `KVDB` reference the managers read and write sessions through.
- The managers of each session protocol: `BearerSessionManager`, one for
  the app, and the cookie managers, kept by the name of the host they
  serve in `UserCookieSessionManagers` and `AnonymousCookieSessionManagers`.
  Bearer sessions are the app's — a token is a client's, whatever host it
  is presented to. Cookie sessions are a host's: its user sessions and its
  anonymous ones each have a manager, and hosts that share sessions have
  the same one (see
  *Cookie sessions* below). Each manager is a **concrete type specific to
  its protocol** — no shared interface. All of this is
  available from the moment it is attached and stays available for the
  lifetime of the process.

## Construct

`NewService(kvdb, lockingManager)` (`NewServiceAs(name, …)` to name the
instance):
- Takes the KVDB the managers read and write sessions through, and the lock
  store they share. The service picks neither.

Once the Service is constructed, the app attaches the session managers for
whichever protocols it uses:
- `UserCookieSessionManagers[<host>]`, `AnonymousCookieSessionManagers[<host>]`
  — the cookie managers of one host, filled by the framework's Prepare calls
- `BearerSessionManager` — the app's one bearer manager

An app uses one, the other, or both. Unwired fields stay `nil` and the
middleware paths for those protocols are simply never reached.

## Cookie sessions: a host's own, or a cookie family's

A host lists the shapes of cookie sessions it uses — `user` (logged-in
users) and `anonymous` — and each shape says which cookie it rides on
(`.web-cookie-session.json`):

```json
{
  "keyrings":        { "<keyring>": { "active": "…", "keys": { … } } },
  "cookie_families": { "<family>":  { "domain": "<domain>", "keyring": "<keyring>" } },
  "hosts": {
    "<host>": {
      "user":      { "cookie": "__Host-", "keyring": "<keyring>", "login_path": "/login", … },
      "anonymous": { "cookie": "<family>", … }
    }
  }
}
```

| `"cookie"` | the sessions | the cookie | the keyring |
|---|---|---|---|
| `"__Host-"` | the host's own | host-only (`__Host-session`, `__Host-public-session`): returned to the one hostname that set it | named by the shape |
| a cookie family | shared by every host whose shape names the family: a login on one is a login on all | `Domain=<domain>` (`__Secure-session-<app>.<family>`, `__Secure-public-session-<app>.<family>`) | named by the family; the shape names none |

Each shape of each host is prepared by its own call —
`PrepareUserCookieSessions(host, …)`, `PrepareAnonymousCookieSessions(host, …)`
— and gets a manager of its own type; hosts on one family get the same
manager. The two shapes of a host are independent: it may share its logins
and keep its anonymous sessions to itself, share both, or neither. One host
that is reached by several hostnames and wants one login on all of them
uses a family alone.

Hosts on one family are one of everything for those sessions: one keyring,
one expiry, one `max_sessions_per_user` counted across them, one on/off
switch, and a logout on any of them ends the session on all — so their
conf for the shape is the same. What stays each host's own is what happens
on that host and nowhere else: its routes, its login flow (a flow leaves
from a hostname and returns to it), its origin check and CSRF token —
sharing sessions does not make one host accept another's pages
(`handlerwrappers.CheckOriginHeader`: `AlsoAllowHosts`) — and where it
sends a visitor to log in: `login_path` on itself, or, with `login_host`,
on another host of the same family, after which the browser is returned to
what the request was for.

Conf that is wrong in itself stops the boot. Conf that is well formed and
used by nothing — a shape no call prepared, a family or a keyring nothing
names — is a `[WARN]` line, or stops the boot under `strict_conf`
(`.core.json`).

A domain cookie is weaker than a host-only one, by what browsers do and no
server can change: every hostname below the domain receives it, whoever
serves that hostname, and any of them can set a cookie for the whole
domain. A manager therefore trusts neither the order nor the number of
the cookies it is sent: it opens each cookie that has its name, takes the
one it sealed, and refuses two that name different sessions. It cannot
see a cookie that replaced the real one — so a family's domain is the
narrowest that covers its hosts, and a family is used only where every
hostname below its domain is trusted.

## Start() / Stop()

Pure state transitions — there is no background work to begin or halt.
The states still matter: they are what the admission gate answers with,
so stopping the service makes the session middleware refuse, exactly as
for any other service. The session *data* is independent of this
lifecycle: KVDB rows keep expiring on their TTLs, and the lock store
keeps draining itself, whatever state the service is in.

## Terminate()

Terminal: state stays `TERMINATING`; the service cannot be `Start`ed
again in this process lifetime. Fires its `Terminated()` channel, so
whoever waits on it can count this service as done.
There is no stop activity to wait for, so it completes immediately and
always cleanly.

No in-process resources to release; the lock store and the session
managers are reclaimed by GC at process exit. KVDB-side cleanup remains
the KVDB's responsibility (TTL).

## Operator note

If you need to drain or invalidate sessions, do it through the manager
APIs (e.g. a cookie manager's `DestroyUserSession` or by deleting the
relevant KVDB keys). Stopping the service gates the middleware; it has no
effect on session validity or session-row presence.
