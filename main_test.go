package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/docker/go-plugins-helpers/volume"
)

// TestBuildMountArgs tests the logic for building mount command arguments
func TestBuildMountArgs(t *testing.T) {
	tests := []struct {
		name           string
		options        map[string]string
		boolFlags      []string
		wantContains   []string
		wantNotContain []string
	}{
		{
			name: "raw mountFlags passthrough",
			options: map[string]string{
				"mountFlags": "--all-squash 1000:1000 --cache-size 10G",
			},
			boolFlags: []string{"writeback", "no-bgjob"},
			wantContains: []string{
				"--all-squash",
				"1000:1000",
				"--cache-size",
				"10G",
			},
			wantNotContain: []string{
				"--mountFlags",
			},
		},
		{
			name: "boolean flag without value",
			options: map[string]string{
				"writeback": "true",
				"no-bgjob":  "true",
			},
			boolFlags: []string{"writeback", "no-bgjob"},
			wantContains: []string{
				"--writeback",
				"--no-bgjob",
			},
			wantNotContain: []string{
				"--writeback=",
				"--no-bgjob=",
			},
		},
		{
			name: "non-boolean flag with value",
			options: map[string]string{
				"cache-size":  "10G",
				"buffer-size": "300M",
			},
			boolFlags: []string{"writeback", "no-bgjob"},
			wantContains: []string{
				"--cache-size=10G",
				"--buffer-size=300M",
			},
		},
		{
			name: "mixed flags",
			options: map[string]string{
				"mountFlags": "--all-squash 1000:1000",
				"writeback":  "true",
				"cache-size": "10G",
			},
			boolFlags: []string{"writeback", "no-bgjob"},
			wantContains: []string{
				"--all-squash",
				"1000:1000",
				"--writeback",
				"--cache-size=10G",
			},
			wantNotContain: []string{
				"--writeback=",
			},
		},
		{
			name: "empty mountFlags",
			options: map[string]string{
				"mountFlags": "",
				"writeback":  "true",
			},
			boolFlags: []string{"writeback"},
			wantContains: []string{
				"--writeback",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := buildMountArgs(tt.options, tt.boolFlags)
			argsStr := strings.Join(args, " ")

			for _, want := range tt.wantContains {
				if !strings.Contains(argsStr, want) {
					t.Errorf("buildMountArgs() = %v, want to contain %q", args, want)
				}
			}

			for _, notWant := range tt.wantNotContain {
				if strings.Contains(argsStr, notWant) {
					t.Errorf("buildMountArgs() = %v, should not contain %q", args, notWant)
				}
			}
		})
	}
}

// TestBuildFormatArgs tests the logic for building format command arguments
func TestBuildFormatArgs(t *testing.T) {
	tests := []struct {
		name           string
		options        map[string]string
		formatOptions  []string
		wantContains   []string
		wantNotContain []string
	}{
		{
			name: "raw formatFlags passthrough",
			options: map[string]string{
				"formatFlags": "--compress lz4 --trash-days 0",
			},
			formatOptions: []string{"compress", "trash-days"},
			wantContains: []string{
				"--compress",
				"lz4",
				"--trash-days",
				"0",
			},
		},
		{
			name: "standard format options",
			options: map[string]string{
				"compress":   "lz4",
				"trash-days": "7",
			},
			formatOptions: []string{"compress", "trash-days"},
			wantContains: []string{
				"--compress=lz4",
				"--trash-days=7",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := buildFormatArgs(tt.options, tt.formatOptions)
			argsStr := strings.Join(args, " ")

			for _, want := range tt.wantContains {
				if !strings.Contains(argsStr, want) {
					t.Errorf("buildFormatArgs() = %v, want to contain %q", args, want)
				}
			}

			for _, notWant := range tt.wantNotContain {
				if strings.Contains(argsStr, notWant) {
					t.Errorf("buildFormatArgs() = %v, should not contain %q", args, notWant)
				}
			}
		})
	}
}

// TestBuildAuthArgs tests the logic for building auth command arguments
func TestBuildAuthArgs(t *testing.T) {
	tests := []struct {
		name         string
		options      map[string]string
		wantContains []string
	}{
		{
			name: "raw authFlags passthrough",
			options: map[string]string{
				"authFlags": "--token mytoken --access-key mykey",
			},
			wantContains: []string{
				"--token",
				"mytoken",
				"--access-key",
				"mykey",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := buildAuthArgs(tt.options)
			argsStr := strings.Join(args, " ")

			for _, want := range tt.wantContains {
				if !strings.Contains(argsStr, want) {
					t.Errorf("buildAuthArgs() = %v, want to contain %q", args, want)
				}
			}
		})
	}
}

// buildMountArgs extracts and builds mount arguments from options
// This mirrors the logic from ceMount/eeMount for testing
func buildMountArgs(options map[string]string, boolFlags []string) []string {
	var args []string
	opts := make(map[string]string)
	for k, v := range options {
		opts[k] = v
	}

	// Handle raw mountFlags first
	if rawFlags, ok := opts["mountFlags"]; ok {
		args = append(args, strings.Fields(rawFlags)...)
		delete(opts, "mountFlags")
	}

	// Handle boolean flags
	for _, flag := range boolFlags {
		if _, ok := opts[flag]; ok {
			args = append(args, "--"+flag)
			delete(opts, flag)
		}
	}

	// Handle remaining options as key=value
	for k, v := range opts {
		args = append(args, "--"+k+"="+v)
	}

	return args
}

// buildFormatArgs extracts and builds format arguments from options
func buildFormatArgs(options map[string]string, formatOptions []string) []string {
	var args []string
	opts := make(map[string]string)
	for k, v := range options {
		opts[k] = v
	}

	// Handle raw formatFlags first
	if rawFlags, ok := opts["formatFlags"]; ok {
		args = append(args, strings.Fields(rawFlags)...)
		delete(opts, "formatFlags")
	}

	// Handle format options
	for _, opt := range formatOptions {
		if val, ok := opts[opt]; ok {
			args = append(args, "--"+opt+"="+val)
			delete(opts, opt)
		}
	}

	return args
}

// buildAuthArgs extracts and builds auth arguments from options
func buildAuthArgs(options map[string]string) []string {
	var args []string
	opts := make(map[string]string)
	for k, v := range options {
		opts[k] = v
	}

	// Handle raw authFlags first
	if rawFlags, ok := opts["authFlags"]; ok {
		args = append(args, strings.Fields(rawFlags)...)
		delete(opts, "authFlags")
	}

	return args
}

func writePIDAtomic(path string, pid int) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, pid)
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for valid PID file %s", path)
	return 0
}

func isProcessDead(pid int) bool {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return true
	}
	if err != nil {
		return false
	}
	// An orphaned grandchild in a container without an init reaper can remain a zombie (Z).
	data, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if readErr != nil {
		return errors.Is(readErr, os.ErrNotExist)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "State:") && strings.Contains(line, "\tZ") {
			return true
		}
	}
	return false
}

func assertProcessDead(t *testing.T, label string, pid int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if isProcessDead(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %s (pid %d) to be terminated", label, pid)
}

// TestHelperProcess isn't a real test; it is invoked as a subprocess by
// fakeExecCommand to simulate juicefs CLI behaviors without external binaries.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	args := os.Args
	for i, arg := range args {
		if arg == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) < 2 {
		os.Exit(0)
	}
	subcmd := args[1]
	mode := os.Getenv("HELPER_MOUNT_MODE")

	switch subcmd {
	case "format", "auth":
		os.Exit(0)
	case "worker":
		if pidFile := os.Getenv("HELPER_WORKER_PID_FILE"); pidFile != "" {
			_ = writePIDAtomic(pidFile, os.Getpid())
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "mount":
		switch mode {
		case "fail":
			fmt.Fprintln(os.Stderr, "load setting: check version: allowed minimum version: 1.1.0-A")
			os.Exit(1)
		case "hang", "hang_detached":
			// Spawn a worker child that inherits stdout/stderr, mimicking CE 1.3.1's supervisor+worker.
			worker := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", "helper", "worker")
			worker.Env = os.Environ()
			worker.Stdout = os.Stdout
			worker.Stderr = os.Stderr
			if mode == "hang_detached" {
				worker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			}
			if err := worker.Start(); err != nil {
				fmt.Fprintf(os.Stderr, "failed to start worker: %v\n", err)
				os.Exit(2)
			}
			if pidFile := os.Getenv("HELPER_PID_FILE"); pidFile != "" {
				_ = writePIDAtomic(pidFile, os.Getpid())
			}
			time.Sleep(30 * time.Second)
			os.Exit(0)
		case "exit0":
			os.Exit(0)
		case "sleep_short":
			time.Sleep(300 * time.Millisecond)
			os.Exit(0)
		}
	}
	os.Exit(0)
}

func withHelperExec(t *testing.T, mode string, extraEnv ...string) {
	t.Helper()
	origExec := execCommand
	origReady := isMountpointReady
	origInterval := mountPollInterval
	origWaitDelay := mountWaitDelay
	t.Cleanup(func() {
		execCommand = origExec
		isMountpointReady = origReady
		mountPollInterval = origInterval
		mountWaitDelay = origWaitDelay
	})
	mountPollInterval = 15 * time.Millisecond
	execCommand = func(name string, arg ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--", name}
		cs = append(cs, arg...)
		cmd := exec.Command(os.Args[0], cs...)
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "HELPER_MOUNT_MODE="+mode)
		cmd.Env = append(cmd.Env, extraEnv...)
		return cmd
	}
}

func TestTailBuffer(t *testing.T) {
	b := newTailBuffer(8)
	_, _ = b.Write([]byte("12345"))
	if got := b.String(); got != "12345" {
		t.Fatalf("got %q, want %q", got, "12345")
	}
	_, _ = b.Write([]byte("67890"))
	if got := b.String(); got != "34567890" {
		t.Fatalf("got %q, want %q", got, "34567890")
	}
	_, _ = b.Write([]byte("abcdefghijklmnop"))
	if got := b.String(); got != "ijklmnop" {
		t.Fatalf("got %q, want %q", got, "ijklmnop")
	}
}

func TestCEMount_ChildExitReturnsErrorWithoutPanic(t *testing.T) {
	withHelperExec(t, "fail")
	isMountpointReady = func(string) (bool, error) { return false, nil }
	mountPollInterval = time.Second // verify we fail fast without sleeping 10s

	d, err := newJfsDriver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["vol"] = &jfsVolume{
		Name:       "myfs",
		Source:     "mysql://user:pass@(127.0.0.1:3306)/jfs",
		Mountpoint: filepath.Join(t.TempDir(), "mp"),
		Options:    map[string]string{},
	}

	start := time.Now()
	_, err = d.Mount(&volume.MountRequest{Name: "vol", ID: "c1"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error from Mount when juicefs mount exits non-zero")
	}
	if !strings.Contains(err.Error(), "allowed minimum version") {
		t.Fatalf("expected error to include child stderr, got: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected fast failure on child exit, took %v", elapsed)
	}
	if d.volumes["vol"].connections != 0 {
		t.Fatalf("connections = %d, want 0 after failed mount", d.volumes["vol"].connections)
	}
}

func TestCEMount_TimeoutKillsChildWithoutPanic(t *testing.T) {
	pidDir := t.TempDir()
	pidFile := filepath.Join(pidDir, "mount.pid")
	workerPidFile := filepath.Join(pidDir, "worker.pid")
	withHelperExec(t, "hang", "HELPER_PID_FILE="+pidFile, "HELPER_WORKER_PID_FILE="+workerPidFile)

	// Wait for both supervisor and worker PIDs to be recorded before starting the shortened
	// readiness retry budget, while still exercising the real defaultMountpointReady path.
	var waitOnce sync.Once
	var parentPID, workerPID int
	var budgetStart time.Time
	isMountpointReady = func(mp string) (bool, error) {
		waitOnce.Do(func() {
			parentPID = waitForPIDFile(t, pidFile, 5*time.Second)
			workerPID = waitForPIDFile(t, workerPidFile, 5*time.Second)
			budgetStart = time.Now()
		})
		return defaultMountpointReady(mp)
	}

	d, err := newJfsDriver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["vol"] = &jfsVolume{
		Name:       "myfs",
		Source:     "redis://127.0.0.1/1",
		Mountpoint: filepath.Join(t.TempDir(), "mp"),
		Options:    map[string]string{},
	}

	_, err = d.Mount(&volume.MountRequest{Name: "vol", ID: "c1"})
	elapsed := time.Since(budgetStart)
	if err == nil {
		t.Fatal("expected timeout error from Mount")
	}
	if !strings.Contains(err.Error(), "not ready after 10 attempts") {
		t.Fatalf("unexpected error: %v", err)
	}
	if parentPID <= 0 || workerPID <= 0 {
		t.Fatalf("expected valid parent (%d) and worker (%d) PIDs", parentPID, workerPID)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("expected prompt timeout cleanup well before 30s child sleep, took %v", elapsed)
	}
	if d.volumes["vol"].connections != 0 {
		t.Fatalf("connections = %d, want 0", d.volumes["vol"].connections)
	}
	// Verify both the supervisor and its mount worker (which inherited stdout/stderr) were terminated.
	assertProcessDead(t, "mount supervisor", parentPID)
	assertProcessDead(t, "mount worker", workerPID)
}

func TestCEMount_TimeoutBoundsDetachedStdio(t *testing.T) {
	pidDir := t.TempDir()
	pidFile := filepath.Join(pidDir, "mount.pid")
	workerPidFile := filepath.Join(pidDir, "worker.pid")
	withHelperExec(t, "hang_detached", "HELPER_PID_FILE="+pidFile, "HELPER_WORKER_PID_FILE="+workerPidFile)
	mountWaitDelay = 150 * time.Millisecond

	var waitOnce sync.Once
	var parentPID, workerPID int
	var budgetStart time.Time
	isMountpointReady = func(mp string) (bool, error) {
		waitOnce.Do(func() {
			parentPID = waitForPIDFile(t, pidFile, 5*time.Second)
			workerPID = waitForPIDFile(t, workerPidFile, 5*time.Second)
			budgetStart = time.Now()
		})
		return false, nil
	}
	t.Cleanup(func() {
		if workerPID > 0 {
			_ = syscall.Kill(workerPID, syscall.SIGKILL)
		}
	})

	d, err := newJfsDriver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["vol"] = &jfsVolume{
		Name:       "myfs",
		Source:     "redis://127.0.0.1/1",
		Mountpoint: filepath.Join(t.TempDir(), "mp"),
		Options:    map[string]string{},
	}

	_, err = d.Mount(&volume.MountRequest{Name: "vol", ID: "c1"})
	elapsed := time.Since(budgetStart)
	if err == nil {
		t.Fatal("expected timeout error from Mount")
	}
	if !strings.Contains(err.Error(), "not ready after 10 attempts") {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected Mount to return promptly via WaitDelay despite detached stdio holder, took %v", elapsed)
	}
	assertProcessDead(t, "mount supervisor", parentPID)
}

func TestWaitMountReady_ContinuesRetryingAfterExitZero(t *testing.T) {
	origReady := isMountpointReady
	origInterval := mountPollInterval
	t.Cleanup(func() {
		isMountpointReady = origReady
		mountPollInterval = origInterval
	})
	mountPollInterval = 5 * time.Millisecond

	var calls atomic.Int32
	isMountpointReady = func(string) (bool, error) {
		if calls.Add(1) < 4 {
			return false, fmt.Errorf("transient touch error")
		}
		return true, nil
	}

	done := make(chan struct{})
	close(done)

	if err := waitMountReady("/tmp/fake-mp", 5, done, func() error { return nil }); err != nil {
		t.Fatalf("waitMountReady failed after exit 0 despite readiness on attempt 4: %v", err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("readiness calls = %d, want 4", got)
	}
}

func TestCEMount_DaemonExitZeroSucceedsWhenReady(t *testing.T) {
	withHelperExec(t, "exit0")
	var calls atomic.Int32
	isMountpointReady = func(string) (bool, error) {
		// Fail with transient errors across multiple attempts (including after exit 0) before succeeding.
		if calls.Add(1) < 4 {
			return false, fmt.Errorf("transient touch error")
		}
		return true, nil
	}

	d, err := newJfsDriver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["vol"] = &jfsVolume{
		Name:       "myfs",
		Source:     "redis://127.0.0.1/1",
		Mountpoint: filepath.Join(t.TempDir(), "mp"),
		Options:    map[string]string{},
	}

	resp, err := d.Mount(&volume.MountRequest{Name: "vol", ID: "c1"})
	if err != nil {
		t.Fatalf("Mount failed: %v", err)
	}
	if resp.Mountpoint != d.volumes["vol"].Mountpoint {
		t.Fatalf("Mountpoint = %q, want %q", resp.Mountpoint, d.volumes["vol"].Mountpoint)
	}
	if d.volumes["vol"].connections != 1 {
		t.Fatalf("connections = %d, want 1", d.volumes["vol"].connections)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("readiness calls = %d, want 4", got)
	}
}

func TestCEMount_ReadySucceeds(t *testing.T) {
	withHelperExec(t, "sleep_short")
	var calls atomic.Int32
	isMountpointReady = func(string) (bool, error) {
		return calls.Add(1) >= 2, nil
	}

	d, err := newJfsDriver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["vol"] = &jfsVolume{
		Name:       "myfs",
		Source:     "redis://127.0.0.1/1",
		Mountpoint: filepath.Join(t.TempDir(), "mp"),
		Options:    map[string]string{},
	}

	resp, err := d.Mount(&volume.MountRequest{Name: "vol", ID: "c1"})
	if err != nil {
		t.Fatalf("Mount failed: %v", err)
	}
	if resp.Mountpoint != d.volumes["vol"].Mountpoint {
		t.Fatalf("Mountpoint = %q, want %q", resp.Mountpoint, d.volumes["vol"].Mountpoint)
	}
	if d.volumes["vol"].connections != 1 {
		t.Fatalf("connections = %d, want 1", d.volumes["vol"].connections)
	}
}

func TestEEMount_NotReadyReturnsErrorWithoutPanic(t *testing.T) {
	withHelperExec(t, "exit0")
	isMountpointReady = func(string) (bool, error) { return false, nil }

	d, err := newJfsDriver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["eevol"] = &jfsVolume{
		Name:       "eevol",
		Source:     "eevol", // no "://", exercises eeMount
		Mountpoint: filepath.Join(t.TempDir(), "mp"),
		Options:    map[string]string{},
	}

	_, err = d.Mount(&volume.MountRequest{Name: "eevol", ID: "c1"})
	if err == nil {
		t.Fatal("expected error from eeMount when mountpoint never becomes ready")
	}
	if !strings.Contains(err.Error(), "not ready after 3 attempts") {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.volumes["eevol"].connections != 0 {
		t.Fatalf("connections = %d, want 0", d.volumes["eevol"].connections)
	}
}
