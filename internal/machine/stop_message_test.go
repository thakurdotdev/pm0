//go:build linux

package machine

import (
	"errors"
	"testing"
	"time"

	"github.com/pm0/pm0/test/harness"
)

// TestStopSignalsByDefault: without shutdown_with_message every stop is
// the kill signal, cluster workers included (PM2 God.killProcess). pm0 used
// to send cluster workers only the 'shutdown' IPC frame on reload and wait
// the whole kill_timeout for an answer, so an app that drains on SIGINT got
// SIGKILL with no notice. With a 5s kill_timeout that handoff alone took
// 5s; fakechild (exits on SIGINT) must be gone in milliseconds.
func TestStopSignalsByDefault(t *testing.T) {
	l := harness.NewLauncher(t)
	for _, mode := range []string{"fork", "cluster"} {
		t.Run(mode, func(t *testing.T) {
			cfg := harness.SleepConfig(harness.UniqueName("sig-" + mode))
			cfg.ExecMode = mode
			cfg.KillTimeout = 5 * time.Second
			// A child that would answer the frame with a telltale exit
			// code: the frame must not be what stops it.
			cfg.Args = []string{"--shutdown-msg-exit", "42"}
			cfg, barrier := harness.WithSignalBarrier(cfg)

			a, err := New(cfg, l, Options{ID: 0})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { retireActor(a) })
			if err := a.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			harness.WaitBarrier(t, barrier, 5*time.Second)

			start := time.Now()
			if err := a.Stop(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
				t.Fatalf("stop took %s; the kill signal was not sent up front", elapsed)
			}
			if code := a.Snapshot().ExitCode; code == nil || *code != 0 {
				t.Fatalf("exit code = %v, want 0 (SIGINT handler); 42 means the 'shutdown' frame was sent", fmtCode(code))
			}
		})
	}
}

// TestShutdownWithMessageStopsOnMessage: with shutdown_with_message the
// 'shutdown' frame replaces the signal, and an app that acts on it is gone
// as soon as it exits — the kill_timeout is a ceiling, not a wait.
func TestShutdownWithMessageStopsOnMessage(t *testing.T) {
	l := harness.NewLauncher(t)
	cfg := harness.SleepConfig(harness.UniqueName("msg-exit"))
	cfg.ShutdownWithMessage = true
	cfg.KillTimeout = 5 * time.Second
	cfg.Args = []string{"--shutdown-msg-exit", "42"}
	cfg, barrier := harness.WithSignalBarrier(cfg)

	a, err := New(cfg, l, Options{ID: 0})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { retireActor(a) })
	if err := a.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	harness.WaitBarrier(t, barrier, 5*time.Second)

	start := time.Now()
	if err := a.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("stop took %s; the app's exit on 'shutdown' was not noticed", elapsed)
	}
	// 42 is the frame's doing; a SIGINT would have made it 0.
	if code := a.Snapshot().ExitCode; code == nil || *code != 42 {
		t.Fatalf("exit code = %v, want 42 (stopped by the 'shutdown' frame)", fmtCode(code))
	}
}

// TestShutdownWithMessageOwnsTheBudget: an app that ignores the frame keeps
// the whole kill_timeout — no signal cuts the drain short — and is then
// force-killed inside that one budget, not a second one.
func TestShutdownWithMessageOwnsTheBudget(t *testing.T) {
	l := harness.NewLauncher(t)
	cfg := harness.SleepConfig(harness.UniqueName("msg-budget"))
	cfg.ShutdownWithMessage = true
	cfg.KillTimeout = 400 * time.Millisecond
	cfg, barrier := harness.WithSignalBarrier(cfg)

	a, err := New(cfg, l, Options{ID: 0})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { retireActor(a) })
	if err := a.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	harness.WaitBarrier(t, barrier, 5*time.Second)

	start := time.Now()
	if err := a.Delete(); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	elapsed := time.Since(start)
	// fakechild exits at once on SIGINT: returning early means a signal
	// was sent while the message still owned the budget.
	if elapsed < 350*time.Millisecond {
		t.Fatalf("delete returned in %s; the drain window was cut short", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("delete took %s; not bounded by one kill_timeout", elapsed)
	}
}

func fmtCode(code *int) any {
	if code == nil {
		return "nil"
	}
	return *code
}

// retireActor tears an actor down if it is still running (Delete blocks on
// a retired actor's mailbox, so guard on Done).
func retireActor(a *App) {
	select {
	case <-a.Done():
	default:
		_ = a.Delete()
	}
}

// TestCommandsAfterDeleteDoNotHang: Done() is closed by the time Delete
// returns, and any later command on the retired actor fails fast with
// ErrRetired. Before, the actor replied first and closed done after, so a
// cleanup that checked Done() in that gap re-sent Delete into a mailbox
// nobody read and hung the test binary until the go test timeout.
func TestCommandsAfterDeleteDoNotHang(t *testing.T) {
	l := harness.NewLauncher(t)
	a, err := New(harness.SleepConfig(harness.UniqueName("retired")), l, Options{ID: 0})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("Done() not closed when Delete returned")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := a.Delete(); !errors.Is(err, ErrRetired) {
			t.Errorf("second Delete = %v, want ErrRetired", err)
		}
		if err := a.Stop(); !errors.Is(err, ErrRetired) {
			t.Errorf("Stop after delete = %v, want ErrRetired", err)
		}
		if pids := a.TreePids(); pids != nil {
			t.Errorf("TreePids after delete = %v", pids)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("command on a retired actor blocked")
	}
}
