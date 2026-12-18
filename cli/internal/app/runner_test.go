package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type dockerCall struct {
	env  []string
	args []string
}

// fakeDocker plays a running Docker; `state` is the runner container's status ("" = none).
func (h *harness) fakeDocker(state *string) *[]dockerCall {
	calls := &[]dockerCall{}
	h.docker = func(env []string, args ...string) (string, error) {
		*calls = append(*calls, dockerCall{env, args})
		switch args[0] {
		case "info":
			return "29.0.0\n", nil
		case "inspect":
			if *state == "" {
				return "", errNoContainer
			}
			return *state + "\n", nil
		case "run":
			*state = "running"
		case "rm":
			*state = ""
		}
		return "", nil
	}
	return calls
}

var errNoContainer = errors.New("Error: No such object: ros-runner")

func find(calls []dockerCall, cmd string) *dockerCall {
	for i := range calls {
		if calls[i].args[0] == cmd {
			return &calls[i]
		}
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
