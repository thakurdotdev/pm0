//go:build linux

package main

import (
	"strings"
	"testing"
)

func TestUpdateNotice(t *testing.T) {
	for _, tag := range []string{"", "v0.1.9", "v0.1.8", "v0.1.10\nunsafe"} {
		if updateNotice("0.1.9", tag, "", false) != "" {
			t.Errorf("unexpected notice for %q", tag)
		}
	}
	for exe, want := range map[string]string{"/usr/bin/pm0": "pm0 upgrade", "/opt/node_modules/pm0/bin/pm0": "npm install -g pm0@latest"} {
		notice := updateNotice("v0.1.9", "v0.1.11", exe, false)
		if !strings.Contains(notice, "0.1.9 → 0.1.11") || !strings.Contains(notice, want) || strings.Contains(notice, "\033") {
			t.Errorf("bad notice: %q", notice)
		}
	}
}
