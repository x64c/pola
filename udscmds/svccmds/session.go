package svccmds

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/x64c/pola/base/framework"
	"github.com/x64c/pola/base/svc"
	"github.com/x64c/pola/base/web/session"
)

// Session is the svc-cmd for the session service. Beyond the lifecycle verbs it
// switches the session protocols on and off (svc.Switchable). bearer is one
// switch. cookie has one switch per manager: the user sessions and the
// anonymous sessions of a host each have one, and hosts that share sessions
// share the switch. "enable cookie" acts on all of them, "enable cookie
// <host>" on those of that host, "enable cookie <host> user" on one.
type Session struct {
	AppProvider framework.AppProviderFunc
	name        string // optional override; defaults to "session"
}

func (h *Session) Name() string {
	if h.name == "" {
		return "session"
	}
	return h.name
}
func (h *Session) Rename(name string) { h.name = name }
func (h *Session) Usage() string {
	return "start | stop [--ttl <dur>] | status | enable <protocol> [host [user|anonymous]] | disable <protocol> [host [user|anonymous]]"
}

func (h *Session) Handle(subcmd string, args []string, w io.Writer) error {
	appCore := h.AppProvider().AppCore()
	node := appCore.SessionHandle().Node()
	// Typed reach on the NODE plane: operator commands act on services
	// regardless of admission (inspecting or switching a stopped service is
	// the point), so the type comes back from the node by assertion — the
	// node is already the operator's object, and an absent service fails the
	// assertion cleanly.
	s, ok := node.Service().(*session.Service)
	if !ok {
		return fmt.Errorf("%s service not configured in this app", h.Name())
	}
	switch subcmd {
	case "start", "stop":
		// Lifecycle goes through Core's operator ops so admission follows the
		// action; the session-specific status shape prints below.
		if err := doLifecycle(appCore, node, subcmd, args); err != nil {
			return err
		}
	case "enable":
		return setSessionProtocol(node, s, args, true, w)
	case "disable":
		return setSessionProtocol(node, s, args, false, w)
	case "status":
		// fall through to status print
	default:
		return fmt.Errorf("unknown subcommand %q (supported: start, stop, status, enable <protocol> [host [user|anonymous]], disable <protocol> [host [user|anonymous]])", subcmd)
	}
	printSessionStatus(node, s, w)
	return nil
}

func setSessionProtocol(n *framework.ServiceNode, s *session.Service, args []string, enable bool, w io.Writer) error {
	names := sessionProtocolNames(s)
	if len(args) < 1 {
		return fmt.Errorf("missing protocol name (configured: %s)", strings.Join(names, ", "))
	}
	if len(args) > 3 {
		return fmt.Errorf("too many arguments: %s <protocol> [host [user|anonymous]]", map[bool]string{true: "enable", false: "disable"}[enable])
	}
	host, shape := "", ""
	if len(args) > 1 {
		host = args[1]
	}
	if len(args) > 2 {
		shape = args[2]
	}
	switches, err := sessionSwitches(s, args[0], host, shape)
	if err != nil {
		return err
	}
	for _, sw := range switches {
		if enable {
			sw.Switchable.Enable()
		} else {
			sw.Switchable.Disable()
		}
	}
	printSessionStatus(n, s, w)
	return nil
}

// sessionSwitch is one on/off switch of the session service as the operator
// sees it: "bearer", or one cookie session manager — "cookie[<hosts>] user"
// or "cookie[<hosts>] anonymous", <hosts> being the hosts it serves.
type sessionSwitch struct {
	Label string
	svc.Switchable
}

// sessionSwitches returns the switches the arguments select, in label order.
// bearer takes no host: bearer sessions are the app's. cookie with no host is
// every cookie switch; with a host, those of the managers that serve it —
// also the other hosts' when they share the sessions; with a shape, the one.
//
//   - Returns: an error when the protocol is unknown or not configured, when
//     bearer is given a host, when the shape is neither user nor anonymous,
//     or when the host has no such cookie sessions.
func sessionSwitches(s *session.Service, protocol, host, shape string) ([]sessionSwitch, error) {
	switch protocol {
	case "bearer":
		if s.BearerSessionManager == nil {
			break
		}
		if host != "" {
			return nil, fmt.Errorf("bearer sessions are not per host: no host argument (got %q)", host)
		}
		return []sessionSwitch{{"bearer", s.BearerSessionManager}}, nil
	case "cookie":
		if len(s.UserCookieSessionManagers) == 0 && len(s.AnonymousCookieSessionManagers) == 0 {
			break
		}
		if shape != "" && shape != "user" && shape != "anonymous" {
			return nil, fmt.Errorf("unknown shape %q: user or anonymous", shape)
		}
		var switches []sessionSwitch
		if shape != "anonymous" {
			switches = append(switches, cookieSwitches(s.UserCookieSessionManagers, "user", host)...)
		}
		if shape != "user" {
			switches = append(switches, cookieSwitches(s.AnonymousCookieSessionManagers, "anonymous", host)...)
		}
		if len(switches) == 0 { // only with a host: without one there is at least one manager
			hosts := slices.Sorted(maps.Keys(s.UserCookieSessionManagers))
			for _, h := range slices.Sorted(maps.Keys(s.AnonymousCookieSessionManagers)) {
				if _, both := s.UserCookieSessionManagers[h]; !both {
					hosts = append(hosts, h)
				}
			}
			slices.Sort(hosts)
			what := "cookie sessions"
			if shape != "" {
				what = shape + " cookie sessions"
			}
			return nil, fmt.Errorf("host %q has no %s (hosts with cookie sessions: %s)", host, what, strings.Join(hosts, ", "))
		}
		slices.SortFunc(switches, func(a, b sessionSwitch) int { return strings.Compare(a.Label, b.Label) })
		return switches, nil
	}
	return nil, fmt.Errorf("unknown or unconfigured protocol %q (configured: %s)", protocol, strings.Join(sessionProtocolNames(s), ", "))
}

// cookieSwitches returns one switch per manager in byHost — a manager several
// hosts share is one switch, labelled with all of them — or, when host is
// not empty, only the one that serves host.
func cookieSwitches[M interface {
	comparable
	svc.Switchable
}](byHost map[string]M, shape, host string) []sessionSwitch {
	hostsOf := make(map[M][]string, len(byHost))
	for _, h := range slices.Sorted(maps.Keys(byHost)) {
		hostsOf[byHost[h]] = append(hostsOf[byHost[h]], h)
	}
	label := func(m M) string { return "cookie[" + strings.Join(hostsOf[m], ",") + "] " + shape }
	if host != "" {
		m, ok := byHost[host]
		if !ok {
			return nil
		}
		return []sessionSwitch{{label(m), m}}
	}
	switches := make([]sessionSwitch, 0, len(hostsOf))
	for m := range hostsOf {
		switches = append(switches, sessionSwitch{label(m), m})
	}
	return switches
}

func sessionProtocolNames(s *session.Service) []string {
	var names []string
	if len(s.UserCookieSessionManagers) > 0 || len(s.AnonymousCookieSessionManagers) > 0 {
		names = append(names, "cookie")
	}
	if s.BearerSessionManager != nil {
		names = append(names, "bearer")
	}
	return names
}

func printSessionStatus(n *framework.ServiceNode, s *session.Service, w io.Writer) {
	printLifecycleStatus(n, w)
	for _, name := range sessionProtocolNames(s) {
		switches, _ := sessionSwitches(s, name, "", "")
		for _, sw := range switches {
			enabled := "disabled"
			if sw.Enabled() {
				enabled = "enabled"
			}
			// "serving" is the wrapper gate's actual verdict: admitted && enabled.
			serving := "not-serving"
			if n.Admitted() && sw.Enabled() {
				serving = "serving"
			}
			_, _ = fmt.Fprintf(w, "  %s: %s (%s)\n", sw.Label, enabled, serving)
		}
	}
}
