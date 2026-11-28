//go:build linux

package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// With the reaper parked in a blocking wait4(-1) (a long-lived child
// exists), exec.Cmd.Wait loses exits to it; RunCommand must not. A
// healthy probe reported as failed would restart a healthy app.
func TestRunCommandCoexistsWithReaper(t *testing.T) {
	if err := StartReaper(); err != nil {
		t.Fatalf("StartReaper: %v", err)
	}
	bg := exec.Command("sleep", "30")
	if err := bg.Start(); err != nil {
		t.Fatal(err)
	}
	ch := Register(bg.Process.Pid)
	t.Cleanup(func() { _ = bg.Process.Kill(); <-ch })

	for i := 0; i < 200; i++ {
		if _, err := RunCommand(context.Background(), exec.Command("/bin/sh", "-c", "exit 0"), false); err != nil {
			t.Fatalf("run %d: healthy command reported %v", i, err)
		}
	}
	_, err := RunCommand(context.Background(), exec.Command("/bin/sh", "-c", "exit 3"), false)
	if err == nil || err.Error() != "exit status 3" {
		t.Fatalf("exit 3: got %v", err)
	}
	out, err := RunCommand(context.Background(), exec.Command("/bin/sh", "-c", "echo v1.2.3"), true)
	if err != nil || strings.TrimSpace(string(out)) != "v1.2.3" {
		t.Fatalf("capture: out=%q err=%v", out, err)
	}
}

// A timed-out probe must take its whole process group down: killing only
// `sh` left the hung grandchild running after every timeout.
func TestRunCommandTimeoutKillsGroup(t *testing.T) {
	if err := StartReaper(); err != nil {
		t.Fatalf("StartReaper: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	_, err := RunCommand(ctx, exec.Command("/bin/sh", "-c", "sleep 30 & echo $! > "+pidFile+"; wait"), true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("RunCommand returned after %s (stdout drain pinned by grandchild?)", d)
	}
	b, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("grandchild pid: %v", rerr)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(3 * time.Second)
	for {
		// Gone, or a zombie awaiting the reaper: either way it is dead.
		st, serr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if serr != nil || strings.Contains(string(st), ") Z ") {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("grandchild %d survived the probe timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
