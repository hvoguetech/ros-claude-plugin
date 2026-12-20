package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/hvoguetech/ros-claude-plugin/cli/internal/config"
)

// What an app can ask for besides itself (ros desktop spec §4.9, R7): a database and a cache, run next to it on its
// own Docker network, never published on the machine, their data in Docker volumes that outlive the containers.
var appServices = map[string]struct {
	Image, Data string
	Port        int
}{
	"postgres": {Image: "postgres:16-alpine", Data: "/var/lib/postgresql/data", Port: 5432},
	"redis":    {Image: "redis:7-alpine", Data: "/data", Port: 6379},
}

// envName is a setting an app may declare (ros-app.json "env"): the person fills the value in, never the agent.
var envName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// reservedEnv are set by ros-local itself; an app can't declare or override them.
var reservedEnv = map[string]bool{"PORT": true, "DATABASE_URL": true, "REDIS_URL": true, "PGHOST": true, "PGPORT": true,
	"PGUSER": true, "PGPASSWORD": true, "PGDATABASE": true, "PATH": true, "HOME": true, "ROS_DEPS_HASH": true,
	"TMPDIR": true, "NO_PROXY": true, "ALL_PROXY": true, "SHELL": true, "USER": true}

// isReservedEnv: ros-local's own names, and names the docker program itself reads (values reach the app through
// docker's own environment, so DOCKER_HOST or HTTPS_PROXY would change where and how docker runs).
func isReservedEnv(k string) bool {
	if reservedEnv[k] || strings.HasSuffix(k, "_PROXY") {
		return true
	}
	for _, p := range []string{"DOCKER_", "BUILDKIT_", "COMPOSE_", "DYLD_", "LD_", "SSL_CERT_", "ROS_"} {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

const maxAppEnv = 30

// depFiles are the files whose change means the app's install must run again.
var depFiles = map[string]bool{"package.json": true, "package-lock.json": true, "npm-shrinkwrap.json": true,
	"yarn.lock": true, "pnpm-lock.yaml": true, "bun.lockb": true, "requirements.txt": true, "pyproject.toml": true,
	"poetry.lock": true, "uv.lock": true, "Pipfile": true, "Pipfile.lock": true, "Gemfile.lock": true, "go.sum": true}

// depsSkip are folders depsHash doesn't look in (installed packages, build output, history).
var depsSkip = map[string]bool{"node_modules": true, ".venv": true, "venv": true, ".git": true, ".ros": true,
	"dist": true, "build": true, ".next": true, "__pycache__": true, "vendor": true}

// SharedAppsNetwork is the network apps without services run on, as before R7. Apps with a database or cache get one
// network each (made only for them: Docker has room for a few dozen networks).
const SharedAppsNetwork = "ros-apps"

// Service containers, volumes and networks carry a prefix no app container has ("ros-app-<name>"), and "_", which an
// app name can't contain, so no app's name can ever be another app's service.
func appNetwork(name string) string            { return "ros-appnet-" + name }
func serviceContainer(name, svc string) string { return "ros-svc-" + name + "_" + svc }
func serviceVolume(name, svc string) string    { return "ros-svc-" + name + "_" + svc }

func networkFor(m AppManifest) string {
	if len(m.Services) == 0 {
		return SharedAppsNetwork
	}
	return appNetwork(m.Name)
}

func checkServicesAndEnv(m AppManifest) error {
	seen := map[string]bool{}
	for _, s := range m.Services {
		if _, ok := appServices[s]; !ok {
			return fmt.Errorf("%s/ros-app.json asks for %q: only postgres and redis are available", m.Name, s)
		}
		if seen[s] {
			return fmt.Errorf("%s/ros-app.json lists %q twice", m.Name, s)
		}
		seen[s] = true
	}
	if m.Deps != "" {
		if strings.Contains(m.Deps, "/") || strings.HasPrefix(m.Deps, ".ros") || m.Deps == "." || m.Deps == ".." ||
			!regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`).MatchString(m.Deps) {
			return fmt.Errorf("%s/ros-app.json deps %q isn't a folder name in the app (e.g. node_modules, .venv)", m.Name, m.Deps)
		}
	}
	if len(m.Env) > maxAppEnv {
		return fmt.Errorf("%s/ros-app.json declares more than %d settings", m.Name, maxAppEnv)
	}
	for _, e := range m.Env {
		if !envName.MatchString(e) || isReservedEnv(e) {
			return fmt.Errorf("%s/ros-app.json declares %q: a setting is UPPER_CASE and not one ros-local or docker uses", m.Name, e)
		}
	}
	return nil
}

// appState is ~/.ros/apps/<name>: the app's secrets and its database password, outside the apps folder (agents write
// there; they never see these).
func appState(name string, create bool) (string, error) {
	if !appSlug.MatchString(name) {
		return "", fmt.Errorf("%q isn't an app name", name)
	}
	d := filepath.Join(config.Home(), "apps", name)
	if create {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
		_ = os.Chmod(d, 0o700)
	}
	return d, nil
}

// readSecrets is the app's settings file (KEY=VALUE per line), {} when there is none.
func readSecrets(name string) (map[string]string, error) {
	out := map[string]string{}
	d, err := appState(name, false)
	if err != nil {
		return out, err
	}
	b, err := readSmallFile(filepath.Join(d, "secrets.env"), 256<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(make([]byte, 64<<10), 256<<10)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if ok && envName.MatchString(k) && !isReservedEnv(k) {
			out[k] = v
		}
	}
	return out, nil
}

// lockState holds the app's state lock (one ros-local changes its settings at a time); call the returned func to free it.
func lockState(name string) (func(), error) {
	d, err := appState(name, true)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(d, ".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func writeSecrets(name string, vals map[string]string) error {
	d, err := appState(name, true)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, vals[k])
	}
	f, err := os.CreateTemp(d, ".secrets-*.tmp") // 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(d, "secrets.env")); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// dbPassword is the app's Postgres password, made once (with its database) and kept in its state folder. A database
// that exists without its password can't be opened, so that is an error with the way out, never a new password.
func (r *runnerCmd) dbPassword(ctx context.Context, name string) (string, error) {
	d, err := appState(name, true)
	if err != nil {
		return "", err
	}
	p := filepath.Join(d, "postgres-password")
	reset := fmt.Sprintf("ros-local app remove %s --data starts it again empty", name)
	b, err := readSmallFile(p, 256)
	if err == nil {
		if pw := strings.TrimSpace(string(b)); len(pw) >= 16 {
			return pw, nil
		}
		return "", fmt.Errorf("%s is damaged, so the database can't be opened (%s)", p, reset)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if _, err := r.docker(ctx, nil, "volume", "inspect", serviceVolume(name, "postgres")); err == nil {
		return "", fmt.Errorf("%s's database exists but its password (%s) is gone (%s)", name, p, reset)
	} else if !strings.Contains(strings.ToLower(err.Error()), "no such volume") {
		return "", fmt.Errorf("couldn't check %s's database: %v", name, err) // never a new password on a hiccup
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	pw := hex.EncodeToString(raw)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, fs.ErrExist) { // another ros-local is making it now: wait for it to be written
		for i := 0; i < 40; i++ {
			if b, err := readSmallFile(p, 256); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
				return strings.TrimSpace(string(b)), nil
			}
			time.Sleep(50 * time.Millisecond)
		}
		return r.dbPassword(ctx, name)
	}
	if err != nil {
		return "", err
	}
	_, werr := f.WriteString(pw + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(p)
		return "", werr
	}
	return pw, nil
}

// depsHash fingerprints what the app's install depends on: the install command, its deps folder and its dependency
// files up to three folders deep (read without following links). "" means install always runs: the manifest names no
// deps folder (the install may put packages in the container, which a restart throws away), or the app is too big
// to look through.
func depsHash(folder string, m AppManifest) string {
	if m.Deps == "" || strings.TrimSpace(m.Install) == "" {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "install\x00%s\x00deps\x00%s\x00", m.Install, m.Deps)
	seen := 0
	var walk func(rel string, depth int) bool
	walk = func(rel string, depth int) bool {
		entries, err := os.ReadDir(filepath.Join(folder, rel)) // sorted; DirEntry is lstat: links aren't followed
		if err != nil {
			return true
		}
		for _, e := range entries {
			if seen++; seen > 5000 {
				return false
			}
			p := filepath.Join(rel, e.Name())
			switch {
			case e.IsDir() && depth < 3 && !depsSkip[e.Name()] && e.Name() != m.Deps:
				if !walk(p, depth+1) {
					return false
				}
			case e.Type().IsRegular() && depFiles[e.Name()]:
				b, err := readSmallFile(filepath.Join(folder, p), 16<<20)
				if err != nil {
					return false
				}
				fmt.Fprintf(h, "%s\x00%d\x00", p, len(b))
				h.Write(b)
			}
		}
		return true
	}
	if !walk(".", 0) {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// installThenStart runs install only when what it depends on changed since the last install that worked (a marker in
// the app's .ros folder, only when the manifest names its deps folder), then the start command.
func installThenStart(m AppManifest) string {
	start := "exec " + m.Start
	if strings.TrimSpace(m.Install) == "" {
		return start
	}
	// The deps folder is checked where install fills it: packages removed (or never installed) mean install.
	gone := ""
	if m.Deps != "" {
		gone = `[ ! -d '` + m.Deps + `' ] || `
	}
	return `if [ -z "$ROS_DEPS_HASH" ] || ` + gone + `[ "$(cat .ros/installed 2>/dev/null)" != "$ROS_DEPS_HASH" ]; then ` +
		"(" + m.Install + `) && mkdir -p .ros && printf %s "$ROS_DEPS_HASH" > .ros/installed || exit 1; fi; ` + start
}

// startServices makes the app's network and starts the services it asked for (creating them the first time); it
// returns the environment the app gets for them, NAME=VALUE (passed to docker by name, never on its command line).
func (r *runnerCmd) startServices(ctx context.Context, name string, services []string) ([]string, error) {
	r.dropUnlisted(ctx, name, services)
	if len(services) == 0 {
		if _, err := r.docker(ctx, nil, "network", "create", SharedAppsNetwork); err != nil &&
			!strings.Contains(err.Error(), "already exists") {
			return nil, fmt.Errorf("couldn't make the apps network: %v", err)
		}
		return nil, nil
	}
	if _, err := r.docker(ctx, nil, "network", "create", "--label", "ros.app="+name, appNetwork(name)); err != nil &&
		!strings.Contains(err.Error(), "already exists") {
		return nil, fmt.Errorf("couldn't make %s's network: %v", name, err)
	}
	var env []string
	for _, svc := range services {
		spec := appServices[svc]
		c := serviceContainer(name, svc)
		var svcEnv []string
		args := []string{"run", "-d", "--name", c, "--label", "ros.app=" + name, "--label", "ros.app.service=" + svc,
			"--network", appNetwork(name), "--network-alias", svc,
			"--mount", "type=volume,src=" + serviceVolume(name, svc) + ",dst=" + spec.Data,
			"--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "512"}
		switch svc {
		case "postgres":
			pw, err := r.dbPassword(ctx, name)
			if err != nil {
				return nil, fmt.Errorf("couldn't keep %s's database password: %v", name, err)
			}
			svcEnv = []string{"POSTGRES_USER=app", "POSTGRES_DB=app", "POSTGRES_PASSWORD=" + pw}
			args = append(args, "-e", "POSTGRES_USER", "-e", "POSTGRES_DB", "-e", "POSTGRES_PASSWORD", spec.Image)
			env = append(env, "DATABASE_URL=postgres://app:"+pw+"@postgres:5432/app", "PGHOST=postgres", "PGPORT=5432",
				"PGUSER=app", "PGPASSWORD="+pw, "PGDATABASE=app")
		case "redis":
			args = append(args, spec.Image, "redis-server", "--appendonly", "yes")
			env = append(env, "REDIS_URL=redis://redis:6379")
		}
		if out, err := r.docker(ctx, nil, "inspect", "--format",
			`{{index .Config.Labels "ros.app"}}|{{index .Config.Labels "ros.app.service"}}|{{.State.Status}}`, c); err == nil {
			parts := strings.SplitN(strings.TrimSpace(out), "|", 3)
			if len(parts) != 3 || parts[0] != name || parts[1] != svc {
				return nil, fmt.Errorf("a container named %s exists but isn't %s's %s: remove it (docker rm -f %s)", c, name, svc, c)
			}
			if parts[2] != "running" {
				if _, err := r.docker(ctx, nil, "start", c); err != nil {
					return nil, fmt.Errorf("couldn't start %s's %s: %v", name, svc, err)
				}
			}
		} else if _, err := r.docker(ctx, svcEnv, args...); err != nil {
			return nil, fmt.Errorf("couldn't start %s's %s: %v", name, svc, err)
		}
	}
	for _, svc := range services {
		if svc == "postgres" {
			if err := r.waitPostgres(ctx, serviceContainer(name, svc)); err != nil {
				return nil, err
			}
		}
	}
	return env, nil
}

// waitPostgres waits until the database answers (the first start initialises it), at most a minute.
var postgresWait = 60 * time.Second

func (r *runnerCmd) waitPostgres(ctx context.Context, c string) error {
	deadline := time.Now().Add(postgresWait)
	for {
		if _, err := r.docker(ctx, nil, "exec", c, "pg_isready", "-U", "app", "-d", "app"); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the database (%s) didn't become ready within %s: see docker logs %s", c, postgresWait, c)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// dropUnlisted removes service containers the app no longer asks for (their data stays), and its own network when it
// asks for none: Docker has room for only a few dozen networks.
func (r *runnerCmd) dropUnlisted(ctx context.Context, name string, services []string) {
	want := map[string]bool{}
	for _, s := range services {
		want[s] = true
	}
	for svc := range appServices {
		if !want[svc] && r.isOurs(ctx, name, svc) {
			_, _ = r.docker(ctx, nil, "rm", "-f", serviceContainer(name, svc))
		}
	}
	if len(services) == 0 {
		if out, err := r.docker(ctx, nil, "network", "inspect", "--format", `{{index .Labels "ros.app"}}`, appNetwork(name)); err == nil &&
			strings.TrimSpace(out) == name {
			_, _ = r.docker(ctx, nil, "network", "rm", appNetwork(name))
		}
	}
}

func (r *runnerCmd) isOurs(ctx context.Context, name, svc string) bool {
	out, err := r.docker(ctx, nil, "inspect", "--format",
		`{{index .Config.Labels "ros.app"}}|{{index .Config.Labels "ros.app.service"}}`, serviceContainer(name, svc))
	return err == nil && strings.TrimSpace(out) == name+"|"+svc
}

// stopServices stops (or removes) the app's service containers; removing also drops its network.
func (r *runnerCmd) stopServices(ctx context.Context, name string, remove bool) {
	for svc := range appServices {
		if !r.isOurs(ctx, name, svc) {
			continue // none, or not this app's
		}
		if remove {
			_, _ = r.docker(ctx, nil, "rm", "-f", serviceContainer(name, svc))
		} else {
			_, _ = r.docker(ctx, nil, "stop", serviceContainer(name, svc))
		}
	}
	if remove {
		_, _ = r.docker(ctx, nil, "network", "rm", appNetwork(name))
	}
}

// dropData deletes the app's service volumes, then its state folder (secrets, database password) — only once the
// volumes are gone, so a database is never left without its password. The app's folder stays.
func (r *runnerCmd) dropData(ctx context.Context, name string) error {
	for svc := range appServices {
		if _, err := r.docker(ctx, nil, "volume", "rm", serviceVolume(name, svc)); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "no such volume") {
			return fmt.Errorf("couldn't delete %s's %s data: %v", name, svc, err)
		}
	}
	d, err := appState(name, false)
	if err != nil {
		return err
	}
	return os.RemoveAll(d)
}

// appEnv is `ros-local app env <name> [set KEY | unset KEY]`: the settings an app declared and which are filled in.
// A value is read from standard input, never from the command line (it would show in the process list).
func (r *runnerCmd) appEnv(dir, name string, args []string) int {
	m, err := readManifest(dir, name)
	if err != nil && len(args) >= 1 && args[0] == "set" {
		return r.fail("bad_app", err.Error())
	}
	if err != nil {
		m = AppManifest{Name: name} // still list or clear what is kept
	}
	if len(args) >= 2 && (args[0] == "set" || args[0] == "unset") { // a look changes nothing: no lock, no folder
		unlock, err := lockState(name)
		if err != nil {
			return r.fail("secrets_unwritable", err.Error())
		}
		defer unlock()
	}
	vals, err := readSecrets(name)
	if err != nil {
		return r.fail("secrets_unreadable", err.Error())
	}
	if len(args) >= 2 && (args[0] == "set" || args[0] == "unset") {
		key := args[1]
		if !envName.MatchString(key) || isReservedEnv(key) {
			return r.fail("bad_key", fmt.Sprintf("%q isn't a setting name (UPPER_CASE, not one ros-local or docker uses)", key))
		}
		if args[0] == "unset" {
			delete(vals, key)
		} else {
			b, err := readAllLimited(r.a.Stdin, 64<<10)
			if err != nil {
				return r.fail("bad_value", err.Error())
			}
			v := strings.TrimRight(string(b), "\r\n")
			if strings.ContainsAny(v, "\n\r\x00") {
				return r.fail("bad_value", "a value is one line")
			}
			vals[key] = v
		}
		if err := writeSecrets(name, vals); err != nil {
			return r.fail("secrets_unwritable", err.Error())
		}
	}
	type row struct {
		Name     string `json:"name"`
		Set      bool   `json:"set"`
		Declared bool   `json:"declared"`
	}
	rows := []row{}
	declared := map[string]bool{}
	for _, k := range m.Env {
		declared[k] = true
		_, set := vals[k]
		rows = append(rows, row{k, set, true})
	}
	for k := range vals {
		if !declared[k] {
			rows = append(rows, row{k, true, false})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	var b strings.Builder
	for _, x := range rows {
		state := "not set"
		if x.Set {
			state = "set"
		}
		fmt.Fprintf(&b, "%-32s %s\n", x.Name, state)
	}
	if len(rows) == 0 {
		b.WriteString(name + " declares no settings.\n")
	}
	return r.out(map[string]any{"ok": true, "name": name, "env": rows}, strings.TrimRight(b.String(), "\n"))
}

func readAllLimited(r io.Reader, max int64) ([]byte, error) {
	if r == nil {
		return nil, errors.New("nothing on standard input")
	}
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("the value is too long")
	}
	return b, nil
}

// missingEnv are the declared settings with no value yet.
func missingEnv(m AppManifest) []string {
	vals, _ := readSecrets(m.Name)
	miss := []string{}
	for _, k := range m.Env {
		if _, ok := vals[k]; !ok {
			miss = append(miss, k)
		}
	}
	return miss
}
