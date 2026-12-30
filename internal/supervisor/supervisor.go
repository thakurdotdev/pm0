//go:build linux

// Package supervisor is the registry layer over the machine actors: it
// allocates pm_ids, resolves identifiers (numeric id or app name) the way
// the pm2 CLI does, and exposes list/describe views for the M2 daemon's
// jlist rendering.
//
// pm_id policy (docs/compat.md §3.2): ids are non-negative, unique among
// registered apps, and `start` allocates the LOWEST unused id — deleting an
// app frees its id for reuse, exactly like pm2.
//
// Concurrency: registry mutations (id allocation, register, remove) are
// serialized under one mutex. Commands that run a kill path (stop,
// restart, delete) resolve the app under the lock and then run on the
// app's own mailbox actor WITHOUT it, so a slow stop never blocks list,
// describe, or commands aimed at other apps.
package supervisor

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pm0/pm0/internal/config"
	"github.com/pm0/pm0/internal/machine"
	"github.com/pm0/pm0/internal/proc"
)

// ErrNotFound is returned when an identifier matches no registered app.
var ErrNotFound = errors.New("supervisor: no such app")

// AppView pairs the immutable config with the runtime snapshot — the two
// halves of a jlist element (§2.1/§2.2). ID is the pm_id; Serial is the
// REGISTRATION serial (unique per registered app incarnation, runtime-only
// — pm_ids are reused after the registry empties, and the ops layer must
// not confuse a deleted app's runner with its successor at the same id).
// Marker is the app's attribution marker (sanitized name + pm id) — the
// key monitoring attribution matches child environments against.
type AppView struct {
	ID      int
	Serial  uint64
	Marker  string
	Config  config.App
	Runtime machine.Snapshot
}

// Supervisor owns the app registry.
type Supervisor struct {
	launcher *proc.Launcher

	mu   sync.Mutex
	apps map[int]*machine.App

	// clusterPreload is the M6 reuseport preload path; launched node
	// cluster instances --require it. Set once by the daemon at boot.
	clusterPreload string

	// reloadMu serializes reloads (each holds registry ops piecemeal
	// while its roll is in flight; two concurrent rolls of the same
	// family would race the parked slots).
	reloadMu sync.Mutex

	// Registration serials (runtime-only): one per app incarnation,
	// handed to AppView so consumers keyed by pm_id can detect reuse.
	serials    map[int]uint64
	nextSerial uint64

	// version counts registry mutations (register/delete). The ops loop
	// reads it to skip per-tick registry copies when nothing changed —
	// the lazy-tick item from docs/benchmarks2.md. Atomic reads without
	// the registry lock.
	version uint64
}

// New creates the registry. The launcher (and thus the reaper) is shared.
func New(l *proc.Launcher) *Supervisor {
	return &Supervisor{
		launcher: l,
		apps:     make(map[int]*machine.App),
		serials:  make(map[int]uint64),
	}
}

// SetClusterPreload records the cluster preload path (daemon boot: the
// file is written into PM0_HOME before any cluster start).
func (s *Supervisor) SetClusterPreload(path string) { s.clusterPreload = path }

// clusterPreloadPath exposes the preload for machine.Options.
func (s *Supervisor) clusterPreloadPath() string { return s.clusterPreload }

// bumpVersionLocked counts a registry mutation. Caller holds s.mu.
func (s *Supervisor) bumpVersionLocked() { atomic.AddUint64(&s.version, 1) }

// Version reports the registry mutation counter (monotonic). Callers use
// it to detect change without copying the registry.
func (s *Supervisor) Version() uint64 { return atomic.LoadUint64(&s.version) }

// assignSerialLocked stamps a fresh serial for id. Caller holds s.mu.
func (s *Supervisor) assignSerialLocked(id int) uint64 {
	s.nextSerial++
	s.serials[id] = s.nextSerial
	return s.nextSerial
}

// StartApp validates, allocates the next pm_id (highest live id + 1), registers the
// app, and starts it. A spawn failure still REGISTERS the app (parked
// errored — pm2 keeps bad scripts listed) and returns the error alongside
// the id.
func (s *Supervisor) StartApp(cfg config.App) (int, error) {
	ids, errs := s.StartApps([]config.App{cfg}, nil)
	return ids[0], errs
}

// StartApps registers and starts a batch, allocating a CONTIGUOUS block of
// pm_ids just above the highest live id (compat.md §3.2: -i N instances take consecutive
// ids named <name>-0..<name>-N-1). fill runs for each app with the
// allocated id BEFORE the machine is built, under the registry lock — the
// daemon uses it to inject per-id log/pid paths without an allocate/use
// race. A spawn failure still registers that app (parked errored); the
// batch continues and the first error is returned.
func (s *Supervisor) StartApps(cfgs []config.App, fill func(cfg config.App, id int) config.App) ([]int, error) {
	return s.startApps(cfgs, fill, 0, 0)
}

// RestoreApp seeds the counters from a saved worker when its tree is gone.
func (s *Supervisor) RestoreApp(cfg config.App, fill func(config.App, int) config.App, restarts, reloads int) ([]int, error) {
	return s.startApps([]config.App{cfg}, fill, restarts, reloads)
}

func (s *Supervisor) startApps(cfgs []config.App, fill func(config.App, int) config.App, restarts, reloads int) ([]int, error) {
	if len(cfgs) == 0 {
		return nil, errors.New("supervisor: empty start batch")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Max+1 allocation: new ids continue from the highest id still
	// registered, so deleting the newest apps frees their ids (10 apps,
	// add 5 -> 11..15, delete those 5 -> next is 11 again). Gaps in the
	// middle are NOT refilled, and an empty registry starts at 0.
	id := s.maxIDLocked() + 1

	ids := make([]int, 0, len(cfgs))
	var firstErr error
	for k, cfg := range cfgs {
		pid := id + k
		if fill != nil {
			cfg = fill(cfg, pid)
		}
		app, err := machine.New(cfg, s.launcher, machine.Options{
			ID:                 pid,
			InitialRestarts:    restarts,
			InitialReloads:     reloads,
			ClusterPreloadPath: s.clusterPreloadPath(),
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			ids = append(ids, -1)
			continue
		}
		s.apps[pid] = app
		s.assignSerialLocked(pid)
		ids = append(ids, pid)
		if err := app.Start(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.bumpVersionLocked()
	return ids, firstErr
}

// StartAtID starts a fresh app at a specific pm_id (resurrect: dump-driven
// ids are stable across daemon restarts, compat.md §3.2). A spawn failure
// still registers the app (parked errored).
func (s *Supervisor) StartAtID(cfg config.App, id int) error {
	return s.StartReplacementAt(cfg, id, 0)
}

// StartReplacementAt is StartAtID with a seeded restart_time (cluster
// reload: the replacement counts as prev+1, PM2 softReload parity).
func (s *Supervisor) StartReplacementAt(cfg config.App, id, prevRestarts int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.apps[id]; taken {
		return fmt.Errorf("supervisor: pm_id %d already registered", id)
	}
	app, err := machine.New(cfg, s.launcher, machine.Options{
		ID:                 id,
		InitialRestarts:    prevRestarts,
		ClusterPreloadPath: s.clusterPreloadPath(),
	})
	if err != nil {
		return err
	}
	s.apps[id] = app
	s.assignSerialLocked(id)
	s.bumpVersionLocked()
	return app.Start()
}

// RegisterAt registers an ALREADY-RUNNING app (adoption) at a specific
// pm_id — dump-driven ids must survive update/resurrect (§3.2). The
// machine actor starts in the adopted-online state; no spawn happens.
func (s *Supervisor) RegisterAt(cfg config.App, id int, h *proc.Handle, startedAt time.Time, restarts, reloads int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.apps[id]; taken {
		return fmt.Errorf("supervisor: pm_id %d already registered", id)
	}
	// The preload rides along like on every other registration path: the
	// adopted tree already runs with it, but the actor relaunches the app on
	// a crash or restart, and a cluster instance relaunched without the
	// preload binds without SO_REUSEPORT and crash-loops on EADDRINUSE
	// against its siblings.
	app, err := machine.Adopt(cfg, s.launcher, machine.Options{
		InitialRestarts:    restarts,
		InitialReloads:     reloads,
		ID:                 id,
		ClusterPreloadPath: s.clusterPreloadPath(),
	}, h, startedAt)
	if err != nil {
		return err
	}
	s.apps[id] = app
	s.assignSerialLocked(id)
	s.bumpVersionLocked()
	return nil
}

// Stop stops an app (identifier: numeric pm_id or name).
func (s *Supervisor) Stop(identifier string) error {
	return s.withApp(identifier, (*machine.App).Stop)
}

// Restart restarts an app (identifier: numeric pm_id or name).
func (s *Supervisor) Restart(identifier string) error {
	return s.withApp(identifier, (*machine.App).Restart)
}

// RestartWithEnv restarts an app after replacing its extra environment
// (restart --update-env: the CLI re-reads the current shell into env).
func (s *Supervisor) RestartWithEnv(identifier string, env map[string]string) error {
	return s.withApp(identifier, func(a *machine.App) error {
		if err := a.UpdateEnv(env); err != nil {
			return err
		}
		return a.Restart()
	})
}

// Delete stops an app, retires its actor, and frees its pm_id.
//
// The kill path (bounded by kill_timeout + grace) runs OUTSIDE the
// registry lock: the actor serializes commands per app on its own, and
// holding s.mu across it froze every List/Describe (`pm0 status`, the HTTP
// list, the ops loop) for the whole stop. The entry stays registered — and
// its pm_id reserved — until the actor has retired; it is then removed only
// if the slot still holds this incarnation.
func (s *Supervisor) Delete(identifier string) error {
	s.mu.Lock()
	app, err := s.resolveLocked(identifier)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	id := app.ID()
	// Kill path failure: the actor still exits (Delete always tears down),
	// so the entry is removed either way and the id is never leaked.
	derr := app.Delete()
	s.mu.Lock()
	if s.apps[id] == app {
		delete(s.apps, id)
		delete(s.serials, id)
		s.bumpVersionLocked()
	}
	s.mu.Unlock()
	if errors.Is(derr, machine.ErrRetired) {
		// A concurrent delete retired it first.
		return fmt.Errorf("%w: pm_id %d", ErrNotFound, id)
	}
	return derr
}

// maxIDLocked returns the highest pm_id in use, or -1 when the registry is
// empty. Reload-parked slots (negative keys) count as their original id so
// an in-flight reload's id is never handed out. Caller holds s.mu.
func (s *Supervisor) maxIDLocked() int {
	max := -1
	for key := range s.apps {
		id := key
		if key < 0 {
			id = -key - 1 // inverse of parkKey
		}
		if id > max {
			max = id
		}
	}
	return max
}

// Signal forwards sig to an app's tree (numeric pm_id or name).
func (s *Supervisor) Signal(identifier string, sig syscall.Signal) error {
	return s.withApp(identifier, func(a *machine.App) error { return a.Signal(sig) })
}

// List returns every registered app (config + runtime snapshot), ordered
// by pm_id. Negative keys are reload-parked incarnations — hidden.
func (s *Supervisor) List() []AppView {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]int, 0, len(s.apps))
	for id := range s.apps {
		if id < 0 {
			continue // reload-parked old incarnation
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	out := make([]AppView, 0, len(ids))
	for _, id := range ids {
		app := s.apps[id]
		out = append(out, AppView{ID: id, Serial: s.serials[id], Marker: app.Attrib(), Config: app.Config(), Runtime: app.Snapshot()})
	}
	return out
}

// CommittedList prevents a concurrent save from persisting a partially staged reload.
func (s *Supervisor) CommittedList() []AppView {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	return s.List()
}

// Describe resolves one app's view (numeric pm_id or name).
func (s *Supervisor) Describe(identifier string) (AppView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, err := s.resolveLocked(identifier)
	if err != nil {
		return AppView{}, false
	}
	id0 := app.ID()
	return AppView{ID: id0, Serial: s.serials[id0], Marker: app.Attrib(), Config: app.Config(), Runtime: app.Snapshot()}, true
}

// TreePids lists the live pids of app id's tree (monit, diagnostics).
// nil when the id is unknown or the app is not running.
func (s *Supervisor) TreePids(id int) []int {
	s.mu.Lock()
	app := s.apps[id]
	s.mu.Unlock()
	if app == nil {
		return nil
	}
	return app.TreePids()
}

// withApp resolves identifier under the registry lock, then runs op
// WITHOUT it. Ops (stop/restart/signal) go through the app's mailbox
// actor, which serializes them per app; holding s.mu across a kill path
// (kill_timeout + grace) used to stall every List/Describe and every
// command for unrelated apps. An app retired concurrently (deleted between
// resolve and op) reports not-found.
func (s *Supervisor) withApp(identifier string, op func(*machine.App) error) error {
	s.mu.Lock()
	app, err := s.resolveLocked(identifier)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := op(app); err != nil {
		if errors.Is(err, machine.ErrRetired) {
			return fmt.Errorf("%w: %q", ErrNotFound, identifier)
		}
		return err
	}
	return nil
}

// resolveLocked maps an identifier to an app: a numeric string matches a
// pm_id; anything else matches an app name (lowest id wins — pm2 takes the
// first match). Caller holds s.mu.
func (s *Supervisor) resolveLocked(identifier string) (*machine.App, error) {
	if id, err := strconv.Atoi(identifier); err == nil {
		if id < 0 {
			return nil, fmt.Errorf("%w: pm_id %d", ErrNotFound, id)
		}
		app, ok := s.apps[id]
		if !ok {
			return nil, fmt.Errorf("%w: pm_id %d", ErrNotFound, id)
		}
		return app, nil
	}
	var best *machine.App
	for _, app := range s.apps {
		if app.Name() == identifier && (best == nil || app.ID() < best.ID()) {
			best = app
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, identifier)
	}
	return best, nil
}

// cluster reload ---------------------------------------------------------

// ReloadIDs rolls the given apps one pm_id at a time (PM2 reload, God/
// Reload.js): per app, park the old incarnation, start a replacement AT THE
// SAME pm_id, wait until it is stable AND listening (see missingListeners), then
// retire the old through the normal kill path — kill_signal, or the
// 'shutdown' message for a shutdown_with_message app, within one
// kill_timeout. With cluster mode the old and new instances serve
// concurrently through the shared reuseport pool, so the roll drops no
// connections. A replacement that dies, or is not up within listen_timeout,
// is removed and the old incarnation is RESTORED (PM2 unparkOldWorker) — a
// failed reload never leaves the app down. Errors are per-instance: the
// roll continues with the remaining ids and the first error is returned.
//
// The roll is deliberately sequential (one instance at a time): overlapping
// withdrawals is how a roll turns into an outage when the replacement is
// bad. Per-instance cost is the gate (min_uptime, or the app's time to
// listen when that is longer) plus the retire (at most kill_timeout), both
// logged per phase (see reloadTrace).
func (s *Supervisor) ReloadIDs(ids []int) ([]int, error) {
	return s.ReloadWithConfigs(ids, nil)
}

// ReloadConfig binds new settings to the incarnation selected by the caller.
type ReloadConfig struct {
	Serial uint64
	Config config.App
}

type stagedReload struct {
	readyPID         int
	id               int
	old, replacement *machine.App
	exclusive        bool
}

// ReloadWithConfigs keeps old workers parked until the whole file passes.
// Plain selector reloads retain their independent per-instance semantics.
func (s *Supervisor) ReloadWithConfigs(ids []int, updates map[int]ReloadConfig) ([]int, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	affected := make([]int, 0, len(ids))
	var firstErr error
	var staged []stagedReload
	for _, id := range ids {
		if err := s.reloadOne(id, updates[id], &staged); err != nil {
			if len(updates) > 0 {
				return nil, errors.Join(fmt.Errorf("reload pm_id %d: %w", id, err), s.undoStaged(staged))
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("reload pm_id %d: %w", id, err)
			}
			continue
		}
		affected = append(affected, id)
	}
	// Check every replacement again before retiring any original.
	for _, r := range staged {
		s.mu.Lock()
		current := s.apps[r.id]
		s.mu.Unlock()
		snap := r.replacement.Snapshot()
		if current != r.replacement || snap.Status != machine.StatusOnline || snap.Pid != r.readyPID {
			return nil, errors.Join(fmt.Errorf("replacement pm_id %d changed before commit", r.id), s.undoStaged(staged))
		}
	}
	for _, r := range staged {
		firstErr = errors.Join(firstErr, s.retireParked(r.id, r.old))
	}
	return affected, firstErr
}

func (s *Supervisor) undoStaged(staged []stagedReload) error {
	var err error
	for i := len(staged) - 1; i >= 0; i-- {
		r := staged[i]
		err = errors.Join(err, s.rollbackReload(r.id, r.old, r.replacement, r.exclusive))
	}
	return err
}

// parkKey is the registry slot of a reload-parked old incarnation
// (negative, hidden from List/resolve — PM2 parks at the "_old_<id>" key).
func parkKey(id int) int { return -id - 1 }

func (s *Supervisor) reloadOne(id int, update ReloadConfig, staged *[]stagedReload) (err error) {
	opStart := time.Now()
	var replStart, retireStart time.Time
	inPlace := false
	// Per-phase timing goes to the daemon log: the roll is a deploy-time
	// event (never a hot path), and a slow reload is otherwise opaque
	// (only the CLI's total is visible). gate = replacement stability,
	// retire = ONE shared kill_timeout budget for the old incarnation.
	defer func() {
		if inPlace {
			fmt.Printf("pm0 daemon: reload pm_id %d restarted in place in %s err=%v\n",
				id, time.Since(opStart).Round(time.Millisecond), err)
			return
		}
		base := replStart
		if base.IsZero() {
			base = opStart
		}
		if retireStart.IsZero() {
			reloadTrace(id, "aborted", base, err)
			return
		}
		reloadTrace(id, "rolled", replStart, err, retireStart)
	}()

	s.mu.Lock()
	old := s.apps[id]
	s.mu.Unlock()
	if old == nil {
		return ErrNotFound
	}

	// Overlap is only possible when the replacement can bind the old
	// incarnation's ports while the old still holds them (SO_REUSEPORT:
	// cluster preload, or an app that opts in). A plain fork-mode server
	// would crash-loop on EADDRINUSE until listen_timeout and the reload
	// would always roll back. Those apps get PM2's fork-mode reload
	// semantics instead: an in-place restart at the same pm_id.
	oldListeners := proc.TreeListeners(old.TreePids())
	if held := proc.Unshareable(oldListeners); len(held) > 0 {
		inPlace = true
		fmt.Printf("pm0 daemon: reload pm_id %d: %s held without SO_REUSEPORT, restarting in place\n",
			id, listenerList(held))
	}

	s.mu.Lock()
	if s.apps[id] != old || (update.Serial != 0 && s.serials[id] != update.Serial) {
		s.mu.Unlock()
		return ErrNotFound
	}
	cfg := old.Config()
	if update.Serial != 0 {
		cfg = update.Config
	}
	prev := old.Snapshot()
	// Construct before parking, and publish the replacement atomically with
	// the park. No concurrent start can claim the temporarily empty slot.
	replacement, buildErr := machine.New(cfg, s.launcher, machine.Options{
		ID:                 id,
		InitialRestarts:    prev.RestartTime + 1,
		InitialReloads:     prev.Reloads + 1,
		ClusterPreloadPath: s.clusterPreloadPath(),
	})
	if buildErr != nil {
		s.mu.Unlock()
		return fmt.Errorf("build replacement: %w", buildErr)
	}
	if inPlace {
		s.mu.Unlock()
		if err := old.Stop(); err != nil {
			return errors.Join(err, replacement.Delete())
		}
		s.mu.Lock()
		if s.apps[id] != old {
			s.mu.Unlock()
			return errors.Join(ErrNotFound, replacement.Delete())
		}
	}
	s.apps[parkKey(id)] = old
	s.serials[parkKey(id)] = s.serials[id]
	s.apps[id] = replacement
	s.assignSerialLocked(id)
	s.bumpVersionLocked()
	replStart = time.Now()
	startErr := replacement.Start()
	s.mu.Unlock()

	// Replacement at the same pm_id (PM2 reuses the id; the old worker
	// rides the _old_ slot until it is retired).
	if startErr != nil {
		return errors.Join(fmt.Errorf("start replacement: %w", startErr), s.rollbackReload(id, old, replacement, inPlace))
	}

	// Gate: the replacement must be stable and serving before the old
	// incarnation is withdrawn (see missingListeners).
	minUptime := cfg.MinUptime
	if minUptime <= 0 {
		minUptime = config.DefaultMinUptime
	}
	deadline := cfg.ListenTimeout
	if deadline <= 0 {
		deadline = config.DefaultListenTimeout
	}
	start := time.Now()
	var nextScan time.Time
	var listeningPID int
	for {
		time.Sleep(50 * time.Millisecond)
		s.mu.Lock()
		app := s.apps[id]
		s.mu.Unlock()
		if app != replacement {
			// A user deleted/replaced the slot during the roll. Honor that
			// mutation and retire the parked worker instead of resurrecting it.
			return errors.Join(fmt.Errorf("replacement changed mid-roll"), s.retireParked(id, old))
		}
		timedOut := time.Since(start) > deadline
		snap := app.Snapshot()
		switch snap.Status {
		case machine.StatusOnline:
			// listen_timeout bounds binding, while min_uptime independently
			// requires the same healthy process to stay up long enough.
			stable := time.Since(time.UnixMilli(snap.PmUptimeMs)) >= minUptime
			if !stable && time.Since(start)-minUptime > deadline {
				return errors.Join(fmt.Errorf("replacement failed to stabilize"), s.rollbackReload(id, old, replacement, inPlace))
			}
			if !stable && (!timedOut || (listeningPID == snap.Pid && snap.Pid != 0)) {
				continue
			}
			if time.Now().Before(nextScan) && !timedOut {
				continue
			}
			// A listener scan reads the host's whole TCP table, which costs
			// tens of milliseconds on a host with tens of thousands of
			// connections. Pace the scans so that waiting on a slow boot
			// takes about a tenth of a core at most.
			var replListeners []proc.ListenSocket
			if len(oldListeners) > 0 {
				scanStart := time.Now()
				replListeners = proc.TreeListeners(app.TreePids())
				nextScan = time.Now().Add(9 * time.Since(scanStart))
			}
			missing := missingListeners(oldListeners, replListeners)
			if len(missing) == 0 {
				if !stable {
					listeningPID = snap.Pid
					continue
				}
				retireStart = time.Now()
				if update.Serial != 0 {
					*staged = append(*staged, stagedReload{id: id, old: old, replacement: replacement, exclusive: inPlace, readyPID: snap.Pid})
					return nil
				}
				return s.retireParked(id, old)
			}
			if timedOut {
				return errors.Join(
					fmt.Errorf("replacement not listening on %s within listen_timeout (%s); raise listen_timeout if the app needs longer to boot",
						strings.Join(missing, ", "), deadline),
					s.rollbackReload(id, old, replacement, inPlace))
			}
		case machine.StatusErrored, machine.StatusStopped:
			// The replacement died and its policy parked it: restore the
			// old worker, restarting it if the port was exclusive.
			return errors.Join(fmt.Errorf("replacement exited (%s)", snap.Status), s.rollbackReload(id, old, replacement, inPlace))
		}
		if timedOut {
			return errors.Join(fmt.Errorf("replacement not stable within listen_timeout"), s.rollbackReload(id, old, replacement, inPlace))
		}
	}
}

// missingListeners lists the old TCP addresses still missing from the
// replacement. Extra listeners cannot substitute for a missing service.
func missingListeners(old, repl []proc.ListenSocket) []string {
	var missing []string
	held := make(map[string]bool, len(repl))
	for _, l := range repl {
		held[l.String()] = true
	}
	want := make(map[string]bool, len(old))
	for _, l := range old {
		addr := l.String()
		if want[addr] {
			continue
		}
		want[addr] = true
		if !held[addr] {
			missing = append(missing, addr)
		}
	}
	return missing
}

func listenerList(ls []proc.ListenSocket) string {
	parts := make([]string, len(ls))
	for i, l := range ls {
		parts[i] = l.String()
	}
	return strings.Join(parts, ", ")
}

// reloadTrace writes one per-instance reload timing line to the daemon log:
// gate = replacement spawn until it was allowed to take over, retire = the
// kill_timeout budget spent stopping the old incarnation. Completed rolls
// always log; aborted rolls are opt-in (PM0_RELOAD_TRACE=1 on the daemon)
// because their error is already surfaced to the caller.
func reloadTrace(id int, phase string, base time.Time, err error, retireStart ...time.Time) {
	if len(retireStart) == 0 {
		if os.Getenv("PM0_RELOAD_TRACE") != "1" {
			return
		}
		fmt.Printf("pm0 daemon: reload pm_id %d %s after %s: %v\n",
			id, phase, time.Since(base).Round(time.Millisecond), err)
		return
	}
	fmt.Printf("pm0 daemon: reload pm_id %d %s: gate=%s retire=%s err=%v\n",
		id, phase, retireStart[0].Sub(base).Round(time.Millisecond),
		time.Since(retireStart[0]).Round(time.Millisecond), err)
}

// retireParked stops the parked old incarnation through the normal kill
// path (one kill_timeout budget), then removes its registry slot.
func (s *Supervisor) retireParked(id int, old *machine.App) error {
	err := old.Delete()
	s.mu.Lock()
	delete(s.apps, parkKey(id))
	delete(s.serials, parkKey(id))
	s.bumpVersionLocked()
	s.mu.Unlock()
	return err
}

// rollbackReload deletes only this roll's replacement and restores the old
// incarnation and registration serial under the same lock. If a user already
// changed the slot, leave its successor alone and retire the parked worker.
// The slot swap is atomic under s.mu; the replacement's kill path runs after
// the lock is released. An exclusive listener must then be started again.
func (s *Supervisor) rollbackReload(id int, old, replacement *machine.App, restartOld bool) error {
	s.mu.Lock()
	if s.apps[id] != replacement {
		s.mu.Unlock()
		return s.retireParked(id, old)
	}
	s.apps[id] = old
	s.serials[id] = s.serials[parkKey(id)]
	delete(s.apps, parkKey(id))
	delete(s.serials, parkKey(id))
	s.bumpVersionLocked()
	s.mu.Unlock()
	err := replacement.Delete()
	if restartOld {
		err = errors.Join(err, old.Start())
	}
	return err
}
