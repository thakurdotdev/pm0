//go:build linux

package supervisor

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/pm0/pm0/internal/config"
	"github.com/pm0/pm0/internal/machine"
	"github.com/pm0/pm0/test/harness"
)

func TestReloadSpawnFailureRestoresOldWorker(t *testing.T) {
	s := newSupervisor(t)
	path := filepath.Join(t.TempDir(), "sleep")
	if err := os.Symlink("/bin/sleep", path); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultFor(harness.UniqueName("rollback"), path)
	cfg.Args = []string{"60"}
	id, err := s.StartApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := s.Describe(strconv.Itoa(id))
	old := s.apps[id]
	// Clean up even if a regression loses the old worker from the registry.
	t.Cleanup(func() {
		select {
		case <-old.Done():
		default:
			_ = old.Delete()
		}
	})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if affected, err := s.ReloadIDs([]int{id}); err == nil || len(affected) != 0 {
		t.Fatalf("reload = %v, %v; expected spawn failure", affected, err)
	}
	after, ok := s.Describe(strconv.Itoa(id))
	if !ok || after.Runtime.Status != machine.StatusOnline || after.Runtime.Pid != before.Runtime.Pid || after.Serial != before.Serial {
		t.Fatalf("failed reload lost original incarnation: before=%+v after=%+v", before, after)
	}
	if _, parked := s.apps[parkKey(id)]; parked {
		t.Fatal("rollback left a parked slot")
	}
	if err := s.Delete(strconv.Itoa(id)); err != nil {
		t.Fatal(err)
	}
	harness.WaitGone(t, before.Runtime.Pid, 3*time.Second, "original worker after delete")
}

func TestDeleteDuringReloadDoesNotRestoreOldWorker(t *testing.T) {
	s := newSupervisor(t)
	cfg := harness.SleepConfig(harness.UniqueName("delete-roll"))
	cfg.MinUptime = time.Minute
	cfg.ListenTimeout = 2 * time.Minute
	id, err := s.StartApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := s.Describe(strconv.Itoa(id))
	done := make(chan error, 1)
	go func() {
		_, err := s.ReloadIDs([]int{id})
		done <- err
	}()
	harness.WaitFor(t, 5*time.Second, "replacement registration", func() bool {
		view, ok := s.Describe(strconv.Itoa(id))
		return ok && view.Serial != before.Serial
	})
	if err := s.Delete(strconv.Itoa(id)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("reload succeeded after replacement deletion")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not finish after deletion")
	}
	if len(s.List()) != 0 {
		t.Fatal("reload resurrected a deleted app")
	}
	harness.WaitGone(t, before.Runtime.Pid, 3*time.Second, "parked worker after delete")
}

// A worker that restarts after passing its gate no longer has a validated
// process, even if its actor reports online again when the batch commits.
func TestBatchRollsBackWhenEarlierWorkerRestarts(t *testing.T) {
	s := newSupervisor(t)
	ids, err := s.StartApps([]config.App{
		harness.SleepConfig(harness.UniqueName("first")),
		harness.SleepConfig(harness.UniqueName("second")),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := s.List()
	updates := make(map[int]ReloadConfig)
	for i, v := range before {
		cfg := v.Config
		cfg.MinUptime = []time.Duration{100 * time.Millisecond, time.Second}[i]
		updates[v.ID] = ReloadConfig{Serial: v.Serial, Config: cfg}
	}
	done := make(chan error, 1)
	go func() { _, err := s.ReloadWithConfigs(ids, updates); done <- err }()
	harness.WaitFor(t, 5*time.Second, "second worker staging", func() bool {
		v, ok := s.Describe(strconv.Itoa(ids[1]))
		return ok && v.Serial != before[1].Serial
	})
	if err := s.Restart(strconv.Itoa(ids[0])); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("committed a replacement that restarted after readiness")
	}
	for i, v := range s.List() {
		if v.Runtime.Pid != before[i].Runtime.Pid {
			t.Errorf("pm_id %d lost its original worker", v.ID)
		}
	}
}
