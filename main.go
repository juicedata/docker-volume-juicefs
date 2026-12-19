package main

import (
	"encoding/json"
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
	socketAddress = "/run/docker/plugins/jfs.sock"
	cliPath       = "/usr/bin/juicefs"
	ceCliPath     = "/bin/juicefs"
)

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

func buildEnv(options map[string]string) []string {
	raw, ok := options["env"]
	if !ok || raw == "" {
		return nil
	}
	var extra []string
	for _, entry := range strings.Split(raw, ",") {
		if entry != "" {
			extra = append(extra, entry)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	return append(os.Environ(), extra...)
}

func newCECommands(v *jfsVolume) (*exec.Cmd, *exec.Cmd) {
	options := map[string]string{}
	for k, val := range v.Options {
		if k == "env" {
			continue
		}
		options[k] = val
	}

	env := buildEnv(v.Options)

	format := exec.Command(ceCliPath, "format", "--no-update")
	if env != nil {
		format.Env = env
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

	// options left for `juicefs mount`
	mount := exec.Command(ceCliPath, "mount")
	if env != nil {
		mount.Env = env
	}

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

	return format, mount
}

func ceMount(v *jfsVolume) error {
	format, mount := newCECommands(v)
	if format.Env != nil {
		logrus.Debugf("modified env: %s", format.Env)
	}
	logrus.Debug(format)
	if out, err := format.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs format error: %s", out)
		return logError(err.Error())
	}

	logrus.Debug(mount)
	go func() {
		output, _ := mount.CombinedOutput()
		logrus.Debug(string(output))
	}()

	var fileinfo os.FileInfo
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		if fileinfo, err = os.Lstat(v.Mountpoint); err == nil {
			stat, ok := fileinfo.Sys().(*syscall.Stat_t)
			if !ok {
				return logError("Not a syscall.Stat_t")
			}
			if stat.Ino == 1 {
				touch := exec.Command("touch", v.Mountpoint+"/.juicefs")
				if err = touch.Run(); err == nil {
					return nil
				}
			}
		}
		logrus.Debugf("Error in attempt %d: %#v", attempt+1, err)
		time.Sleep(time.Second)
	}
	return logError(err.Error())
}

func newEECommands(v *jfsVolume) (*exec.Cmd, *exec.Cmd) {
	options := map[string]string{}
	for k, val := range v.Options {
		if k == "env" {
			continue
		}
		options[k] = val
	}

	env := buildEnv(v.Options)

	auth := exec.Command(cliPath, "auth", v.Name)
	if env != nil {
		auth.Env = env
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

	// options left for `juicefs mount`
	mount := exec.Command(cliPath, "mount", v.Name, v.Mountpoint)
	if env != nil {
		mount.Env = env
	}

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

	return auth, mount
}

func eeMount(v *jfsVolume) error {
	auth, mount := newEECommands(v)
	if auth.Env != nil {
		logrus.Debugf("modified env: %s", auth.Env)
	}
	logrus.Debug(auth)
	if out, err := auth.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs auth error: %s", out)
		return logError(err.Error())
	}

	logrus.Debug(mount)
	if out, err := mount.CombinedOutput(); err != nil {
		logrus.Errorf("juicefs mount error: %s", out)
		return logError(err.Error())
	}

	var fileinfo os.FileInfo
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if fileinfo, err = os.Lstat(v.Mountpoint); err == nil {
			stat, ok := fileinfo.Sys().(*syscall.Stat_t)
			if !ok {
				return logError("Not a syscall.Stat_t")
			}
			if stat.Ino == 1 {
				touch := exec.Command("touch", v.Mountpoint+"/.juicefs")
				if err = touch.Run(); err == nil {
					return nil
				}
			}
		}
		logrus.Debugf("Error in attempt %d: %#v", attempt+1, err)
		time.Sleep(time.Second)
	}
	return logError(err.Error())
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

func newCEConfigCmd(v *jfsVolume) *exec.Cmd {
	cmd := exec.Command(ceCliPath, "config", v.Source)
	if env := buildEnv(v.Options); env != nil {
		cmd.Env = env
	}
	return cmd
}

func getVolumeUUID(v *jfsVolume) string {
	out, err := newCEConfigCmd(v).CombinedOutput()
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
