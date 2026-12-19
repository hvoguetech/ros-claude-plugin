package app

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type dockerCall struct {
	env  []string
	args []string
}

// fakeDocker plays a running Docker; `state` is the runner container's status ("" = none). The container keeps the
// ros.runner label it was started with; `boxes` are the run boxes `ps` lists.
func (h *harness) fakeDocker(state *string) *[]dockerCall {
	calls := &[]dockerCall{}
	label := ""
	h.docker = func(env []string, args ...string) (string, error) {
		*calls = append(*calls, dockerCall{env, args})
		switch args[0] {
		case "info":
			return "29.0.0\n", nil
		case "inspect":
			if *state == "" {
				return "", errNoContainer
			}
			if strings.Contains(strings.Join(args, " "), "ros.runner") {
				return label + "\n", nil
			}
			return *state + "\n", nil
		case "ps":
			return h.boxes, nil
		case "pull":
			if h.pullFails {
				return "", errors.New("docker pull: network unreachable")
			}
		case "run":
			if probeMount(args) {
				return "", nil
			}
			*state = "running"
			for i, a := range args {
				if a == "--label" && strings.HasPrefix(args[i+1], "ros.runner=") {
					label = strings.TrimPrefix(args[i+1], "ros.runner=")
				}
			}
		case "rm":
			if args[len(args)-1] == RunnerContainer {
				*state = ""
			}
		}
		return "", nil
	}
	return calls
}

func index(calls []dockerCall, cmd string) int {
	for i := range calls {
		if calls[i].args[0] == cmd && !(cmd == "run" && len(calls[i].args) > 1 && calls[i].args[1] == "--rm") { // not the mount probe
			return i
		}
	}
	return -1
}

var errNoContainer = errors.New("Error: No such object: ros-runner")

func find(calls []dockerCall, cmd string) *dockerCall {
	if i := index(calls, cmd); i >= 0 {
		return &calls[i]
	}
	return nil
}

func TestRunnerUpRegistersThisMachineAndStartsTheRunnerWithoutPuttingSecretsOnTheCommandLine(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	h.env["ANTHROPIC_API_KEY"] = "sk-ant-secret"
	state := ""
	calls := h.fakeDocker(&state)

	code, out, errOut := h.run("", "runner", "up", "--name", "Marut's Mac", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %q", out)
	}
	if got["online"] != true || got["image"] != "ghcr.io/hvoguetech/ros-runner:test" || h.srv.Runner["name"] != "Marut's Mac" {
		t.Fatalf("answer: %v", got)
	}
	if find(*calls, "pull") == nil || find(*calls, "pull").args[1] != "ghcr.io/hvoguetech/ros-runner:test" {
		t.Fatalf("image not pulled: %v", *calls)
	}
	run := find(*calls, "run")
	argv := strings.Join(run.args, " ")
	for _, secret := range []string{"runner-token-1", "sk-ant-secret"} {
		if strings.Contains(argv, secret) {
			t.Fatalf("%q on the command line: %s", secret, argv)
		}
	}
	for _, want := range []string{"ROS_CLOUD_URL=" + h.srv.URL, "-e ROS_RUNNER_TOKEN ", "-e ANTHROPIC_API_KEY ",
		"DOCKER_DEVBOX_EXTRA_ARGS=-e ANTHROPIC_API_KEY", "DOCKER_DEVBOX_NAME_INFIX=0f1e2d3c", "/var/run/docker.sock:/var/run/docker.sock",
		"--restart unless-stopped"} {
		if !strings.Contains(argv+" ", want) {
			t.Fatalf("docker run lacks %q: %s", want, argv)
		}
	}
	env := strings.Join(run.env, "\n")
	if !strings.Contains(env, "ROS_RUNNER_TOKEN=runner-token-1") || !strings.Contains(env, "ANTHROPIC_API_KEY=sk-ant-secret") {
		t.Fatalf("secrets not handed to docker's environment: %v", run.env)
	}

	// again: the old container goes, a new token
	*calls = nil
	if code, _, _ := h.run("", "runner", "up"); code != 0 || h.srv.RunnerMints != 2 {
		t.Fatalf("second up: %d mints=%d", code, h.srv.RunnerMints)
	}
	if find(*calls, "rm") == nil || !strings.Contains(strings.Join(find(*calls, "run").env, " "), "runner-token-2") {
		t.Fatalf("second up should replace the container with the new token: %v", *calls)
	}
}

func TestRunnerDownStatusAndRemove(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	state := ""
	h.fakeDocker(&state)
	if code, out, _ := h.run("", "runner", "status"); code != 0 || !strings.Contains(out, "isn't a runner") {
		t.Fatalf("status before: %d %q", code, out)
	}
	if code, _, _ := h.run("", "runner", "up"); code != 0 {
		t.Fatal("up failed")
	}
	if code, out, _ := h.run("", "runner", "status", "--json"); code != 0 || !strings.Contains(out, `"container":"running"`) ||
		!strings.Contains(out, `"online":true`) {
		t.Fatalf("status: %d %q", code, out)
	}
	if code, out, _ := h.run("", "runner", "down"); code != 0 || state != "" || !strings.Contains(out, "wait") {
		t.Fatalf("down: %d %q state=%q", code, out, state)
	}
	if h.srv.Runner == nil {
		t.Fatal("down must not unregister")
	}
	if code, _, _ := h.run("", "runner", "remove"); code != 0 || h.srv.Runner != nil {
		t.Fatalf("remove: %d %v", code, h.srv.Runner)
	}
}

func TestRunnerUpSaysWhenDockerIsMissingOrSignedOut(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	code, out, _ := h.run("", "runner", "up", "--json") // the harness docker fails: not running
	if code != 1 || !strings.Contains(out, `"error":"docker_unavailable"`) {
		t.Fatalf("no docker: %d %q", code, out)
	}
	h2 := newHarness(t)
	state := ""
	h2.fakeDocker(&state)
	code, out, _ = h2.run("", "runner", "up", "--json")
	if code != 1 || !strings.Contains(out, `"error":"signed_out"`) {
		t.Fatalf("signed out: %d %q", code, out)
	}
}

func TestRunnerUpDownloadsBeforeItRegistersAndReplacesTheOldRunner(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	state := ""
	calls := h.fakeDocker(&state)
	if code, _, _ := h.run("", "runner", "up"); code != 0 {
		t.Fatal("first up failed")
	}
	first := h.srv.Runner["id"]

	// a failed download: nothing rotated, the running runner is left alone
	*calls = nil
	h.pullFails = true
	if code, _, _ := h.run("", "runner", "up", "--json"); code != 1 || h.srv.RunnerMints != 1 || state != "running" {
		t.Fatalf("failed pull must leave the runner: mints=%d state=%q", h.srv.RunnerMints, state)
	}
	if index(*calls, "rm") != -1 {
		t.Fatalf("removed the runner before the download worked: %v", *calls)
	}

	// again: the old container's runner is named for replacement; rm comes before run; only `run` gets secrets
	h.pullFails = false
	*calls = nil
	code, out, _ := h.run("", "runner", "up", "--json")
	if code != 0 || h.srv.RunnerReplaces != first {
		t.Fatalf("replaces not sent: %d %q %q", code, h.srv.RunnerReplaces, out)
	}
	if index(*calls, "pull") > index(*calls, "rm") || index(*calls, "rm") > index(*calls, "run") {
		t.Fatalf("order must be pull, rm, run: %v", *calls)
	}
	for i, c := range *calls {
		if c.args[0] != "run" && len(c.env) > 0 {
			t.Fatalf("call %d (%s) got the secrets' environment", i, c.args[0])
		}
	}
	if strings.Contains(out, "runner-token") {
		t.Fatalf("the token was printed: %s", out)
	}
}

func TestRunnerUpRefusesAnImageThatIsNotAPlainName(t *testing.T) {
	for _, bad := range []string{"--privileged", "ros-runner", "ghcr.io/x/y z", ""} {
		h := newHarness(t)
		h.signIn(time.Hour)
		h.srv.RunnerImage = bad
		if bad == "" {
			h.srv.RunnerImage = " "
		}
		state := ""
		calls := h.fakeDocker(&state)
		if code, _, _ := h.run("", "runner", "up", "--json"); code != 1 || index(*calls, "pull") != -1 {
			t.Fatalf("%q was started: %v", bad, *calls)
		}
	}
	if !validImage("ghcr.io/hvoguetech/ros-runner:709a7f70a408") || !validImage("localhost:5000/ros/runner@sha256:"+strings.Repeat("a", 64)) {
		t.Fatal("good names refused")
	}
}

func TestRunnerDownStopsItsBoxesAndRemoveDeletesThem(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	state := ""
	calls := h.fakeDocker(&state)
	h.run("", "runner", "up")
	h.boxes = "ros-devbox-0f1e2d3c-aaa\nros-devbox-0f1e2d3c-bbb\n"
	*calls = nil
	if code, out, _ := h.run("", "runner", "down", "--json"); code != 0 || !strings.Contains(out, `"boxes_stopped":2`) {
		t.Fatalf("down: %d %q", code, out)
	}
	if c := (*calls)[index(*calls, "stop")]; strings.Join(c.args, " ") != "stop ros-devbox-0f1e2d3c-aaa ros-devbox-0f1e2d3c-bbb" {
		t.Fatalf("boxes not stopped: %v", c.args)
	}
	ps := (*calls)[index(*calls, "ps")]
	if !strings.Contains(strings.Join(ps.args, " "), "name=^ros-devbox-0f1e2d3c-") {
		t.Fatalf("listed other runners' boxes: %v", ps.args)
	}
	h.run("", "runner", "up")
	*calls = nil
	if code, out, _ := h.run("", "runner", "remove", "--json"); code != 0 || !strings.Contains(out, `"boxes_removed":2`) {
		t.Fatalf("remove: %d %q", code, out)
	}
}

func TestRunnerRemoveWithDockerDownStillUnregistersAndSaysTheContainerIsLeft(t *testing.T) {
	h := newHarness(t)
	h.signIn(time.Hour)
	state := ""
	h.fakeDocker(&state)
	h.run("", "runner", "up")
	h.docker = nil // Docker stopped
	code, out, _ := h.run("", "runner", "remove", "--json")
	if code != 0 || !strings.Contains(out, `"container_left":true`) || h.srv.Runner != nil {
		t.Fatalf("remove: %d %q", code, out)
	}
}

// probeMount plays the apps-folder probe (`run --rm … touch /x/.ros-probe`): the file appears on the host, as when
// Docker shares the folder. Reports whether args were that probe.
func probeMount(args []string) bool {
	if len(args) < 2 || args[1] != "--rm" {
		return false
	}
	for i, a := range args {
		if a == "--mount" {
			for _, part := range strings.Split(args[i+1], ",") {
				if strings.HasPrefix(part, "src=") {
					_ = os.WriteFile(strings.TrimPrefix(part, "src=")+"/.ros-probe", nil, 0o644)
				}
			}
		}
	}
	return true
}
