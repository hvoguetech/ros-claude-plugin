package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

// fakeAppDocker plays Docker for `app`: `running` is the set of app containers up.
func (h *harness) fakeAppDocker(running map[string]bool) *[]dockerCall {
	calls := &[]dockerCall{}
	h.docker = func(env []string, args ...string) (string, error) {
		*calls = append(*calls, dockerCall{env, args})
		switch args[0] {
		case "info":
			return "29.0.0\n", nil
		case "inspect":
			if running[args[len(args)-1]] {
				return "running\n", nil
			}
			return "", errNoContainer
		case "ps":
			return "ghcr.io/hvoguetech/ros-box:deps-abc\n", nil
		case "run":
			for i, a := range args {
				if a == "--name" {
					running[args[i+1]] = true
				}
			}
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
	calls := h.fakeAppDocker(map[string]bool{})

	code, out, _ := h.run("", "app", "up", "todo", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var v map[string]any
	_ = json.Unmarshal([]byte(out), &v)
	if v["url"] != "http://localhost:3001" {
		t.Fatalf("url = %v", v["url"])
	}
	run := (*calls)[index(*calls, "run")].args
	line := strings.Join(run, " ")
	for _, want := range []string{"-p 127.0.0.1:3001:3000", "-v " + filepath.Join(dir, "todo") + ":/app",
		"ghcr.io/hvoguetech/ros-box:deps-abc", "npm install && exec npm run dev", "--name ros-app-todo"} {
		if !strings.Contains(line, want) {
			t.Fatalf("run args missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "docker.sock") || strings.Contains(line, "0.0.0.0:") {
		t.Fatalf("app container gets more than its folder: %s", line)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "todo", ".ros-port")); strings.TrimSpace(string(b)) != "3001" {
		t.Fatalf(".ros-port = %q", b)
	}
	// up again keeps its port (now free again after its old container is removed)
	portFree = func(p int) bool { return true }
	h.run("", "app", "up", "todo", "--json")
	if !strings.Contains(strings.Join((*calls)[len(*calls)-1].args, " "), "127.0.0.1:3001:3000") {
		t.Fatal("second up didn't keep port 3001")
	}
}

func TestAppRefusesBadManifests(t *testing.T) {
	h := newHarness(t)
	dir := h.env["ROS_APPS_DIR"]
	h.fakeAppDocker(map[string]bool{})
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
	_ = os.WriteFile(filepath.Join(dir, "todo", ".ros-port"), []byte("3005\n"), 0o644)
	h.fakeAppDocker(map[string]bool{"ros-app-todo": true})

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
