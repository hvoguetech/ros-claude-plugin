package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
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
	Start   string `json:"start"`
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
	if strings.ContainsAny(dir, " \t\n") {
		return "", fmt.Errorf("the apps folder %q has a space in its path (set ROS_APPS_DIR to one without)", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func appContainer(name string) string { return "ros-app-" + name }

// readManifest reads <dir>/<name>/ros-app.json and checks it: the name matches its folder, the port is a port.
func readManifest(dir, name string) (AppManifest, error) {
	var m AppManifest
	if !appSlug.MatchString(name) {
		return m, fmt.Errorf("%q isn't an app name (lowercase letters, digits and dashes)", name)
	}
	b, err := os.ReadFile(filepath.Join(dir, name, "ros-app.json"))
	if err != nil {
		return m, fmt.Errorf("no app %q (no %s/ros-app.json)", name, name)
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
	return m, nil
}

// app manages the apps runs built on this machine:
//
//	list            every app in ~/ros-apps and whether it runs
//	up <name>       (re)start it on 127.0.0.1:<port>, picking up changes
//	down <name>     stop it
//	remove <name>   remove its container (the folder stays)
//	logs <name>     its last output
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
	if err := fs.Parse(args); err != nil {
		return 2
	}
	r := &runnerCmd{a: a, json: *asJSON}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if why := r.dockerReady(ctx); why != "" {
		return r.fail("docker_unavailable", why)
	}
	dir, err := a.appsDir()
	if err != nil {
		return r.fail("no_apps_dir", err.Error())
	}
	if sub == "list" {
		return r.appList(ctx, dir)
	}
	if name == "" {
		return r.fail("usage", "usage: ros-local app [list|up|down|remove|logs] <name>")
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
		return r.out(map[string]any{"ok": true, "name": name, "state": "stopped"}, name+" is stopped.")
	case "remove":
		if _, err := r.docker(ctx, nil, "rm", "-f", appContainer(name)); err != nil && !isNoContainer(err) {
			return r.fail("docker_failed", err.Error())
		}
		return r.out(map[string]any{"ok": true, "name": name, "removed": true},
			fmt.Sprintf("%s's container is removed; its folder %s stays.", name, filepath.Join(dir, name)))
	case "logs":
		out, err := r.docker(ctx, nil, "logs", "--tail", "200", appContainer(name))
		if err != nil {
			return r.fail("docker_failed", err.Error())
		}
		return r.out(map[string]any{"ok": true, "name": name, "logs": out}, strings.TrimRight(out, "\n"))
	}
	return r.fail("usage", "usage: ros-local app [list|up|down|remove|logs] <name>")
}

func isNoContainer(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "No such container") || strings.Contains(err.Error(), "No such object"))
}

type appRow struct {
	Name  string `json:"name"`
	Dir   string `json:"dir"`
	Port  int    `json:"port,omitempty"`
	URL   string `json:"url,omitempty"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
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
		if !e.IsDir() || !appSlug.MatchString(e.Name()) {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "ros-app.json")); err != nil {
			continue // a folder still being built, or not an app
		}
		row := appRow{Name: e.Name(), Dir: filepath.Join(dir, e.Name())}
		if _, err := readManifest(dir, e.Name()); err != nil {
			row.State, row.Error = "broken", err.Error()
		} else {
			row.State = r.appState(ctx, e.Name())
			if p := savedPort(dir, e.Name()); p > 0 && row.State == "running" {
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

func savedPort(dir, name string) int {
	b, err := os.ReadFile(filepath.Join(dir, name, ".ros-port"))
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(strings.TrimSpace(string(b)))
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

// hostPort keeps the app's last port when free, else its own port, else the next free one above it.
func hostPort(saved, want int) (int, error) {
	if saved > 0 && portFree(saved) {
		return saved, nil
	}
	for p := want; p < want+100 && p <= 65535; p++ {
		if portFree(p) {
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
	// stop the old one first: its port is then free to keep
	if _, err := r.docker(ctx, nil, "rm", "-f", appContainer(name)); err != nil && !isNoContainer(err) {
		return r.fail("docker_failed", err.Error())
	}
	hp, err := hostPort(savedPort(dir, name), m.Port)
	if err != nil {
		return r.fail("no_port", err.Error())
	}
	cmd := "exec " + m.Start
	if strings.TrimSpace(m.Install) != "" {
		cmd = m.Install + " && " + cmd
	}
	// Only the app's own folder, published on loopback only: no Docker socket, no other files, no credentials.
	args := []string{"run", "-d", "--init", "--name", appContainer(name), "--label", "ros.app=" + name,
		"-p", fmt.Sprintf("127.0.0.1:%d:%d", hp, m.Port),
		"-v", filepath.Join(dir, name) + ":/app", "-w", "/app",
		"-e", fmt.Sprintf("PORT=%d", m.Port),
		r.boxImage(ctx), "sh", "-c", cmd}
	if _, err := r.docker(ctx, nil, args...); err != nil {
		return r.fail("docker_failed", "could not start "+name+": "+err.Error())
	}
	_ = os.WriteFile(filepath.Join(dir, name, ".ros-port"), []byte(strconv.Itoa(hp)+"\n"), 0o644)
	url := fmt.Sprintf("http://localhost:%d", hp)
	return r.out(map[string]any{"ok": true, "name": name, "state": "running", "port": hp, "url": url},
		fmt.Sprintf("%s is starting at %s (logs: ros-local app logs %s).", name, url, name))
}
