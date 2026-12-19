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
	h.docker = func(env []string, args ...string) (string, error) {
		*calls = append(*calls, dockerCall{env, args})
		switch args[0] {
		case "info":
			return "29.0.0\n", nil
		case "inspect":
			p, ok := running[args[len(args)-1]]
			if !ok {
				return "", errNoContainer
			}
			if strings.Contains(strings.Join(args, " "), "ros.app.port") {
				return fmt.Sprintf("%d\n", p), nil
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
		"--network ros-apps", "no-new-privileges", "ghcr.io/hvoguetech/ros-box:deps-abc",
		"npm install && exec npm run dev", "--name ros-app-todo", "ros.app.port=3001"} {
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
