package framework

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/x64c/pola/base/coord"
	"github.com/x64c/pola/base/jobsched"
	"github.com/x64c/pola/base/kvdbs"
	"github.com/x64c/pola/base/locking"
	"github.com/x64c/pola/base/pubsubs"
	"github.com/x64c/pola/base/security"
	"github.com/x64c/pola/base/sqldbs"
	"github.com/x64c/pola/base/storages"
	"github.com/x64c/pola/base/svc"
	"github.com/x64c/pola/base/throttle"
	"github.com/x64c/pola/base/uds"
	"github.com/x64c/pola/base/web"
	"github.com/x64c/pola/base/web/fwupstream"
	"github.com/x64c/pola/base/web/requests"
	"github.com/x64c/pola/base/web/session"
	"github.com/x64c/pola/base/web/sse"
)

type Core struct {
	// Identity — NewCore only. Unexported on purpose: what multiple launched
	// instances must agree on may be changed neither by app code between
	// Prepares nor by a conf key the decoder would quietly honor.
	appName    string
	coordMode  coord.Mode
	strictConf bool // "strict_conf" of .core.json; see StrictConf

	SvcTerminateTimeoutSecs int                                      `json:"svc_terminate_timeout_secs"` // REQUIRED (> 0). PER-SERVICE Terminate budget (each service gets a fresh deadline, sequentially). Worst-case total = N services × this. That total must fit under the process supervisor's kill window (e.g. systemd < 90s, launchd < 20s, docker stop < 10s).
	AppRoot                 string                                   `json:"-"`                          // NewCore's argument: the directory holding config/
	RootCtx                 context.Context                          `json:"-"`                          // Global Context with RootCancel
	RootCancel              context.CancelFunc                       `json:"-"`                          // CancelFunc for RootCtx
	WebServerConf           web.ServerConf                           `json:"-"`                          // LoadWebServerConf (.web-server.json). Zero when the app runs no web service.
	ClientIPResolver        requests.ClientIPResolver                `json:"-"`                          // PrepareWebService — derives the caller's address per the deployment's trusted proxies
	VolatileKV              *sync.Map                                `json:"-"`                          // map[string]string
	JwksServiceConf         security.JwksServiceConf                 `json:"-"`                          // LoadJwksServiceConf
	BaseHttpClient          *http.Client                             `json:"-"`                          // for requests to external apis
	RawSQLFSMap             map[string]fs.FS                         `json:"-"`                          // Set before PrepareSQLDBClients
	SQLDBClients            map[string]sqldbs.Client                 `json:"-"`                          // PrepareSQLDBClients
	HTMLTemplateStore       map[string]map[string]*template.Template `json:"-"`                          // PrepareHTMLTemplateStore
	FWUpstream              *fwupstream.Hub                          `json:"-"`                          // PrepareFWUpstream (.fwupstream-web.json): FW clients + at-rest token store
	KVDBClients             map[string]kvdbs.Client                  `json:"-"`                          // PrepareKVDBClients
	MainKVDB                kvdbs.DB                                 `json:"-"`                          // From KVDBClients or set directly
	LocalStorages           map[string]*storages.LocalStorage        `json:"-"`                          // PrepareStorages
	StorageClients          map[string]storages.Client               `json:"-"`                          // PrepareStorageClients

	// internal
	serviceGraph  serviceGraph   // services and the dependencies between them; drives start order, teardown order, and admission
	shutdownDone  chan struct{}  // closed once the shutdown walk has finished; what WaitServicesTerminated blocks on
	shutdownErr   error          // first error the walk recorded, including an abandoned service
	shutdownPanic *svcPanicError // first panic the walk recovered; re-raised by WaitServicesTerminated on its caller's goroutine
	shutdownOnce  sync.Once      // the walk publishes its result exactly once

	// Core's own services, deliberately unexported: an exported raw pointer
	// was callable behind the admission gate — the escape hatch the gate can't
	// close (svc.Service: no escape hatches). Every plane has its own path:
	// boot wiring holds the pointer its Prepare* returned, consumers go
	// through the *Handle accessors, operators through the node.
	udsService           *uds.Service      // PrepareUDSService
	jobSchedulerService  *jobsched.Service // PrepareJobSchedulerService
	webService           *web.Service      // PrepareWebService
	sessionService       *session.Service  // PrepareSessionService, the cookie session Prepares, PrepareBearerSessions
	throttleService      throttle.Limiter  // PrepareThrottleService (the INTERFACE; see there)
	sseService           *sse.Service      // PrepareSSEService
	pubsubBroker         pubsubs.Broker    // PreparePubSubService (the INTERFACE: the app built and chose the broker)
	actionLockingManager locking.Manager   // PrepareActionLocks, from the sealed mode; reached through ActionLockingManager

	// .web-cookie-session.json, loaded once by the first Prepare of cookie
	// sessions: the set that gives each host its user sessions, and the set
	// that gives it its anonymous ones.
	cookieSessionsLoaded bool
	cookieUserSetOf      map[string]*cookieSessionSet
	cookieAnonymousSetOf map[string]*cookieSessionSet

	// Core's own services' nodes, retained at their Prepare* so the *Handle
	// accessors (core_handles.go) can mint gated references. nil = the app
	// never prepared that service.
	udsNode          *ServiceNode
	jobSchedulerNode *ServiceNode
	webNode          *ServiceNode
	sessionNode      *ServiceNode
	throttleNode     *ServiceNode
	sseNode          *ServiceNode
	pubsubNode       *ServiceNode
}

// RegisterService registers a service with Core and returns its node — the
// identity other services name when they declare a dependency on it, and the
// record that carries whether this service may be used right now.
//
// This is the ONE registration path. The framework's own Prepare*Service
// methods call it exactly as an app's own service does, so the app-author route
// cannot quietly become second-class: if this API is awkward, the framework's
// five services feel it first.
//
// Dependencies are merged from two places, because neither alone is complete:
// what the SERVICE reports about what it was constructed with (ServiceDeps),
// and what the CALLER knows that the service itself cannot — most often that
// something inside its request path, a middleware it never sees, uses another
// service.
//
// A failed registration returns a nil node. Do not carry it onward: naming it
// as a dependency would report a second, misleading error against the wrong
// service and bury the real one.
func (c *Core) RegisterService(s svc.Service, extra ...ServiceDep) (*ServiceNode, error) {
	var deps []ServiceDep
	if sd, ok := s.(ServiceDeps); ok {
		deps = append(deps, sd.ServiceDeps()...) // copied — never append onto the service's own slice
	}
	deps = append(deps, extra...)

	node, err := c.serviceGraph.add(s, deps...)
	if err != nil {
		return nil, err
	}
	logRegistered(node)
	return node, nil
}

// RegisterServiceFunc registers a service its factory builds. The factory receives Deps — the dependencies declared
// here, resolved — and takes its handles from it, so whatever the service uses is an edge of the graph. Use it when
// the service, or something built into it, uses another service; RegisterService remains the call for a service
// constructed before registration.
//
// name is the instance's registered name, needed before the service exists; the built service must report the same
// Name(). A service that declares its own dependencies (ServiceDeps) has them joined to the ones declared here, as
// RegisterService does. Nothing may register while the factory runs, and a failed build registers nothing.
func (c *Core) RegisterServiceFunc(name string, build func(d Deps) (svc.Service, error), deps ...ServiceDep) (*ServiceNode, error) {
	g := &c.serviceGraph
	n, err := g.resolve(name, deps...)
	if err != nil {
		return nil, err
	}
	s, err := func() (svc.Service, error) {
		g.factoryPendingNode = n
		defer func() { g.factoryPendingNode = nil }() // also when build panics
		return build(Deps{name: name, declared: deps, edges: n.deps})
	}()
	if err != nil {
		return nil, fmt.Errorf("service graph: building %q: %w", name, err)
	}
	if s == nil {
		return nil, fmt.Errorf("service graph: the factory for %q returned a nil service", name)
	}
	if s.Name() != name {
		return nil, fmt.Errorf("service graph: the factory for %q built a service named %q — one instance, one name", name, s.Name())
	}
	if sd, ok := s.(ServiceDeps); ok {
		if n, err = g.resolve(name, append(slices.Clone(sd.ServiceDeps()), deps...)...); err != nil {
			return nil, err
		}
	}
	n.svc = s
	g.attach(n)
	logRegistered(n)
	return n, nil
}

// logRegistered prints the one registration line both registration paths share.
func logRegistered(n *ServiceNode) {
	if len(n.deps) == 0 {
		log.Printf("[INFO] registered service: %s", n.name)
	} else {
		log.Printf("[INFO] registered service: %s (depends on %s)", n.name, n.dependencyList())
	}
}

// StartServices seals the graph, then starts every service DEPENDENCIES FIRST —
// the levels walked from the deepest to level 0, so nothing starts before what
// it depends on is already RUNNING.
//
// A service is admitted the moment it starts. Admission is the app-level
// verdict on whether a service may be used, kept separate from the service's
// own phase because the two legitimately disagree during a degraded shutdown.
//
// Within a level the services are independent and could start concurrently.
// They do not yet: parallel start is only safe once Start is contractually
// honest (returns only when genuinely started) and cancellable, and once a
// failure can roll back what already started. Neither exists yet, and order —
// not parallelism — is what this walk had to fix.
func (c *Core) StartServices() error {
	// Registration closes here, and what could not be settled during it is
	// settled now — an optional dependency that was unresolved at the time is
	// either genuinely absent or was registered too late, and only now can the
	// two be told apart. Validate before starting anything: at boot, refusing
	// to run costs nothing, and a graph validated after services are already
	// running would be reporting on a process it can no longer prevent.
	if err := c.serviceGraph.seal(); err != nil {
		return err
	}
	levels := c.serviceGraph.levels()
	log.Printf("[INFO] starting all services (%d, in %d dependency levels)", len(c.serviceGraph.nodes), len(levels))
	c.shutdownDone = make(chan struct{})
	started := make([]*ServiceNode, 0, len(c.serviceGraph.nodes))
	// inline slices.Backward
	for i := len(levels) - 1; i >= 0; i-- {
		for _, n := range levels[i] {
			if err := startNode(n, c.RootCtx); err != nil {
				c.rollbackStarted(started, n, err)
				// A panicking Start continues as a panic — after the rollback
				// this frame owes. Start is called on this goroutine, so the
				// re-raise lands on StartServices' caller directly.
				if sp, ok := errors.AsType[*svcPanicError](err); ok {
					panic(sp.val)
				}
				return err
			}
			n.admitted.Store(true)
			// One collector per node, so a barrier can wait for THIS service
			// rather than merely counting how many have reported.
			go func(n *ServiceNode) {
				// Terminated() is the service author's code. A panic here has
				// no signal to deliver, so the node reaches its terminate
				// deadline and is abandoned — degraded, but still ordered.
				defer func() {
					if rcv := recover(); rcv != nil {
						log.Printf("[PANIC] service %q Terminated() relay panicked: %v\n%s — no signal will be collected; the node will be abandoned at its terminate deadline", n.name, rcv, debug.Stack())
					}
				}()
				n.termSig <- <-n.svc.Terminated()
			}(n)
			started = append(started, n)
		}
	}
	return nil
}

// startNode calls one service's Start, converting a panic into a
// *svcPanicError with the stack logged where it happened. The caller decides
// what the panic becomes: the boot walk rolls back and re-raises it, the
// operator path reports it as the command's error.
func startNode(n *ServiceNode, parentCtx context.Context) (err error) {
	defer func() {
		if rcv := recover(); rcv != nil {
			stack := debug.Stack()
			log.Printf("[PANIC] service %q panicked during start: %v\n%s", n.name, rcv, stack)
			err = &svcPanicError{node: n.name, val: rcv, stack: stack}
		}
	}()
	return n.svc.Start(parentCtx)
}

// rollbackStarted tears down what a failed boot had already brought up, so a
// process that will not run also leaves nothing running.
//
// Unwound in reverse start order, which is dependents-before-dependencies for
// free: services were started deepest-level-first, so walking that list
// backwards is the same order the shutdown walk uses.
//
// The service that FAILED is not touched. It never reported started, so there
// is nothing to wait for — and by the Start contract a failed start leaves
// nothing behind. If an implementation breaks that contract, the leak is its
// own; the framework cannot tell the difference between "cleaned up after
// itself" and "half-built and lying".
//
// This is only this simple because starts are serial: every other service has
// either fully started or not begun, so there is no in-flight start to cancel.
// In-level start concurrency needs a cancellable Start before it is safe.
func (c *Core) rollbackStarted(started []*ServiceNode, failed *ServiceNode, cause error) {
	log.Printf("[ERROR] service %q failed to start: %v", failed.name, cause)
	if len(started) == 0 {
		log.Printf("[INFO] boot rollback: nothing had started yet")
		return
	}
	log.Printf("[INFO] boot rollback: tearing down %d already-started service(s)", len(started))
	// inline slices.Backward
	for i := len(started) - 1; i >= 0; i-- {
		if err := c.terminateNode(started[i]); err != nil {
			log.Printf("[ERROR] boot rollback: %v", err)
		}
	}
	log.Printf("[INFO] boot rollback complete — no service left running")
}

// StartServiceNode starts one service on operator action and admits it on
// success — the same pairing StartServices applies at boot. The runtime
// lineage is Core's RootCtx, as at boot, so app shutdown still cancels a
// service an operator resumed.
func (c *Core) StartServiceNode(n *ServiceNode) error {
	if n == nil || n.svc == nil {
		return fmt.Errorf("start: no service behind this node")
	}
	// A panicking Start reaches the operator as the command's error (startNode
	// converts it, stack logged there); the service stays un-admitted.
	if err := startNode(n, c.RootCtx); err != nil {
		return err
	}
	n.admitted.Store(true)
	return nil
}

// StopServiceNode pauses one service on operator action. Admission is revoked
// FIRST — the same ordering terminateNode uses — so no new use begins while
// the service is stopping. Stop is a pause (svc.Service): the passive state
// survives and every method stays callable, so the handle in front is the only
// thing telling new callers "unavailable". A stopped service stays un-admitted
// until an operator starts it again — including when Stop itself returns an
// error, since a service that failed to stop cleanly is not one to readmit.
func (c *Core) StopServiceNode(ctx context.Context, n *ServiceNode) (err error) {
	if n == nil || n.svc == nil {
		return fmt.Errorf("stop: no service behind this node")
	}
	// A panicking Stop reaches the operator as the command's error; admission
	// was already revoked, and a service that failed to stop cleanly stays
	// un-admitted — the same rule as an ordinary Stop error.
	defer func() {
		if rcv := recover(); rcv != nil {
			stack := debug.Stack()
			log.Printf("[PANIC] service %q panicked during stop: %v\n%s", n.name, rcv, stack)
			err = &svcPanicError{node: n.name, val: rcv, stack: stack}
		}
	}()
	n.admitted.Store(false)
	return n.svc.Stop(ctx)
}

// WaitServicesTerminated blocks until the shutdown walk has finished, and
// returns the first error it recorded — including a service that was abandoned,
// so an app can exit non-zero on a shutdown that discarded work.
//
// If a service PANICKED during the walk, this call re-raises that panic here —
// on its caller's goroutine — once the ordered teardown has completed. The
// framework never converts the panic into a return value: it defers it past
// the release it owes, then lets it continue. Uncaught, the process dies by
// panic as it would have anyway; a defer/recover around this call (or around
// app.Run) is where an application chooses otherwise. The panicking service's
// stack is logged at the recover site — the re-raise carries the value only.
func (c *Core) WaitServicesTerminated() error {
	<-c.shutdownDone
	if c.shutdownPanic != nil {
		panic(c.shutdownPanic.val)
	}
	return c.shutdownErr
}

// TerminateServices tears every service down DEPENDENTS FIRST — the levels
// walked from 0 upwards, with a completion barrier at each level.
//
// The barrier is the guarantee, not the order. Terminate is documented as
// asynchronous and can return while a service is still winding down (a web
// service's drain runs on its own budget), so initiating teardown in the right
// sequence proves nothing on its own. Each level waits for every one of its
// services to actually report Terminated before the next level — the services
// they depend on — is touched at all.
//
// Within a level the services are independent, so they tear down concurrently.
// That is a correctness property rather than a speed one: a serial walk costs
// the SUM of every teardown, and the whole walk has to fit inside the
// supervisor's kill window, so serializing services that never had reason to
// wait for each other is what turns a well-behaved shutdown into a SIGKILL.
func (c *Core) TerminateServices() {
	levels := c.serviceGraph.levels()
	log.Printf("[INFO] terminating all services (%d, in %d dependency levels)", len(c.serviceGraph.nodes), len(levels))
	var firstErr error
	for i, level := range levels {
		var wg sync.WaitGroup
		errs := make([]error, len(level))
		for j, n := range level {
			wg.Go(func() { errs[j] = c.terminateNode(n) })
		}
		wg.Wait() // ←── THE BARRIER: level i is fully terminated before level i+1 is touched
		for _, err := range errs {
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if sp, ok := errors.AsType[*svcPanicError](err); ok && c.shutdownPanic == nil {
				c.shutdownPanic = sp // first panic wins; later ones stay node errors, already logged with their stacks
			}
		}
		log.Printf("[INFO] terminate level %d/%d complete (%d services)", i, len(levels)-1, len(level))
	}
	c.shutdownOnce.Do(func() {
		c.shutdownErr = firstErr
		close(c.shutdownDone)
	})
}

// terminateNode revokes a service's admission, terminates it, and waits for it
// to report — or gives up and says so.
//
// Admission is revoked FIRST so that no new use can begin while the service is
// being torn down. It cannot help a caller already inside; that is the
// service's own obligation (svc.Service: methods stay safe after Terminate).
//
// A PER-SERVICE budget: one slow teardown must not starve the services behind
// it (a shared budget would hand the healthy services after it an
// already-expired ctx).
//
// If the report never comes, the node is ABANDONED: recorded, logged, and the
// walk continues. Holding the invariant absolutely would mean the supervisor
// eventually SIGKILLs the process, discarding the cleanup of every service that
// would have terminated perfectly. At shutdown the alternative to breaking the
// guarantee is not staying correct, it is losing everyone's cleanup — so we
// break it in one defined direction, loudly, and report a degraded shutdown.
func (c *Core) terminateNode(n *ServiceNode) (err error) {
	// A panic from the service's Terminate fires on this walk goroutine — the
	// only frame that can recover it. The node is ABANDONED: its release
	// provably never completed and no Terminated signal will ever come. The
	// stack is logged here, where it exists; the panic value travels on as
	// this node's error and is re-raised by WaitServicesTerminated once the
	// ordered walk has finished.
	defer func() {
		if rcv := recover(); rcv != nil {
			n.abandoned = true
			stack := debug.Stack()
			log.Printf("[PANIC] service %q panicked during terminate — ABANDONED (its release never completed): %v\n%s", n.name, rcv, stack)
			err = &svcPanicError{node: n.name, val: rcv, stack: stack}
		}
	}()
	n.admitted.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(c.SvcTerminateTimeoutSecs)*time.Second)
	defer cancel()
	_ = n.svc.Terminate(ctx) // the error travels on the terminated channel, not here
	select {
	case err := <-n.termSig:
		return err
	case <-ctx.Done():
		n.abandoned = true
		log.Printf("[ERROR] service %q ABANDONED: no Terminated signal within %ds — whatever it depends on is now being torn down without the guarantee that it is finished with it", n.name, c.SvcTerminateTimeoutSecs)
		return fmt.Errorf("service %q abandoned: terminate deadline exceeded", n.name)
	}
}
