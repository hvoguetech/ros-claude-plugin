package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func writeApp(t *testing.T, dir, folder, manifest string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, folder), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, folder, "ros-app.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeAppDocker plays Docker for `app`: `running` maps app containers up to their published host port.
func (h *harness) fakeAppDocker(running map[string]int) *[]dockerCall {
	calls := &[]dockerCall{}
	labels := map[string][2]string{} // container → ros.app, ros.app.service
	volumes := map[string]bool{}
	h.docker = func(env []string, args ...string) (string, error) {
		*calls = append(*calls, dockerCall{env, args})
		switch args[0] {
		case "info":
			return "29.0.0\n", nil
		case "volume":
			switch args[1] {
			case "inspect":
				if !volumes[args[2]] {
					return "", errors.New("Error: No such volume: " + args[2])
				}
			case "rm":
				delete(volumes, args[2])
			}
			return "", nil
		case "inspect":
			c := args[len(args)-1]
			p, ok := running[c]
			if !ok {
				return "", errNoContainer
			}
			f := strings.Join(args, " ")
			switch {
			case strings.Contains(f, "ros.app.port"):
				return fmt.Sprintf("%d\n", p), nil
			case strings.Contains(f, "ros.app.service") && strings.Contains(f, "State.Status"):
				return labels[c][0] + "|" + labels[c][1] + "|running\n", nil
			case strings.Contains(f, "ros.app.service"):
				return labels[c][0] + "|" + labels[c][1] + "\n", nil
			}
			return "running\n", nil
		case "ps":
			return "ghcr.io/hvoguetech/ros-box:deps-abc\n", nil
		case "run":
			name, port := "", 0
			for i, a := range args {
				if a == "--name" {
					name = args[i+1]
				}
				if a == "--label" && strings.HasPrefix(args[i+1], "ros.app.port=") {
					port, _ = strconv.Atoi(strings.TrimPrefix(args[i+1], "ros.app.port="))
				}
			}
			for i, a := range args {
				if a == "--label" && strings.HasPrefix(args[i+1], "ros.app=") {
					l := labels[name]
					l[0] = strings.TrimPrefix(args[i+1], "ros.app=")
					labels[name] = l
				}
				if a == "--label" && strings.HasPrefix(args[i+1], "ros.app.service=") {
					l := labels[name]
					l[1] = strings.TrimPrefix(args[i+1], "ros.app.service=")
					labels[name] = l
				}
				if a == "--mount" && strings.HasPrefix(args[i+1], "type=volume,src=") {
					volumes[strings.SplitN(strings.TrimPrefix(args[i+1], "type=volume,src="), ",", 2)[0]] = true
				}
			}
			if h.allocated[port] {
				return "", errors.New("Bind for 127.0.0.1:" + strconv.Itoa(port) + " failed: port is already allocated")
			}
			running[name] = port
		case "rm", "stop":
			delete(running, args[len(args)-1])
		}
		return "", nil
	}
	return calls
}

func TestAppUpRunsOnLoopbackWithOnlyItsFolder(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "todo", `{"name":"todo","port":3000,"install":"npm install","start":"npm run dev"}`)
	old := portFree
	portFree = func(p int) bool { return p != 3000 } // 3000 is taken on this machine
	defer func() { portFree = old }()
	running := map[string]int{}
	calls := h.fakeAppDocker(running)

	code, out, _ := h.run("", "app", "up", "todo", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var v map[string]any
	_ = json.Unmarshal([]byte(out), &v)
	if v["url"] != "http://localhost:3001" {
		t.Fatalf("url = %v", v["url"])
	}
	real, _ := filepath.EvalSymlinks(dir)
	line := strings.Join((*calls)[index(*calls, "run")].args, " ")
	for _, want := range []string{"-p 127.0.0.1:3001:3000", "--mount type=bind,src=" + real + ",dst=/ros-apps", "-w /ros-apps/todo",
		"--network ros-apps ", "no-new-privileges", "ghcr.io/hvoguetech/ros-box:deps-abc",
		"(npm install) && mkdir -p .ros", "exec npm run dev", "--name ros-app-todo", "ros.app.port=3001"} {
		if !strings.Contains(line, want) {
			t.Fatalf("run args missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "docker.sock") || strings.Contains(line, "0.0.0.0:") || strings.Contains(line, "dst=/app,") {
		t.Fatalf("app container gets more than its folder: %s", line)
	}
	if _, err := os.Lstat(filepath.Join(dir, "todo", ".ros-port")); err == nil {
		t.Fatal("nothing should be written into the app's folder")
	}
	// up again keeps its port (free again once its old container is removed)
	portFree = func(p int) bool { return true }
	h.run("", "app", "up", "todo", "--json")
	if running["ros-app-todo"] != 3001 {
		t.Fatalf("second up didn't keep port 3001: %v", running)
	}
	// taken between the check and the start: retried on the next port
	h.allocated = map[int]bool{3001: true}
	code, out, _ = h.run("", "app", "up", "todo", "--json")
	if code != 0 || running["ros-app-todo"] == 3001 {
		t.Fatalf("no retry on an allocated port: %d %s %v", code, out, running)
	}
}

func TestAppRefusesLinks(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	h.fakeAppDocker(map[string]int{})
	elsewhere := t.TempDir()
	writeApp(t, elsewhere, "secret", `{"name":"linked","port":3000,"start":"x"}`)
	if err := os.Symlink(filepath.Join(elsewhere, "secret"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	// a real folder whose manifest is a link to a file elsewhere
	_ = os.MkdirAll(filepath.Join(dir, "sneaky"), 0o755)
	_ = os.Symlink(filepath.Join(elsewhere, "secret", "ros-app.json"), filepath.Join(dir, "sneaky", "ros-app.json"))
	for _, name := range []string{"linked", "sneaky"} {
		code, out, _ := h.run("", "app", "up", name, "--json")
		if code == 0 || !strings.Contains(out, `"bad_app"`) {
			t.Fatalf("%s: exit %d %s", name, code, out)
		}
	}
}

func TestAppRefusesBadManifests(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	h.fakeAppDocker(map[string]int{})
	writeApp(t, dir, "wrong", `{"name":"other","port":3000,"start":"x"}`)
	writeApp(t, dir, "noport", `{"name":"noport","start":"x"}`)
	for _, name := range []string{"wrong", "noport", "missing", "../etc"} {
		code, out, _ := h.run("", "app", "up", name, "--json")
		if code == 0 || !strings.Contains(out, `"error"`) {
			t.Fatalf("%s: exit %d %s", name, code, out)
		}
	}
}

func TestAppList(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "todo", `{"name":"todo","port":3000,"start":"x"}`)
	writeApp(t, dir, "blog", `{"name":"nope","port":3000,"start":"x"}`)
	_ = os.MkdirAll(filepath.Join(dir, "half-built"), 0o755)
	h.fakeAppDocker(map[string]int{"ros-app-todo": 3005})

	code, out, _ := h.run("", "app", "list", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var v struct{ Apps []appRow }
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Apps) != 2 || v.Apps[0].Name != "blog" || v.Apps[0].State != "broken" ||
		v.Apps[1].State != "running" || v.Apps[1].URL != "http://localhost:3005" {
		t.Fatalf("apps = %+v", v.Apps)
	}
}

func TestRunnerUpMountsTheAppsFolder(t *testing.T) {
	h := newHarness(t)
	h.signIn(3600e9)
	state := ""
	calls := h.fakeDocker(&state)
	code, out, _ := h.run("", "runner", "up", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	line := strings.Join((*calls)[index(*calls, "run")].args, " ")
	dir := h.env["ROS_APPS_DIR"]
	if !strings.Contains(line, "DOCKER_DEVBOX_EXTRA_ARGS=-v "+dir+":/ros-apps -e ROS_LOCAL_APPS=/ros-apps") {
		t.Fatalf("boxes don't get the apps folder: %s", line)
	}
	if !strings.Contains(out, `"model_credentials":[]`) {
		t.Fatalf("no credentials should print an empty list: %s", out)
	}
}

func TestAppsDirRefusesSpaces(t *testing.T) {
	h := newHarness(t)
	h.env["ROS_APPS_DIR"] = filepath.Join(t.TempDir(), "ROS Apps")
	if _, err := (&App{Getenv: func(k string) string { return h.env[k] }}).appsDir(); err == nil {
		t.Fatal("a path with a space was accepted")
	}
}

func TestRunnerUpLeavesOutAMountDockerCantShare(t *testing.T) {
	h := newHarness(t)
	h.signIn(3600e9)
	state := ""
	calls := h.fakeDocker(&state)
	inner := h.docker
	h.docker = func(env []string, args ...string) (string, error) {
		if len(args) > 1 && args[1] == "--rm" {
			return "", nil // the container ran, but the file never showed up here (folder not shared)
		}
		return inner(env, args...)
	}
	code, out, _ := h.run("", "runner", "up")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if strings.Contains(strings.Join(find(*calls, "run").args, " "), "/ros-apps") {
		t.Fatal("a mount Docker can't share was given to the boxes")
	}
	if !strings.Contains(out, "Apps won't be saved on this machine") {
		t.Fatalf("no warning: %s", out)
	}
}

func TestReadSmallFileRefusesLinksAndDevices(t *testing.T) {
	d := t.TempDir()
	ok := filepath.Join(d, "ok.json")
	_ = os.WriteFile(ok, []byte(`{}`), 0o644)
	if b, err := readSmallFile(ok, 64); err != nil || string(b) != "{}" {
		t.Fatalf("plain file: %q %v", b, err)
	}
	link := filepath.Join(d, "link.json")
	_ = os.Symlink("/dev/zero", link)
	if _, err := readSmallFile(link, 64); err == nil {
		t.Fatal("followed a link")
	}
	big := filepath.Join(d, "big.json")
	_ = os.WriteFile(big, make([]byte, 100), 0o644)
	if _, err := readSmallFile(big, 64); err == nil {
		t.Fatal("read past the limit")
	}
	fifo := filepath.Join(d, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err == nil {
		if _, err := readSmallFile(fifo, 64); err == nil {
			t.Fatal("read a FIFO")
		}
	}
}

// runsOf are the `docker run` calls (not the mount probe) for container name.
func runsOf(calls []dockerCall, name string) []dockerCall {
	out := []dockerCall{}
	for _, c := range calls {
		if c.args[0] == "run" && strings.Contains(strings.Join(c.args, " "), "--name "+name+" ") {
			out = append(out, c)
		}
	}
	return out
}

func TestAppWithADatabaseAndCacheGetsThemOnItsOwnNetworkWithNoSecretOnTheCommandLine(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"node server.js","services":["postgres","redis"],"env":["STRIPE_KEY"]}`)
	running := map[string]int{}
	calls := h.fakeAppDocker(running)

	code, out, _ := h.run("", "app", "up", "shop", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if !strings.Contains(out, `"missing_env":["STRIPE_KEY"]`) {
		t.Fatalf("missing setting not reported: %s", out)
	}
	pg := runsOf(*calls, "ros-svc-shop_postgres")
	rd := runsOf(*calls, "ros-svc-shop_redis")
	app := runsOf(*calls, "ros-app-shop")
	if len(pg) != 1 || len(rd) != 1 || len(app) != 1 {
		t.Fatalf("runs: pg %d redis %d app %d", len(pg), len(rd), len(app))
	}
	pgLine := strings.Join(pg[0].args, " ")
	for _, want := range []string{"--network ros-appnet-shop", "--network-alias postgres", "src=ros-svc-shop_postgres,dst=/var/lib/postgresql/data",
		"-e POSTGRES_PASSWORD", "postgres:16-alpine", "no-new-privileges"} {
		if !strings.Contains(pgLine, want) {
			t.Fatalf("postgres args missing %q: %s", want, pgLine)
		}
	}
	if strings.Contains(pgLine, " -p ") {
		t.Fatalf("the database must not be published on the machine: %s", pgLine)
	}
	var pw string
	for _, kv := range pg[0].env {
		if strings.HasPrefix(kv, "POSTGRES_PASSWORD=") {
			pw = strings.TrimPrefix(kv, "POSTGRES_PASSWORD=")
		}
	}
	if len(pw) < 32 {
		t.Fatalf("no generated password: %v", pg[0].env)
	}
	appLine := strings.Join(app[0].args, " ")
	if !strings.Contains(appLine, "-e DATABASE_URL") || !strings.Contains(appLine, "-e REDIS_URL") || !strings.Contains(appLine, "--network ros-appnet-shop") {
		t.Fatalf("app args: %s", appLine)
	}
	for _, c := range *calls {
		if strings.Contains(strings.Join(c.args, " "), pw) {
			t.Fatalf("the password is on a command line: %v", c.args)
		}
	}
	if !strings.Contains(strings.Join(app[0].env, " "), "DATABASE_URL=postgres://app:"+pw+"@postgres:5432/app") {
		t.Fatalf("app env: %v", app[0].env)
	}
	// up again: the database keeps its password and container (not created twice)
	h.run("", "app", "up", "shop", "--json")
	if n := len(runsOf(*calls, "ros-svc-shop_postgres")); n != 1 {
		t.Fatalf("postgres created %d times", n)
	}
	app2 := runsOf(*calls, "ros-app-shop")
	if !strings.Contains(strings.Join(app2[len(app2)-1].env, " "), "postgres://app:"+pw+"@") {
		t.Fatal("the password changed between starts")
	}
}

func TestAppSettingsAreReadFromStdinKeptPrivateAndPassedByName(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"node server.js","env":["STRIPE_KEY","OTHER"]}`)
	running := map[string]int{}
	calls := h.fakeAppDocker(running)

	code, out, _ := h.run("sk_live_secret\n", "app", "env", "shop", "set", "STRIPE_KEY", "--json")
	if code != 0 || !strings.Contains(out, `{"name":"STRIPE_KEY","set":true,"declared":true}`) || strings.Contains(out, "sk_live") {
		t.Fatalf("set: %d %s", code, out)
	}
	d, _ := appState("shop", false)
	fi, err := os.Stat(filepath.Join(d, "secrets.env"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file: %v %v", fi, err)
	}
	if di, _ := os.Stat(d); di.Mode().Perm() != 0o700 {
		t.Fatalf("state folder mode %v", di.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "shop", "secrets.env")); err == nil {
		t.Fatal("a secret must never be in the app's folder (agents write there)")
	}
	for _, bad := range []string{"PORT", "DATABASE_URL", "lower", "PATH"} {
		if code, out, _ := h.run("x", "app", "env", "shop", "set", bad, "--json"); code == 0 || !strings.Contains(out, "bad_key") {
			t.Fatalf("%s accepted: %s", bad, out)
		}
	}
	code, out, _ = h.run("", "app", "up", "shop", "--json")
	if code != 0 || !strings.Contains(out, `"missing_env":["OTHER"]`) {
		t.Fatalf("up: %s", out)
	}
	app := runsOf(*calls, "ros-app-shop")[0]
	if !strings.Contains(strings.Join(app.args, " "), "-e STRIPE_KEY") || strings.Contains(strings.Join(app.args, " "), "sk_live") {
		t.Fatalf("args: %v", app.args)
	}
	if !strings.Contains(strings.Join(app.env, " "), "STRIPE_KEY=sk_live_secret") {
		t.Fatalf("env: %v", app.env)
	}
	if code, out, _ := h.run("", "app", "env", "shop", "unset", "STRIPE_KEY", "--json"); code != 0 || !strings.Contains(out, `{"name":"STRIPE_KEY","set":false,"declared":true}`) {
		t.Fatalf("unset: %s", out)
	}
}

func TestAppRefusesUnknownServicesAndReservedSettings(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	h.fakeAppDocker(map[string]int{})
	writeApp(t, dir, "a", `{"name":"a","port":3000,"start":"x","services":["mysql"]}`)
	writeApp(t, dir, "b", `{"name":"b","port":3000,"start":"x","env":["DATABASE_URL"]}`)
	writeApp(t, dir, "c", `{"name":"c","port":3000,"start":"x","services":["redis","redis"]}`)
	for _, name := range []string{"a", "b", "c"} {
		if code, out, _ := h.run("", "app", "up", name, "--json"); code == 0 || !strings.Contains(out, "bad_app") {
			t.Fatalf("%s: %d %s", name, code, out)
		}
	}
}

func TestAppRemoveKeepsDataUnlessAsked(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"x","services":["postgres"]}`)
	calls := h.fakeAppDocker(map[string]int{})
	h.run("", "app", "up", "shop", "--json")
	d, _ := appState("shop", false)
	before := len(*calls)
	h.run("", "app", "remove", "shop", "--json")
	for _, c := range (*calls)[before:] {
		if c.args[0] == "volume" {
			t.Fatalf("plain remove dropped data: %v", c.args)
		}
	}
	if _, err := os.Stat(d); err != nil {
		t.Fatal("plain remove dropped the state folder")
	}
	code, out, _ := h.run("", "app", "remove", "shop", "--data", "--json")
	if code != 0 || !strings.Contains(out, `"data_removed":true`) {
		t.Fatalf("remove --data: %s", out)
	}
	if _, err := os.Stat(d); err == nil {
		t.Fatal("state folder kept")
	}
	found := false
	for _, c := range *calls {
		if strings.Join(c.args, " ") == "volume rm ros-svc-shop_postgres" {
			found = true
		}
	}
	if !found {
		t.Fatal("the database volume wasn't removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "shop", "ros-app.json")); err != nil {
		t.Fatal("the app's folder must stay")
	}
}

func TestDepsHashFollowsTheDependencyFilesOnly(t *testing.T) {
	d := t.TempDir()
	m := AppManifest{Name: "x", Install: "npm ci", Deps: "node_modules"}
	_ = os.WriteFile(filepath.Join(d, "package.json"), []byte(`{"a":1}`), 0o644)
	_ = os.Mkdir(filepath.Join(d, "node_modules"), 0o755)
	if depsHash(d, AppManifest{Name: "x", Install: "pip install -r requirements.txt"}) != "" {
		t.Fatal("no deps folder named: install runs every time (it may install into the container)")
	}
	h1 := depsHash(d, m)
	if h1 == "" {
		t.Fatal("no hash")
	}
	_ = os.WriteFile(filepath.Join(d, "server.js"), []byte("code"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "node_modules", "package.json"), []byte("x"), 0o644)
	if depsHash(d, m) != h1 {
		t.Fatal("a code change, or the installed packages, must not re-run install")
	}
	_ = os.MkdirAll(filepath.Join(d, "web"), 0o755)
	_ = os.WriteFile(filepath.Join(d, "web", "package.json"), []byte(`{"b":1}`), 0o644)
	h2 := depsHash(d, m)
	if h2 == h1 {
		t.Fatal("a dependency file in a sub-folder must count")
	}
	_ = os.WriteFile(filepath.Join(d, "package.json"), []byte(`{"a":2}`), 0o644)
	if depsHash(d, m) == h2 {
		t.Fatal("a dependency change must re-run install")
	}
	if depsHash(d, AppManifest{Name: "x", Install: "npm ci && npm run build", Deps: "node_modules"}) == depsHash(d, m) {
		t.Fatal("a changed install command must re-run install")
	}
	h3 := depsHash(d, m)
	_ = os.Symlink("/etc/hosts", filepath.Join(d, "requirements.txt"))
	if depsHash(d, m) != h3 {
		t.Fatal("a link must not be followed")
	}
	if c := installThenStart(m); !strings.Contains(c, `[ ! -d 'node_modules' ] || `) {
		t.Fatalf("packages removed must mean install: %s", c)
	}
}

func TestServiceNamesNeverMatchAnApp(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "foo", `{"name":"foo","port":3000,"start":"x","services":["postgres"]}`)
	writeApp(t, dir, "foo-postgres", `{"name":"foo-postgres","port":3001,"start":"x"}`)
	writeApp(t, dir, "plain", `{"name":"plain","port":3002,"start":"x"}`)
	running := map[string]int{}
	calls := h.fakeAppDocker(running)
	if code, out, _ := h.run("", "app", "up", "foo", "--json"); code != 0 {
		t.Fatal(out)
	}
	if code, out, _ := h.run("", "app", "up", "foo-postgres", "--json"); code != 0 {
		t.Fatal(out)
	}
	if _, ok := running[serviceContainer("foo", "postgres")]; !ok {
		t.Fatal("starting foo-postgres removed foo's database")
	}
	h.run("", "app", "up", "plain", "--json")
	if l := strings.Join(runsOf(*calls, "ros-app-plain")[0].args, " "); !strings.Contains(l, "--network ros-apps ") {
		t.Fatalf("an app without services must share the apps network (no network per app): %s", l)
	}
	// a container with the service's name that isn't this app's is refused, not reused
	running["ros-svc-bar_postgres"] = 0
	writeApp(t, dir, "bar", `{"name":"bar","port":3003,"start":"x","services":["postgres"]}`)
	if code, out, _ := h.run("", "app", "up", "bar", "--json"); code == 0 || !strings.Contains(out, "isn't bar's postgres") {
		t.Fatalf("foreign container reused: %s", out)
	}
}

func TestDockerSettingNamesAreRefused(t *testing.T) {
	for _, k := range []string{"DOCKER_HOST", "HTTPS_PROXY", "DYLD_INSERT_LIBRARIES", "LD_PRELOAD", "SSL_CERT_FILE", "ROS_X", "PATH"} {
		if !isReservedEnv(k) {
			t.Fatal(k)
		}
	}
	if isReservedEnv("STRIPE_KEY") {
		t.Fatal("STRIPE_KEY")
	}
}

func TestLostDatabasePasswordIsAnErrorNotANewPassword(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"x","services":["postgres"]}`)
	h.fakeAppDocker(map[string]int{})
	if code, out, _ := h.run("", "app", "up", "shop", "--json"); code != 0 {
		t.Fatal(out)
	}
	d, _ := appState("shop", false)
	_ = os.Remove(filepath.Join(d, "postgres-password"))
	code, out, _ := h.run("", "app", "up", "shop", "--json")
	if code == 0 || !strings.Contains(out, "password") || !strings.Contains(out, "--data") {
		t.Fatalf("expected a lost-password error: %s", out)
	}
}

func TestInstallRunsOnlyWhenTheHashChanged(t *testing.T) {
	cmd := installThenStart(AppManifest{Install: "npm ci", Start: "npm start"})
	if !strings.Contains(cmd, `"$(cat .ros/installed 2>/dev/null)" != "$ROS_DEPS_HASH"`) || !strings.HasSuffix(cmd, "exec npm start") {
		t.Fatal(cmd)
	}
	if installThenStart(AppManifest{Start: "npm start"}) != "exec npm start" {
		t.Fatal("no install: just start")
	}
}

func TestAServiceTheAppNoLongerAsksForIsRemovedButItsDataKept(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"x","services":["postgres","redis"]}`)
	running := map[string]int{}
	calls := h.fakeAppDocker(running)
	h.run("", "app", "up", "shop", "--json")
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"x","services":["postgres"]}`)
	if code, out, _ := h.run("", "app", "up", "shop", "--json"); code != 0 {
		t.Fatal(out)
	}
	if _, ok := running["ros-svc-shop_redis"]; ok {
		t.Fatal("redis left running")
	}
	if _, ok := running["ros-svc-shop_postgres"]; !ok {
		t.Fatal("postgres removed")
	}
	for _, c := range *calls {
		if c.args[0] == "volume" && c.args[1] == "rm" {
			t.Fatalf("data dropped: %v", c.args)
		}
	}
}

func TestADockerHiccupNeverMakesANewDatabasePassword(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"x","services":["postgres"]}`)
	running := map[string]int{}
	h.fakeAppDocker(running)
	inner := h.docker
	h.docker = func(env []string, args ...string) (string, error) {
		if args[0] == "volume" && args[1] == "inspect" {
			return "", errors.New("Cannot connect to the Docker daemon")
		}
		return inner(env, args...)
	}
	code, out, _ := h.run("", "app", "up", "shop", "--json")
	if code == 0 || !strings.Contains(out, "couldn't check") {
		t.Fatalf("expected a refusal: %s", out)
	}
	d, _ := appState("shop", false)
	if _, err := os.Stat(filepath.Join(d, "postgres-password")); err == nil {
		t.Fatal("a password was made without knowing whether the database exists")
	}
}

func TestListingSettingsCreatesNothing(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	writeApp(t, dir, "shop", `{"name":"shop","port":3000,"start":"x","env":["K"]}`)
	h.fakeAppDocker(map[string]int{})
	h.run("", "app", "env", "shop", "--json")
	d, _ := appState("shop", false)
	if _, err := os.Stat(d); err == nil {
		t.Fatal("listing made the state folder")
	}
}
