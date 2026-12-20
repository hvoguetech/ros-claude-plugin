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
	"PGUSER": true, "PGPASSWORD": true, "PGDATABASE": true, "PATH": true, "HOME": true, "ROS_DEPS_HASH": true}

const maxAppEnv = 30

// depFiles are the files whose change means the app's install must run again.
var depFiles = []string{"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml",
	"bun.lockb", "requirements.txt", "pyproject.toml", "poetry.lock", "uv.lock", "Pipfile.lock", "Gemfile.lock", "go.sum"}

func appNetwork(name string) string            { return "ros-app-" + name }
func serviceContainer(name, svc string) string { return "ros-app-" + name + "-" + svc }
func serviceVolume(name, svc string) string    { return "ros-app-" + name + "-" + svc }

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
	if len(m.Env) > maxAppEnv {
		return fmt.Errorf("%s/ros-app.json declares more than %d settings", m.Name, maxAppEnv)
	}
	for _, e := range m.Env {
		if !envName.MatchString(e) || reservedEnv[e] {
			return fmt.Errorf("%s/ros-app.json declares %q: a setting is UPPER_CASE and not one ros-local sets itself", m.Name, e)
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
		if ok && envName.MatchString(k) && !reservedEnv[k] {
			out[k] = v
		}
	}
	return out, nil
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
	tmp := filepath.Join(d, ".secrets.env.tmp")
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(d, "secrets.env"))
}

// dbPassword is the app's Postgres password, made once and kept in its state folder.
func dbPassword(name string) (string, error) {
	d, err := appState(name, true)
	if err != nil {
		return "", err
	}
	p := filepath.Join(d, "postgres-password")
	if b, err := readSmallFile(p, 256); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b)), nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	pw := hex.EncodeToString(raw)
	if err := os.WriteFile(p, []byte(pw+"\n"), 0o600); err != nil {
		return "", err
	}
	return pw, nil
}

// depsHash fingerprints the app's dependency files (read without following links), "" when it has none.
func depsHash(folder string) string {
	h := sha256.New()
	any := false
	for _, f := range depFiles {
		b, err := readSmallFile(filepath.Join(folder, f), 16<<20)
		if err != nil {
			continue
		}
		any = true
		fmt.Fprintf(h, "%s\x00%d\x00", f, len(b))
		h.Write(b)
	}
	if !any {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// installThenStart runs install only when the dependency files changed since the last install that worked (a marker
// in the app's .ros folder), then the start command.
func installThenStart(m AppManifest) string {
	start := "exec " + m.Start
	if strings.TrimSpace(m.Install) == "" {
		return start
	}
	return `if [ -z "$ROS_DEPS_HASH" ] || [ "$(cat .ros/installed 2>/dev/null)" != "$ROS_DEPS_HASH" ]; then ` +
		"(" + m.Install + `) && mkdir -p .ros && printf %s "$ROS_DEPS_HASH" > .ros/installed || exit 1; fi; ` + start
}

// startServices makes the app's network and starts the services it asked for (creating them the first time); it
// returns the environment the app gets for them, NAME=VALUE (passed to docker by name, never on its command line).
func (r *runnerCmd) startServices(ctx context.Context, name string, services []string) ([]string, error) {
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
			pw, err := dbPassword(name)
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
		if out, err := r.docker(ctx, nil, "inspect", "--format", "{{.State.Status}}", c); err == nil {
			if strings.TrimSpace(out) != "running" {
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

// stopServices stops (or removes) the app's service containers; removing also drops its network.
func (r *runnerCmd) stopServices(ctx context.Context, name string, remove bool) {
	for svc := range appServices {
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

// dropData deletes the app's service volumes and its state folder (secrets, database password). The folder stays.
func (r *runnerCmd) dropData(ctx context.Context, name string) {
	for svc := range appServices {
		_, _ = r.docker(ctx, nil, "volume", "rm", "-f", serviceVolume(name, svc))
	}
	if d, err := appState(name, false); err == nil {
		_ = os.RemoveAll(d)
	}
}

// appEnv is `ros-local app env <name> [set KEY | unset KEY]`: the settings an app declared and which are filled in.
// A value is read from standard input, never from the command line (it would show in the process list).
func (r *runnerCmd) appEnv(dir, name string, args []string) int {
	m, err := readManifest(dir, name)
	if err != nil {
		return r.fail("bad_app", err.Error())
	}
	vals, err := readSecrets(name)
	if err != nil {
		return r.fail("secrets_unreadable", err.Error())
	}
	if len(args) >= 2 && (args[0] == "set" || args[0] == "unset") {
		key := args[1]
		if !envName.MatchString(key) || reservedEnv[key] {
			return r.fail("bad_key", fmt.Sprintf("%q isn't a setting name (UPPER_CASE, not one ros-local sets)", key))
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
