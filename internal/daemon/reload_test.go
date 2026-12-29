//go:build linux

// Cluster reload, end-to-end against the real daemon with real node
// workers: the old worker keeps the port until its replacement listens, and
// it is retired the way the app asked to be stopped — the kill signal by
// default, the 'shutdown' message with shutdown_with_message.
package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/pm0/pm0/api/v1"
	"github.com/pm0/pm0/pkg/client"
)

func nodeApp(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write app: %v", err)
	}
	return p
}

// familyPids returns the pids of the named app's instances.
func familyPids(t *testing.T, c *client.Client, name string) []int {
	t.Helper()
	var pids []int
	for _, p := range jlistOf(t, c) {
		if p["name"] == name {
			pids = append(pids, int(p["pid"].(float64)))
		}
	}
	return pids
}

// A worker that takes longer than min_uptime to boot. Online-for-min_uptime
// used to be the whole gate, and the machine is online at spawn: the roll
// retired both old workers while both replacements were still booting, and
// the port refused connections until they came up. kill_timeout is short so
// that a slow retire cannot hide a gate that opened early.
func TestDaemonClusterReloadWaitsForListen(t *testing.T) {
	_, c := startServer(t)
	app := nodeApp(t, "slowboot.js", `const http = require('http');
const server = http.createServer((q, s) => s.end('served by ' + process.pid));
setTimeout(() => {
  server.listen(parseInt(process.env.TEST_PORT, 10), '127.0.0.1');
}, 1200);
process.on('SIGINT', () => server.close(() => process.exit(0)));
`)
	port := freePort(t)
	if _, err := c.Start([]*v1.ProcessSpec{{
		Name:            "web",
		Script:          app,
		ExecMode:        "cluster",
		Instances:       2,
		Autorestart:     true,
		MinUptimeMs:     200,
		KillTimeoutMs:   200,
		ListenTimeoutMs: 10000,
		Env:             map[string]string{"TEST_PORT": port},
		Cwd:             t.TempDir(),
	}}); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitCluster(t, c, "web", 2, 15*time.Second)
	waitServing(t, port, 15*time.Second)
	// Both instances up, not just the first to bind.
	time.Sleep(500 * time.Millisecond)

	refused := 0
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, isRefused, _ := probe(port); isRefused {
				refused++
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	_, err := c.Reload(&v1.Selector{Names: []string{"web"}})
	// The gap opens when the last old worker goes, which is the moment the
	// roll returns: keep probing past it.
	time.Sleep(300 * time.Millisecond)
	close(stop)
	<-done
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if refused != 0 {
		t.Fatalf("%d connections refused during the roll: a worker was retired before its replacement listened", refused)
	}
	waitCluster(t, c, "web", 2, 15*time.Second)
}

// drainApp serves, and records a graceful exit by writing a file named
// after its pid into DRAIN_DIR — from the SIGINT handler or from the
// 'shutdown' message handler, whichever the test installs. A worker that is
// SIGKILLed, or dies of a signal it does not handle, leaves no file.
func drainApp(t *testing.T, handler string) string {
	return nodeApp(t, "drain.js", `const http = require('http');
const fs = require('fs');
const path = require('path');
const server = http.createServer((q, s) => s.end('served by ' + process.pid));
server.listen(parseInt(process.env.TEST_PORT, 10), '127.0.0.1');
function drain() {
  server.close(() => {
    fs.writeFileSync(path.join(process.env.DRAIN_DIR, String(process.pid)), 'drained');
    process.exit(0);
  });
}
`+handler+"\n")
}

// reloadAndCountDrained starts a 2-instance cluster of app, reloads it, and
// reports how many of the ORIGINAL workers exited through drain().
func reloadAndCountDrained(t *testing.T, app string, withMessage bool) (drained, workers int) {
	t.Helper()
	_, c := startServer(t)
	port := freePort(t)
	dir := t.TempDir()
	if _, err := c.Start([]*v1.ProcessSpec{{
		Name:                "web",
		Script:              app,
		ExecMode:            "cluster",
		Instances:           2,
		Autorestart:         true,
		MinUptimeMs:         300,
		ShutdownWithMessage: withMessage,
		Env:                 map[string]string{"TEST_PORT": port, "DRAIN_DIR": dir},
		Cwd:                 t.TempDir(),
	}}); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitCluster(t, c, "web", 2, 15*time.Second)
	waitServing(t, port, 15*time.Second)
	// Handlers are installed at module load, before listen; give the second
	// instance the same head start as the first.
	time.Sleep(500 * time.Millisecond)
	old := familyPids(t, c, "web")

	if _, err := c.Reload(&v1.Selector{Names: []string{"web"}}); err != nil {
		t.Fatalf("reload: %v", err)
	}
	waitCluster(t, c, "web", 2, 15*time.Second)
	for _, pid := range old {
		if _, err := os.Stat(filepath.Join(dir, fmt.Sprint(pid))); err == nil {
			drained++
		}
	}
	return drained, len(old)
}

// The default contract, PM2's: the old worker gets kill_signal and the whole
// kill_timeout to drain. pm0 sent cluster workers only the 'shutdown'
// message, waited out the kill_timeout, and SIGKILLed a worker that had
// never been told to stop.
func TestDaemonClusterReloadDrainsOnSignal(t *testing.T) {
	app := drainApp(t, `process.on('SIGINT', drain);`)
	if drained, n := reloadAndCountDrained(t, app, false); drained != n {
		t.Fatalf("%d of %d old workers ran their SIGINT handler during reload", drained, n)
	}
}

// shutdown_with_message swaps the signal for the 'shutdown' message. This
// worker has no SIGINT handler, so a signal would kill it before it drains.
func TestDaemonClusterReloadShutdownWithMessage(t *testing.T) {
	app := drainApp(t, `process.on('message', (m) => { if (m === 'shutdown') drain(); });`)
	if drained, n := reloadAndCountDrained(t, app, true); drained != n {
		t.Fatalf("%d of %d old workers drained on the 'shutdown' message during reload", drained, n)
	}
}

// A healthy admin endpoint must not let a replacement take over when
// the public endpoint never comes up, even at the deadline.
func TestDaemonClusterReloadRollsBackPartialBind(t *testing.T) {
	_, c := startServer(t)
	app := nodeApp(t, "partial.js", `const http = require('http');
const fs = require('fs');
function serve(port) {
  http.createServer((q, s) => s.end('served by ' + process.pid))
    .listen(Number(port), '127.0.0.1');
}
serve(process.env.ADMIN);
if (!fs.existsSync('skip-web')) serve(process.env.WEB);
`)
	dir := t.TempDir()
	web, admin := freePort(t), freePort(t)
	for admin == web {
		admin = freePort(t)
	}
	if _, err := c.Start([]*v1.ProcessSpec{{
		Name: "partial", Script: app, Cwd: dir, ExecMode: "cluster", Instances: 1,
		MinUptimeMs: 100, ListenTimeoutMs: 1000,
		Env: map[string]string{"WEB": web, "ADMIN": admin},
	}}); err != nil {
		t.Fatal(err)
	}
	waitServing(t, web, 10*time.Second)
	waitServing(t, admin, 10*time.Second)
	before := familyPids(t, c, "partial")
	if len(before) != 1 {
		t.Fatalf("expected one worker, got %v", before)
	}
	if err := os.WriteFile(filepath.Join(dir, "skip-web"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := c.Reload(&v1.Selector{Names: []string{"partial"}})
	if err == nil || !strings.Contains(err.Error(), "not listening on 127.0.0.1:"+web) {
		t.Fatalf("expected rollback naming the missing web address, got %v", err)
	}
	if ok, _, body := probe(web); !ok || body != fmt.Sprintf("served by %d", before[0]) {
		t.Fatalf("original worker no longer serving web: %q", body)
	}
}
