package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// BoxAppsDir is where a run box sees this machine's apps folder (ros desktop spec §4.8, R6).
const BoxAppsDir = "/ros-apps"

// DefaultBoxImage runs an app when no run box shows which image this machine uses.
const DefaultBoxImage = "ghcr.io/hvoguetech/ros-box:latest"

// AppManifest is ros-app.json, written by the agent that built the app.
type AppManifest struct {
	Name    string `json:"name"`
	Port    int    `json:"port"`
	Install string `json:"install,omitempty"`
	// Deps is the folder inside the app that install fills (node_modules, .venv). Named, install runs again only when
	// the dependency files change; unnamed, it runs on every start (it may install into the container).
	Deps  string `json:"deps,omitempty"`
	Start string `json:"start"`
	// Services the app runs next to it: "postgres", "redis" (R7). The app gets DATABASE_URL / REDIS_URL.
	Services []string `json:"services,omitempty"`
	// Env are settings the app needs (API keys…): names only; the person fills the values in (ros-local app env).
	Env []string `json:"env,omitempty"`
}

var appSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// appsDir is ~/ros-apps (ROS_APPS_DIR overrides it), created when missing. The runner splits the boxes' extra docker
// arguments on spaces, so a path with any whitespace is refused rather than mounted wrong.
func (a *App) appsDir() (string, error) {
	dir := a.Getenv("ROS_APPS_DIR")
	if dir == "" {
		home := a.Getenv("HOME")
		if home == "" {
			h, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			home = h
		}
		dir = filepath.Join(home, "ros-apps")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	dir = abs
	if strings.ContainsAny(dir, " \t\n:,") {
		return "", fmt.Errorf("the apps folder %q has a space, ':' or ',' in its path (set ROS_APPS_DIR to one without)", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func appContainer(name string) string { return "ros-app-" + name }

// appFolder is <dir>/<name> as a real directory inside dir: the folder is written by agents, so a link that points
// anywhere else (the person's home, ~/.ssh) is refused rather than mounted into the app or written through.
func appFolder(dir, name string) (string, error) {
	if !appSlug.MatchString(name) {
		return "", fmt.Errorf("%q isn't an app name (lowercase letters, digits and dashes)", name)
	}
	p := filepath.Join(dir, name)
	fi, err := os.Lstat(p)
	if err != nil {
		return "", fmt.Errorf("no app %q", name)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s isn't a folder (links aren't followed)", p)
	}
	realDir, err1 := filepath.EvalSymlinks(dir)
	realApp, err2 := filepath.EvalSymlinks(p)
	if err1 != nil || err2 != nil || realApp != filepath.Join(realDir, name) {
		return "", fmt.Errorf("%s isn't inside %s", p, dir)
	}
	return realApp, nil
}

// readSmallFile reads a plain file of at most max bytes without following a link and without blocking: the agent may
// swap the file for a link to /dev/zero, a FIFO or a terminal between any check and the read.
func readSmallFile(p string, max int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, errors.New("not a plain file, or too big")
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("too big")
	}
	return b, nil
}

// readManifest reads <dir>/<name>/ros-app.json (a regular file, never through a link) and checks it: the name matches
// its folder, the port is a port.
func readManifest(dir, name string) (AppManifest, error) {
	var m AppManifest
	folder, err := appFolder(dir, name)
	if err != nil {
		return m, err
	}
	mp := filepath.Join(folder, "ros-app.json")
	if fi, err := os.Lstat(mp); err != nil || !fi.Mode().IsRegular() || fi.Size() > 64<<10 {
		return m, fmt.Errorf("no app %q (no %s/ros-app.json, or it isn't a plain file)", name, name)
	}
	b, err := readSmallFile(mp, 64<<10)
	if err != nil {
		return m, fmt.Errorf("no app %q (%s/ros-app.json: %v)", name, name, err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s/ros-app.json can't be read: %v", name, err)
	}
	if m.Name != name {
		return m, fmt.Errorf("%s/ros-app.json names the app %q, not %q", name, m.Name, name)
	}
	if m.Port < 1 || m.Port > 65535 {
		return m, fmt.Errorf("%s/ros-app.json has no valid port", name)
	}
	if strings.TrimSpace(m.Start) == "" {
		return m, fmt.Errorf("%s/ros-app.json has no start command", name)
	}
	if err := checkServicesAndEnv(m); err != nil {
		return m, err
	}
	return m, nil
}

// app manages the apps runs built on this machine:
//
//	list            every app in ~/ros-apps and whether it runs
//	up <name>       (re)start it on 127.0.0.1:<port>, picking up changes
//	down <name>     stop it
//	remove <name>   remove its containers (the folder and its data stay; --data deletes the data too)
//	logs <name>     its last output
//	env <name> [set KEY | unset KEY]   its settings (a value is read from standard input)
func (a *App) app(args []string) int {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	fs := a.flags("app " + sub)
	asJSON := fs.Bool("json", false, "machine-readable output (for the desktop app)")
	withData := fs.Bool("data", false, "remove: also delete the app's database, cache and settings")
	// Flags may come after the words too (app env <name> set KEY --json): pull them out first.
	var flagArgs, words []string
	for _, x := range args {
		if strings.HasPrefix(x, "-") {
			flagArgs = append(flagArgs, x)
		} else {
			words = append(words, x)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}
	r := &runnerCmd{a: a, json: *asJSON}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if sub != "env" { // settings are files on this machine: no Docker needed
		if why := r.dockerReady(ctx); why != "" {
			return r.fail("docker_unavailable", why)
		}
	}
	dir, err := a.appsDir()
	if err != nil {
		return r.fail("no_apps_dir", err.Error())
	}
	if sub == "list" {
		return r.appList(ctx, dir)
	}
	if name == "" {
		return r.fail("usage", "usage: ros-local app [list|up|down|remove|logs|env] <name>")
	}
	if !appSlug.MatchString(name) {
		return r.fail("bad_name", fmt.Sprintf("%q isn't an app name", name))
	}
	switch sub {
	case "up":
		return r.appUp(ctx, dir, name)
	case "down":
		if _, err := r.docker(ctx, nil, "stop", appContainer(name)); err != nil && !isNoContainer(err) {
			return r.fail("docker_failed", err.Error())
		}
		r.stopServices(ctx, name, false)
		return r.out(map[string]any{"ok": true, "name": name, "state": "stopped"}, name+" is stopped.")
	case "remove":
		if _, err := r.docker(ctx, nil, "rm", "-f", appContainer(name)); err != nil && !isNoContainer(err) {
			return r.fail("docker_failed", err.Error())
		}
		r.stopServices(ctx, name, true)
		msg := fmt.Sprintf("%s's containers are removed; its folder %s and its data stay (--data deletes the data).",
			name, filepath.Join(dir, name))
		if *withData {
			if err := r.dropData(ctx, name); err != nil {
				return r.fail("data_not_removed", err.Error()+" (the containers are removed; run this again)")
			}
			msg = fmt.Sprintf("%s's containers, database, cache and settings are removed; its folder %s stays.",
				name, filepath.Join(dir, name))
		}
		return r.out(map[string]any{"ok": true, "name": name, "removed": true, "data_removed": *withData}, msg)
	case "env":
		return r.appEnv(dir, name, words)
	case "logs":
		out, err := r.docker(ctx, nil, "logs", "--tail", "200", appContainer(name))
		if err != nil {
			return r.fail("docker_failed", err.Error())
		}
		return r.out(map[string]any{"ok": true, "name": name, "logs": out}, strings.TrimRight(out, "\n"))
	}
	return r.fail("usage", "usage: ros-local app [list|up|down|remove|logs|env] <name>")
}

func isNoContainer(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "No such container") || strings.Contains(err.Error(), "No such object"))
}

type appRow struct {
	Name       string   `json:"name"`
	Dir        string   `json:"dir"`
	Port       int      `json:"port,omitempty"`
	URL        string   `json:"url,omitempty"`
	State      string   `json:"state"`
	Error      string   `json:"error,omitempty"`
	Services   []string `json:"services,omitempty"`
	MissingEnv []string `json:"missing_env,omitempty"`
}

func (r *runnerCmd) appState(ctx context.Context, name string) string {
	out, err := r.docker(ctx, nil, "inspect", "--format", "{{.State.Status}}", appContainer(name))
	if err != nil {
		return "stopped"
	}
	if s := strings.TrimSpace(out); s == "running" {
		return s
	}
	return "stopped"
}

func (r *runnerCmd) appList(ctx context.Context, dir string) int {
	entries, _ := os.ReadDir(dir)
	rows := []appRow{}
	for _, e := range entries {
		if !e.IsDir() || !appSlug.MatchString(e.Name()) { // DirEntry is lstat: links are skipped
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "ros-app.json")); err != nil {
			continue // a folder still being built, or not an app
		}
		row := appRow{Name: e.Name(), Dir: filepath.Join(dir, e.Name())}
		if m, err := readManifest(dir, e.Name()); err != nil {
			row.State, row.Error = "broken", err.Error()
		} else {
			row.Services, row.MissingEnv = m.Services, missingEnv(m)
			row.State = r.appState(ctx, e.Name())
			if p := r.appPort(ctx, e.Name()); p > 0 && row.State == "running" {
				row.Port, row.URL = p, fmt.Sprintf("http://localhost:%d", p)
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	var b strings.Builder
	if len(rows) == 0 {
		fmt.Fprintf(&b, "No apps yet. Apps that runs on this machine build appear in %s.", dir)
	}
	for _, row := range rows {
		line := fmt.Sprintf("%-24s %-8s %s", row.Name, row.State, row.URL)
		if row.Error != "" {
			line += row.Error
		}
		fmt.Fprintln(&b, strings.TrimRight(line, " "))
	}
	return r.out(map[string]any{"ok": true, "dir": dir, "apps": rows}, strings.TrimRight(b.String(), "\n"))
}

// appPort is the host port the app's container publishes (its label), 0 when there is none. Kept with the container,
// never in the app's folder: that folder is the agent's to write.
func (r *runnerCmd) appPort(ctx context.Context, name string) int {
	out, err := r.docker(ctx, nil, "inspect", "--format", `{{index .Config.Labels "ros.app.port"}}`, appContainer(name))
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(strings.TrimSpace(out))
	return p
}

// portFree reports whether 127.0.0.1:p can be listened on now. Overridable in tests.
var portFree = func(p int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// hostPort keeps the app's last port when free, else its own port, else the next free one above it (skipping tried).
func hostPort(saved, want int, tried map[int]bool) (int, error) {
	if saved > 0 && !tried[saved] && portFree(saved) {
		return saved, nil
	}
	for p := want; p < want+100 && p <= 65535; p++ {
		if !tried[p] && portFree(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port from %d to %d", want, want+99)
}

// boxImage is the image this machine's run boxes use, so an app runs with what it was built and tested with.
func (r *runnerCmd) boxImage(ctx context.Context) string {
	out, err := r.docker(ctx, nil, "ps", "-a", "--filter", "label=ros.devbox=1", "--format", "{{.Image}}")
	if err == nil {
		for _, l := range strings.Split(out, "\n") {
			if l = strings.TrimSpace(l); l != "" && validImage(l) {
				return l
			}
		}
	}
	return DefaultBoxImage
}

func (r *runnerCmd) appUp(ctx context.Context, dir, name string) int {
	m, err := readManifest(dir, name)
	if err != nil {
		return r.fail("bad_app", err.Error())
	}
	saved := r.appPort(ctx, name)
	// stop the old one first: its port is then free to keep
	if _, err := r.docker(ctx, nil, "rm", "-f", appContainer(name)); err != nil && !isNoContainer(err) {
		return r.fail("docker_failed", err.Error())
	}
	cmd := installThenStart(m)
	image := r.boxImage(ctx)
	// Its own network (its database and cache are reachable only from it), then its services.
	svcEnv, err := r.startServices(ctx, name, m.Services)
	if err != nil {
		return r.fail("services_failed", err.Error())
	}
	secrets, err := readSecrets(name)
	if err != nil {
		return r.fail("secrets_unreadable", err.Error())
	}
	folder, err := appFolder(dir, name)
	if err != nil {
		return r.fail("bad_app", err.Error())
	}
	// Values go to docker in its own environment and by name on the command line (-e NAME), so no secret or
	// password shows in the process list.
	env := append([]string{fmt.Sprintf("PORT=%d", m.Port), "ROS_DEPS_HASH=" + depsHash(folder, m)}, svcEnv...)
	for _, k := range m.Env {
		if v, ok := secrets[k]; ok {
			env = append(env, k+"="+v)
		}
	}
	missing := missingEnv(m)
	tried := map[int]bool{}
	for attempt := 0; attempt < 5; attempt++ {
		hp, err := hostPort(saved, m.Port, tried)
		if err != nil {
			return r.fail("no_port", err.Error())
		}
		tried[hp] = true
		// The apps root is mounted, not the app's folder: the root is the person's own path (and a mount point in the
		// boxes, so they can't rename it), while the app's folder is the agent's to swap for a link at any moment —
		// Docker would resolve that link on this machine when the container starts. Links below the root resolve inside
		// the container. The cost: an app can see the other apps, as the boxes already can.
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return r.fail("no_apps_dir", err.Error())
		}
		// Only the app's own folder, published on loopback only, on its own network (not the runner's or the boxes'),
		// no Docker socket, no credentials, no privilege escalation.
		args := []string{"run", "-d", "--init", "--name", appContainer(name),
			"--label", "ros.app=" + name, "--label", "ros.app.port=" + strconv.Itoa(hp),
			"--network", networkFor(m), "-p", fmt.Sprintf("127.0.0.1:%d:%d", hp, m.Port),
			"--mount", "type=bind,src=" + root + ",dst=" + BoxAppsDir, "-w", BoxAppsDir + "/" + name,
			"--security-opt", "no-new-privileges", "--pids-limit", "1024", "--memory", "4g"}
		for _, kv := range env {
			k, _, _ := strings.Cut(kv, "=")
			args = append(args, "-e", k)
		}
		args = append(args, image, "sh", "-c", cmd)
		_, err = r.docker(ctx, env, args...)
		if err == nil {
			url := fmt.Sprintf("http://localhost:%d", hp)
			msg := fmt.Sprintf("%s is starting at %s (logs: ros-local app logs %s).", name, url, name)
			if len(missing) > 0 {
				msg += fmt.Sprintf(" Not set yet: %s (ros-local app env %s set NAME).", strings.Join(missing, ", "), name)
			}
			return r.out(map[string]any{"ok": true, "name": name, "state": "running", "port": hp, "url": url,
				"services": m.Services, "missing_env": missing}, msg)
		}
		_, _ = r.docker(ctx, nil, "rm", "-f", appContainer(name))
		if !strings.Contains(err.Error(), "already allocated") && !strings.Contains(err.Error(), "address already in use") {
			return r.fail("docker_failed", "could not start "+name+": "+err.Error())
		}
		saved = 0 // taken since we looked: the next free one
	}
	return r.fail("no_port", "every port tried was taken while starting")
}

// appsMountWorks checks Docker can really share dir with a container (Docker Desktop's shared folders, Colima/Lima
// mounts): a container writes a file there and it must appear on this machine. A mount that can't work is left out
// of the boxes' arguments, or every run here would fail to start.
func (r *runnerCmd) appsMountWorks(ctx context.Context, dir, image string) error {
	probe := filepath.Join(dir, ".ros-probe")
	_ = os.Remove(probe)
	defer os.Remove(probe)
	if _, err := r.docker(ctx, nil, "run", "--rm", "--entrypoint", "sh", "--mount", "type=bind,src="+dir+",dst=/x",
		image, "-c", "touch /x/.ros-probe"); err != nil {
		return fmt.Errorf("Docker can't share %s with containers: %v", dir, err)
	}
	if fi, err := os.Lstat(probe); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("Docker didn't share %s with containers (add it to Docker's shared folders)", dir)
	}
	return nil
}
