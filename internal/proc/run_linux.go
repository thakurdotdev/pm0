//go:build linux

package proc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// maxCommandOutput bounds what RunCommand captures from a helper's stdout
// (version strings and probe output are tiny; anything past this is
// drained and discarded so the child never blocks on a full pipe).
const maxCommandOutput = 1 << 20

// commandWaitDelay bounds how long RunCommand keeps draining stdout after
// the helper exited: a backgrounded grandchild that inherited the pipe
// must not pin the caller.
const commandWaitDelay = time.Second

// RunCommand runs a short-lived helper (health probe, runtime version
// probe) to completion and returns its stdout when captureStdout is set.
//
// Why not cmd.Run/cmd.Output: inside the daemon the reaper owns every
// waitpid (it parks in a blocking wait4(-1) whenever children exist), so
// exec.Cmd.Wait races it and loses — the helper's exit status is stolen
// and Wait reports "waitid: no child processes" for a command that
// succeeded (a healthy probe counted as a failure). RunCommand instead
// collects the exit through the reaper when it runs, and through
// Process.Wait otherwise (the CLI, unit tests).
//
// The helper runs in its own process group. On ctx expiry the WHOLE group
// is SIGKILLed — exec.CommandContext only kills the direct child, so a
// `sh -c 'curl …'` probe used to leave a hung curl behind on every timeout
// (reparented to the subreaper daemon). The returned error is ctx.Err()
// on expiry, otherwise "exit status N" / "signal: S" for failures.
//
// cmd must not have been started, and cmd.Stdout must be nil when
// captureStdout is set.
func RunCommand(ctx context.Context, cmd *exec.Cmd, captureStdout bool) ([]byte, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true

	var rd, wr *os.File
	if captureStdout {
		if cmd.Stdout != nil {
			return nil, fmt.Errorf("proc: RunCommand: Stdout already set")
		}
		var err error
		if rd, wr, err = os.Pipe(); err != nil {
			return nil, err
		}
		cmd.Stdout = wr
	}
	if err := cmd.Start(); err != nil {
		if rd != nil {
			_ = rd.Close()
			_ = wr.Close()
		}
		return nil, err
	}
	defer func() { _ = cmd.Process.Release() }()
	pid := cmd.Process.Pid

	var out bytes.Buffer
	readDone := make(chan struct{})
	if rd != nil {
		_ = wr.Close() // the child holds its own copy
		go func() {
			defer close(readDone)
			_, _ = io.Copy(&out, io.LimitReader(rd, maxCommandOutput))
			_, _ = io.Copy(io.Discard, rd) // keep the writer unblocked
		}()
	} else {
		close(readDone)
	}

	exitCh := commandExit(cmd, pid)
	var info ExitInfo
	var ctxErr error
	select {
	case info = <-exitCh:
	case <-ctx.Done():
		ctxErr = ctx.Err()
		// The leader is not reaped yet (we hold its exit), so -pid still
		// names our group; ESRCH just means everything already died.
		_ = unix.Kill(-pid, unix.SIGKILL)
		info = <-exitCh
	}

	if rd != nil {
		_ = rd.SetReadDeadline(time.Now().Add(commandWaitDelay))
		<-readDone
		_ = rd.Close()
	}

	switch {
	case ctxErr != nil:
		return out.Bytes(), ctxErr
	case info.Signaled:
		return out.Bytes(), fmt.Errorf("signal: %v", syscall.Signal(info.TermSig))
	case info.ExitCode != 0:
		return out.Bytes(), fmt.Errorf("exit status %d", info.ExitCode)
	}
	return out.Bytes(), nil
}

// commandExit delivers the helper's exit: via the reaper when it owns
// waitpid in this process (a pid that exits before Register is served
// from the reaper's cache), via Process.Wait otherwise.
func commandExit(cmd *exec.Cmd, pid int) <-chan ExitInfo {
	if reaperRunning() {
		return Register(pid)
	}
	ch := make(chan ExitInfo, 1)
	go func() {
		st, err := cmd.Process.Wait()
		info := ExitInfo{Pid: pid}
		if err != nil || st == nil {
			info.ExitCode = -1
		} else if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			info.Signaled = true
			info.TermSig = int(ws.Signal())
		} else {
			info.ExitCode = st.ExitCode()
		}
		ch <- info
	}()
	return ch
}

// reaperRunning reports whether StartReaper has taken over waitpid.
func reaperRunning() bool {
	globalReaper.mu.Lock()
	defer globalReaper.mu.Unlock()
	return globalReaper.started
}
