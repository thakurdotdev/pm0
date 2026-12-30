//go:build linux

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pm0/pm0/internal/selfupdate"
	"github.com/pm0/pm0/internal/store"
)

// Only an interactive list request can schedule a check. Cache failures
// too, so a disconnected host never retries on every command.
type releaseCache struct {
	mu      sync.Mutex
	checked time.Time
	tag     string
}

func (c *releaseCache) latest() string {
	if os.Getenv("PM0_NO_UPDATE_NOTIFIER") == "1" || os.Getenv("CI") != "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	path := filepath.Join(store.Home(), "latest-version")
	if c.checked.IsZero() {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() < 128 {
			if data, err := os.ReadFile(path); err == nil {
				c.checked = st.ModTime()
				c.tag = string(data)
			}
		}
	}
	if age := time.Since(c.checked); age >= 0 && age < 24*time.Hour {
		return c.tag
	}
	c.checked = time.Now()
	c.tag = ""
	src := selfupdate.NewSource()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tag, _ := src.LatestTag(ctx)
		if f, err := os.CreateTemp(filepath.Dir(path), ".latest-*"); err == nil {
			defer os.Remove(f.Name())
			_, err = f.WriteString(tag)
			if f.Close() == nil && err == nil {
				_ = os.Rename(f.Name(), path)
			}
		}
		c.mu.Lock()
		c.tag = tag
		c.mu.Unlock()
	}()
	return ""
}
