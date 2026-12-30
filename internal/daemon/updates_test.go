//go:build linux

package daemon

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestReleaseCache(t *testing.T) {
	t.Setenv("PM0_HOME", t.TempDir())
	t.Setenv("CI", "")
	var calls atomic.Int32
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-unblock
		http.Redirect(w, r, "/releases/tag/v0.1.11", http.StatusFound)
	}))
	defer server.Close()
	t.Setenv("PM0_REPO", server.URL)
	var c releaseCache
	t.Setenv("PM0_NO_UPDATE_NOTIFIER", "1")
	if c.latest() != "" || !c.checked.IsZero() {
		t.Fatal("disabled notifier ran")
	}
	t.Setenv("PM0_NO_UPDATE_NOTIFIER", "")
	for range 5 {
		if c.latest() != "" {
			t.Error("unexpected result during check")
		}
	}
	close(unblock)
	waitFor(t, 3*time.Second, "cached release", func() bool { return c.latest() == "v0.1.11" })
	var restarted releaseCache
	if restarted.latest() != "v0.1.11" || calls.Load() != 1 {
		t.Fatal("cache did not survive daemon restart")
	}
}
