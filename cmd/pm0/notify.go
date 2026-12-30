//go:build linux

package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/pm0/pm0/internal/selfupdate"
	"github.com/pm0/pm0/pkg/client"
)

func printProcessTable(c *client.Client) error {
	_, err := unix.IoctlGetTermios(int(os.Stdout.Fd()), unix.TCGETS)
	check := err == nil && os.Getenv("CI") == "" && os.Getenv("PM0_NO_UPDATE_NOTIFIER") != "1" && selfupdate.ValidTag(version) && version != "0.0.0-m6"
	resp, err := c.ListWithUpdates(check)
	if err != nil {
		return err
	}
	client.WriteListTable(os.Stdout, resp.GetProcesses())
	if check {
		exe, _ := os.Executable()
		fmt.Print(updateNotice(version, resp.GetLatestVersion(), exe, isColorTerm()))
	}
	return nil
}

func updateNotice(current, latest, exe string, color bool) string {
	if !selfupdate.ValidTag(latest) || selfupdate.Compare(latest, current) <= 0 {
		return ""
	}
	command := "pm0 upgrade"
	if strings.Contains(exe, "/node_modules/") {
		command = "npm install -g pm0@latest"
	}
	accent, dim, reset := "", "", ""
	if color {
		accent, dim, reset = "\033[33m", "\033[90m", "\033[0m"
	}
	return fmt.Sprintf("  %s↑ %sUpdate available  %s%s → %s%s · %s%s\n", accent, dim, accent, selfupdate.Normalize(current), selfupdate.Normalize(latest), dim, command, reset)
}
