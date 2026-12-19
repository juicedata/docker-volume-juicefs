package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/docker/go-plugins-helpers/volume"
	"github.com/sirupsen/logrus"
)

const (
	socketAddress       = "/run/docker/plugins/jfs.sock"
	cliPath             = "/usr/bin/juicefs"
	ceCliPath           = "/bin/juicefs"
	maxMountOutputBytes = 16 * 1024
)

var (
	execCommand       = exec.Command
	isMountpointReady = defaultMountpointReady
	mountPollInterval = time.Second
	mountWaitDelay    = 2 * time.Second
)

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if overflow := len(b.buf) + len(p) - b.max; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func defaultMountpointReady(mountpoint string) (bool, error) {
	fileinfo, err := os.Lstat(mountpoint)
	if err != nil {
		return false, err
	}
	stat, ok := fileinfo.Sys().(*syscall.Stat_t)
	if !ok {
		return false, fmt.Errorf("Not a syscall.Stat_t")
	}
	if stat.Ino != 1 {
		return false, nil
	}
	touch := execCommand("touch", mountpoint+"/.juicefs")
	if err := touch.Run(); err != nil {
		return false, err
	}
	return true, nil
}

func killProcessGroup(p *os.Process) {
	if p == nil || p.Pid <= 0 {
		return
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = p.Kill()
	}
}

func waitMountReady(mountpoint string, attempts int, done <-chan struct{}, getExitErr func() error) error {
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		ready, err := isMountpointReady(mountpoint)
		if ready {
			return nil
		}
		lastErr = err
		logrus.Debugf("Error in attempt %d: %#v", attempt+1, err)

		if done != nil {
			select {
			case <-done:
				if exitErr := getExitErr(); exitErr != nil {
					return fmt.Errorf("juicefs mount exited: %w", exitErr)
				}
				done = nil
			default:
			}
		}

		if attempt+1 < attempts {
			if done != nil {
				timer := time.NewTimer(mountPollInterval)
				select {
				case <-done:
					timer.Stop()
					if exitErr := getExitErr(); exitErr != nil {
						return fmt.Errorf("juicefs mount exited: %w", exitErr)
					}
					done = nil
				case <-timer.C:
				}
			} else {
				time.Sleep(mountPollInterval)
			}
		}
	}

	if lastErr != nil {
		return fmt.Errorf("mountpoint %s not ready after %d attempts: %w", mountpoint, attempts, lastErr)
	}
	return fmt.Errorf("mountpoint %s not ready after %d attempts", mountpoint, attempts)
}

type jfsVolume struct {
	Name         string
	Options      map[string]string
	Source       string
	Mountpoint   string
	CleanupCache bool
	connections  int
}

type jfsDriver struct {
	sync.RWMutex

	root      string
	statePath string
	volumes   map[string]*jfsVolume
}

func newJfsDriver(root string) (*jfsDriver, error) {
	logrus.WithField("method", "newJfsDriver").Debug(root)

	d := &jfsDriver{
		root:      filepath.Join(root, "volumes"),
		statePath: filepath.Join(root, "state", "jfs-state.json"),
		volumes:   map[string]*jfsVolume{},
	}

	if data, err := ioutil.ReadFile(d.statePath); err != nil {
		if os.IsNotExist(err) {
			logrus.WithField("statePath", d.statePath).Debug("no state found")
		} else {
			return nil, err
		}
	} else {
		if err := json.Unmarshal(data, &d.volumes); err != nil {
			return nil, err
		}
	}

	return d, nil
}

func (d *jfsDriver) saveState() {
	data, err := json.Marshal(d.volumes)
	if err != nil {
		logrus.WithField("statePath", d.statePath).Error(err)
	}

	if err := ioutil.WriteFile(d.statePath, data, 0600); err != nil {
		logrus.WithField("saveState", d.statePath).Error(err)
	}
}

func ceMount(v *jfsVolume) error {
	options := map[string]string{}
	format := execCommand(ceCliPath, "format", "--no-update")
	for k, v := range v.Options {
		if k == "env" {
			format.Env = append(os.Environ(), strings.Split(v, ",")...)
			logrus.Debugf("modified env: %s", format.Env)
			continue
		}
		options[k] = v
	}
	// Raw formatFlags passthrough - passed directly to juicefs format
	// Example: -o formatFlags="--compress lz4 --trash-days 0"
	if rawFlags, ok := options["formatFlags"]; ok {
		format.Args = append(format.Args, strings.Fields(rawFlags)...)
		delete(options, "formatFlags")
	}

	formatOptions := []string{
		"block-size",
		"compress",
		"shards",
		"storage",
		"bucket",
		"access-key",
		"secret-key",
		"encrypt-rsa-key",
		"trash-days",
	}
	for _, formatOption := range formatOptions {
		val, ok := options[formatOption]
		if !ok {
			continue
		}
		format.Args = append(format.Args, fmt.Sprintf("--%s=%s", formatOption, val))
		delete(options, formatOption)
	}
	format.Args = append(format.Args, v.Source, v.Name)
	logrus.Debug(format)
	if out, err := format.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs format error: %s", out)
		return logError(err.Error())
	}

	// options left for `juicefs mount`
	mount := execCommand(ceCliPath, "mount")

	// Raw mountFlags passthrough - passed directly to juicefs mount
	// Example: -o mountFlags="--all-squash 1000:1000 --cache-size 10G"
	if rawFlags, ok := options["mountFlags"]; ok {
		mount.Args = append(mount.Args, strings.Fields(rawFlags)...)
		delete(options, "mountFlags")
	}

	// Boolean flags that need --flag format (not --flag=value)
	mountFlags := []string{
		"cache-partial-only",
		"enable-xattr",
		"no-syslog",
		"no-usage-report",
		"writeback",
	}
	for _, mountFlag := range mountFlags {
		_, ok := options[mountFlag]
		if !ok {
			continue
		}
		mount.Args = append(mount.Args, fmt.Sprintf("--%s", mountFlag))
		delete(options, mountFlag)
	}
	for mountOption, val := range options {
		mount.Args = append(mount.Args, fmt.Sprintf("--%s=%s", mountOption, val))
	}
	mount.Args = append(mount.Args, v.Source, v.Mountpoint)
	logrus.Debug(mount)
	outBuf := newTailBuffer(maxMountOutputBytes)
	mount.Stdout = outBuf
	mount.Stderr = outBuf
	mount.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mount.WaitDelay = mountWaitDelay
	if err := mount.Start(); err != nil {
		return logError("failed to start juicefs mount: %v", err)
	}

	var waitErr error
	done := make(chan struct{})
	startupOK := make(chan bool, 1)
	go func() {
		err := mount.Wait()
		if errors.Is(err, exec.ErrWaitDelay) && mount.ProcessState != nil && mount.ProcessState.Success() {
			err = nil
		}
		waitErr = err
		close(done)
		if <-startupOK {
			if waitErr != nil {
				logrus.Errorf("juicefs mount for %s exited: %v: %s", v.Name, waitErr, strings.TrimSpace(outBuf.String()))
			} else if out := strings.TrimSpace(outBuf.String()); out != "" {
				logrus.Debug(out)
			}
		}
	}()

	if err := waitMountReady(v.Mountpoint, 10, done, func() error { return waitErr }); err != nil {
		select {
		case <-done:
		default:
			killProcessGroup(mount.Process)
			<-done
		}
		startupOK <- false
		if out := strings.TrimSpace(outBuf.String()); out != "" {
			return logError("%v: %s", err, out)
		}
		return logError("%v", err)
	}

	startupOK <- true
	return nil
}

func eeMount(v *jfsVolume) error {
	auth := execCommand(cliPath, "auth", v.Name)
	options := map[string]string{}
	for k, v := range v.Options {
		if k == "env" {
			auth.Env = append(os.Environ(), strings.Split(v, ",")...)
			logrus.Debugf("modified env: %s", auth.Env)
			continue
		}
		options[k] = v
	}
	// Raw authFlags passthrough - passed directly to juicefs auth
	// Example: -o authFlags="--token xxx --access-key yyy"
	if rawFlags, ok := options["authFlags"]; ok {
		auth.Args = append(auth.Args, strings.Fields(rawFlags)...)
		delete(options, "authFlags")
	}

	commonOptions := []string{"subdir"}
	authOptions := slices.Concat([]string{
		"token",
		"accesskey",
		"accesskey2",
		"access-key",
		"access-key2",
		"bucket",
		"bucket2",
		"secretkey",
		"secretkey2",
		"secret-key",
		"secret-key2",
		"passphrase",
	}, commonOptions)
	for _, authOption := range authOptions {
		val, ok := options[authOption]
		if !ok {
			continue
		}
		// auth 的参数确实可以是空, 没有flag
		auth.Args = append(auth.Args, fmt.Sprintf("--%s=%s", authOption, val))
		if !slices.Contains(commonOptions, authOption) {
			delete(options, authOption)
		}
	}
	logrus.Debug(auth)
	if out, err := auth.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs auth error: %s", out)
		return logError(err.Error())
	}

	// options left for `juicefs mount`
	mount := execCommand(cliPath, "mount", v.Name, v.Mountpoint)

	// Raw mountFlags passthrough - passed directly to juicefs mount
	// Example: -o mountFlags="--all-squash 1000:1000 --cache-size 10G"
	if rawFlags, ok := options["mountFlags"]; ok {
		mount.Args = append(mount.Args, strings.Fields(rawFlags)...)
		delete(options, "mountFlags")
	}

	// Boolean flags that need --flag format (not --flag=value)
	mountFlags := []string{
		"external",
		"internal",
		"gc",
		"dry",
		"flip",
		"no-sync",
		"allow-other",
		"allow-root",
		"enable-xattr",
	}
	for _, mountFlag := range mountFlags {
		_, ok := options[mountFlag]
		if !ok {
			continue
		}
		mount.Args = append(mount.Args, fmt.Sprintf("--%s", mountFlag))
		delete(options, mountFlag)
	}
	for mountOption, val := range options {
		mount.Args = append(mount.Args, fmt.Sprintf("--%s=%s", mountOption, val))
	}
	logrus.Debug(mount)
	if out, err := mount.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs mount error: %s", out)
		return logError(err.Error())
	}

	if err := waitMountReady(v.Mountpoint, 3, nil, nil); err != nil {
		return logError("%v", err)
	}
	return nil
}

func mountVolume(v *jfsVolume) error {
	fi, err := os.Lstat(v.Mountpoint)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(v.Mountpoint, 0755); err != nil {
			return logError(err.Error())
		}
	} else if err != nil {
		return logError(err.Error())
	}

	if fi != nil && !fi.IsDir() {
		return logError("%v already exist and it's not a directory", v.Mountpoint)
	}

	if !strings.Contains(v.Source, "://") {
		return eeMount(v)
	}
	return ceMount(v)
}

func umountVolume(v *jfsVolume) error {
	cmd := exec.Command("umount", v.Mountpoint)
	logrus.Debug(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs umount error: %s", out)
		return logError(err.Error())
	}
	return nil
}

func (d *jfsDriver) Create(r *volume.CreateRequest) error {
	logrus.WithField("method", "create").Debugf("%#v", r)

	d.Lock()
	defer d.Unlock()

	v := &jfsVolume{
		Options: map[string]string{},
	}

	for key, val := range r.Options {
		switch key {
		case "name":
			v.Name = val
		case "metaurl":
			v.Source = val
			if !strings.Contains(v.Source, "://") {
				v.Source = "redis://" + v.Source
			}
		case "cleanup-cache":
			v.CleanupCache, _ = strconv.ParseBool(val)
		default:
			v.Options[key] = val
		}
	}

	if v.Name == "" {
		return logError("'name' option required")
	}
	if v.Source == "" {
		v.Source = v.Name
	}

	v.Mountpoint = filepath.Join(d.root, r.Name)
	d.volumes[r.Name] = v

	d.saveState()
	return nil
}

func getCacheDirs(v *jfsVolume) []string {
	cacheDir := "/var/jfsCache"
	if dir, ok := v.Options["cache-dir"]; ok && dir != "" {
		cacheDir = dir
	} else if flags, ok := v.Options["mountFlags"]; ok {
		fields := strings.Fields(flags)
		for i, f := range fields {
			if strings.HasPrefix(f, "--cache-dir=") {
				cacheDir = strings.TrimPrefix(f, "--cache-dir=")
				break
			}
			if f == "--cache-dir" && i+1 < len(fields) {
				cacheDir = fields[i+1]
				break
			}
		}
	}

	cacheDirs := filepath.SplitList(cacheDir)
	var dirs []string
	for _, dir := range cacheDirs {
		if dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func getVolumeUUID(v *jfsVolume) string {
	out, err := exec.Command(ceCliPath, "config", v.Source).CombinedOutput()
	if err != nil {
		logrus.Warnf("failed to get config for volume %s: %v: %s", v.Name, err, out)
		return ""
	}

	matchExp := regexp.MustCompile(`"UUID": "(.*)"`)
	idStr := matchExp.FindString(string(out))
	idStrs := strings.Split(idStr, "\"")
	if len(idStrs) < 4 {
		logrus.Warnf("failed to get uuid for volume %s", v.Name)
		return ""
	}
	return idStrs[3]
}

func cleanupCache(v *jfsVolume) {
	cacheName := v.Name
	if strings.Contains(v.Source, "://") {
		cacheName = getVolumeUUID(v)
	}
	if cacheName == "" || cacheName == "." || cacheName == ".." || filepath.Base(cacheName) != cacheName {
		logrus.Warnf("invalid cache name for volume %s, skipping cleanup", v.Name)
		return
	}

	for _, cacheRoot := range getCacheDirs(v) {
		cacheDir := filepath.Join(cacheRoot, cacheName)
		if _, err := os.Stat(cacheDir); os.IsNotExist(err) {
			continue
		}
		logrus.Infof("cleaning up cache directory %s", cacheDir)
		if err := os.RemoveAll(cacheDir); err != nil {
			logrus.Warnf("failed to clean up cache directory %s: %v", cacheDir, err)
		}
	}
}

func (d *jfsDriver) Remove(r *volume.RemoveRequest) error {
	logrus.WithField("method", "remove").Debugf("%#v", r)

	d.Lock()
	defer d.Unlock()

	v, ok := d.volumes[r.Name]

	if !ok {
		return logError("volume %s not found", r.Name)
	}

	if v.connections != 0 {
		return logError("volume %s is in use", r.Name)
	}

	if err := os.Remove(v.Mountpoint); err != nil && !os.IsNotExist(err) {
		return logError(err.Error())
	}

	if v.CleanupCache {
		cleanupCache(v)
	}

	delete(d.volumes, r.Name)
	d.saveState()
	return nil
}

func (d *jfsDriver) Path(r *volume.PathRequest) (*volume.PathResponse, error) {
	logrus.WithField("method", "path").Debugf("%#v", r)

	d.RLock()
	defer d.RUnlock()

	v, ok := d.volumes[r.Name]
	if !ok {
		return &volume.PathResponse{}, logError("volume %s not found", r.Name)
	}

	return &volume.PathResponse{Mountpoint: v.Mountpoint}, nil
}

func (d *jfsDriver) Mount(r *volume.MountRequest) (*volume.MountResponse, error) {
	logrus.WithField("method", "mount").Debugf("%#v", r)

	d.Lock()
	defer d.Unlock()

	v, ok := d.volumes[r.Name]
	if !ok {
		return &volume.MountResponse{}, logError("volume %s not found", r.Name)
	}

	if v.connections == 0 {
		if err := mountVolume(v); err != nil {
			return &volume.MountResponse{}, logError("failed to mount %s: %s", r.Name, err)
		}
	}

	v.connections++
	return &volume.MountResponse{Mountpoint: v.Mountpoint}, nil
}

func (d *jfsDriver) Unmount(r *volume.UnmountRequest) error {
	logrus.WithField("method", "umount").Debugf("%#v", r)

	d.Lock()
	defer d.Unlock()

	v, ok := d.volumes[r.Name]
	if !ok {
		return logError("volume %s not found", r.Name)
	}

	if v.connections <= 1 {
		if err := umountVolume(v); err != nil {
			return logError("failed to umount %s: %s", r.Name, err)
		}
		v.connections = 0
	} else {
		v.connections--
	}

	return nil
}

func (d *jfsDriver) Get(r *volume.GetRequest) (*volume.GetResponse, error) {
	logrus.WithField("method", "get").Debugf("%#v", r)

	d.Lock()
	defer d.Unlock()

	v, ok := d.volumes[r.Name]
	if !ok {
		return &volume.GetResponse{}, logError("volume %s not found", r.Name)
	}

	return &volume.GetResponse{Volume: &volume.Volume{Name: r.Name, Mountpoint: v.Mountpoint}}, nil
}

func (d *jfsDriver) List() (*volume.ListResponse, error) {
	logrus.WithField("method", "list").Debugf("")

	d.Lock()
	defer d.Unlock()

	var vols []*volume.Volume
	for name, v := range d.volumes {
		vols = append(vols, &volume.Volume{Name: name, Mountpoint: v.Mountpoint})
	}
	return &volume.ListResponse{Volumes: vols}, nil
}

func (d *jfsDriver) Capabilities() *volume.CapabilitiesResponse {
	logrus.WithField("method", "capabilities").Debugf("")

	return &volume.CapabilitiesResponse{Capabilities: volume.Capability{Scope: "local"}}
}

func logError(format string, args ...interface{}) error {
	logrus.Errorf(format, args...)
	return fmt.Errorf(format, args...)
}

func main() {
	debug := os.Getenv("DEBUG")
	if ok, _ := strconv.ParseBool(debug); ok {
		logrus.SetLevel(logrus.DebugLevel)
	}

	d, err := newJfsDriver("/jfs")
	if err != nil {
		logrus.Fatal(err)
	}
	h := volume.NewHandler(d)
	logrus.Infof("listening on %s", socketAddress)
	logrus.Error(h.ServeUnix(socketAddress, 0))
}
