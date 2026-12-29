//go:build linux

package supervisor

import (
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pm0/pm0/internal/config"
	"github.com/pm0/pm0/internal/machine"
	"github.com/pm0/pm0/internal/proc"
	"github.com/pm0/pm0/test/harness"
)

// slowListener is a reuseport app that is online at once but binds addr
// only bootMs after it starts — any server with real boot work.
func slowListener(name, addr string, bootMs int) config.App {
	cfg := harness.SleepConfig(harness.UniqueName(name))
	cfg.Args = []string{"--listen", addr, "--reuseport", "--listen-after", strconv.Itoa(bootMs)}
	return cfg
}

func dialOK(addr string) bool {
	c, err := net.DialTimeout("tcp4", addr, time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// The old incarnation must keep the port until the replacement holds it. The
// gate used to be "online for min_uptime", and the machine is online at
// spawn: an app that boots slower than min_uptime lost its listener for the
// rest of its boot.
func TestReloadWaitsForReplacementListening(t *testing.T) {
	s := newSupervisor(t)
	addr := freePort(t)
	cfg := slowListener("reload-slowboot", addr, 1200)
	cfg.MinUptime = 200 * time.Millisecond
	cfg.ListenTimeout = 10 * time.Second
	id, err := s.StartApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	harness.WaitFor(t, 10*time.Second, "app listening", func() bool { return dialOK(addr) })
	before, _ := s.Describe(strconv.Itoa(id))

	// Dial through the whole roll: a refused connection is an empty port.
	var refused atomic.Int32
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if !dialOK(addr) {
				refused.Add(1)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	start := time.Now()
	affected, err := s.ReloadIDs([]int{id})
	elapsed := time.Since(start)
	// The gap opens when the old incarnation goes, which is the moment the
	// roll returns: keep dialing past it.
	time.Sleep(300 * time.Millisecond)
	close(stop)
	<-done
	if err != nil || len(affected) != 1 {
		t.Fatalf("reload = %v, %v", affected, err)
	}
	if n := refused.Load(); n != 0 {
		t.Fatalf("%d connections refused during the roll: the old incarnation was retired before the replacement listened", n)
	}
	if elapsed < time.Second {
		t.Fatalf("reload finished in %s, before the replacement could have bound (1.2s boot)", elapsed)
	}
	assertReloaded(t, s, id, before, addr)
}

// A replacement that is not listening by listen_timeout is rolled back, with
// an error that names the address and the knob.
func TestReloadRollsBackWhenReplacementNeverListens(t *testing.T) {
	s := newSupervisor(t)
	addr := freePort(t)
	cfg := slowListener("reload-noboot", addr, 1500)
	cfg.MinUptime = 100 * time.Millisecond
	cfg.ListenTimeout = 500 * time.Millisecond
	id, err := s.StartApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	harness.WaitFor(t, 10*time.Second, "app listening", func() bool { return dialOK(addr) })
	before, _ := s.Describe(strconv.Itoa(id))

	affected, err := s.ReloadIDs([]int{id})
	if err == nil || len(affected) != 0 {
		t.Fatalf("reload = %v, %v; want a rollback", affected, err)
	}
	if msg := err.Error(); !strings.Contains(msg, "not listening on "+addr) || !strings.Contains(msg, "listen_timeout") {
		t.Fatalf("rollback error does not name the address and the knob: %v", err)
	}
	after, ok := s.Describe(strconv.Itoa(id))
	if !ok || after.Runtime.Status != machine.StatusOnline || after.Runtime.Pid != before.Runtime.Pid {
		t.Fatalf("old incarnation not restored: before=%+v after=%+v", before.Runtime, after.Runtime)
	}
	if _, parked := s.apps[parkKey(id)]; parked {
		t.Fatal("rollback left a parked slot")
	}
	if !dialOK(addr) {
		t.Fatal("restored incarnation is not serving")
	}
}

func TestReloadGate(t *testing.T) {
	sock := func(addrs ...string) []proc.ListenSocket {
		var out []proc.ListenSocket
		for _, a := range addrs {
			host, port, err := net.SplitHostPort(a)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := strconv.Atoi(port)
			out = append(out, proc.ListenSocket{IP: net.ParseIP(host), Port: p})
		}
		return out
	}
	const web, admin = "127.0.0.1:3000", "127.0.0.1:3001"
	cases := []struct {
		name      string
		old, repl []proc.ListenSocket
		timedOut  bool
		ready     bool
		missing   string
	}{
		{name: "old never listened", repl: nil, ready: true},
		{name: "not bound yet", old: sock(web), ready: false, missing: web},
		{name: "bound", old: sock(web), repl: sock(web), ready: true},
		{name: "one of two bound", old: sock(web, admin), repl: sock(web), ready: false, missing: admin},
		{name: "both bound", old: sock(web, admin), repl: sock(admin, web), ready: true},
		{name: "extra listener", old: sock(web), repl: sock(web, admin), ready: true},
		{name: "port moved", old: sock("127.0.0.1:41000"), repl: sock("127.0.0.1:42000"), ready: true},
		{name: "old holds duplicates", old: sock(web, web), repl: sock(web), ready: true},
		{name: "deadline, partly bound", old: sock(web, admin), repl: sock(web), timedOut: true, ready: true, missing: admin},
		{name: "deadline, nothing bound", old: sock(web), timedOut: true, ready: false, missing: web},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ready, missing := reloadGate(tc.old, tc.repl, tc.timedOut)
			if ready != tc.ready || strings.Join(missing, ",") != tc.missing {
				t.Fatalf("reloadGate = %v, %v; want %v, [%s]", ready, missing, tc.ready, tc.missing)
			}
		})
	}
}
