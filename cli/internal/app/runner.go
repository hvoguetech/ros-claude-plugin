package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/hvoguetech/ros-claude-plugin/cli/internal/api"
	"github.com/hvoguetech/ros-claude-plugin/cli/internal/auth"
)

// RunnerContainer is the container `ros-local runner up` starts: one per machine.
const RunnerContainer = "ros-runner"

// modelEnv are the model credentials this machine's runs may use (the runner is registered with local keys: the
// project's keys never come here). Each one set in ros-local's environment is passed to the runner and from there
// to every box, by name only, so no value appears on a command line.
var modelEnv = []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", "OPENROUTER_API_KEY"}

// runner manages this machine as its person's ROS runner (ros desktop spec §4.7, R2): ROS places the person's own
// runs here and they execute in Docker boxes on this machine, with this machine's model credentials.
//
//	up      register this device (or re-register: a new token for the same runner) and (re)start the container
//	down    stop the container; the runner stays registered and runs placed on it wait for it
//	status  the container and what ROS sees
//	remove  stop it and unregister: ROS stops placing runs here
//
// With --json every answer is one JSON object on stdout, errors as {"error": code, "detail": …} with exit code 1.
func (a *App) runner(args []string) int {
	sub := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := a.flags("runner " + sub)
	name := fs.String("name", "", "the machine's name in ROS (default: this computer's name)")
	asJSON := fs.Bool("json", false, "machine-readable output (for the desktop app)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	r := &runnerCmd{a: a, json: *asJSON}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	switch sub {
	case "up":
		return r.up(ctx, *name)
	case "down":
		return r.down(ctx)
	case "status":
		return r.status(ctx)
	case "remove":
		return r.remove(ctx)
	}
	return r.fail("usage", "usage: ros-local runner [up|down|status|remove]")
}

type runnerCmd struct {
	a    *App
	json bool
}

func (r *runnerCmd) out(v map[string]any, text string) int {
	if r.json {
		b, _ := json.Marshal(v)
		fmt.Fprintln(r.a.Stdout, string(b))
	} else {
		fmt.Fprintln(r.a.Stdout, text)
	}
	return 0
}

func (r *runnerCmd) fail(code, detail string) int {
	if r.json {
		b, _ := json.Marshal(map[string]string{"error": code, "detail": detail})
		fmt.Fprintln(r.a.Stdout, string(b))
		return 1
	}
	return r.a.errorf("%s", detail)
}

// client is the signed-in API client, or the error answer already written.
func (r *runnerCmd) client(ctx context.Context) (string, *api.Client, int, bool) {
	cfg, c, err := r.a.signedInClient(ctx)
	switch {
	case errors.Is(err, auth.ErrSignedOut):
		return "", nil, r.fail("signed_out", "not signed in — run `ros-local login`"), false
	case errors.Is(err, auth.ErrLocalAgentDisabled):
		return "", nil, r.fail("local_agent_disabled", auth.LocalAgentDisabledMsg), false
	case err != nil:
		return "", nil, r.fail("unavailable", err.Error()), false
	}
	return cfg.URL, c, 0, true
}

func (r *runnerCmd) apiFail(err error) int {
	switch {
	case api.HasCode(err, api.CodeLocalAgentDisabled):
		return r.fail("local_agent_disabled", auth.LocalAgentDisabledMsg)
	case api.IsStatus(err, 401):
		return r.fail("signed_out", "ROS refused this device's sign-in — run `ros-local login`")
	case api.IsStatus(err, 403):
		return r.fail("no_permission", "this sign-in may not run agents here (it needs runs:start, and you need to be able "+
			"to run agents in the workspace) — run `ros-local login`: "+err.Error())
	}
	return r.fail("unavailable", err.Error())
}

func (r *runnerCmd) docker(ctx context.Context, env []string, args ...string) (string, error) {
	if r.a.Docker != nil {
		return r.a.Docker(ctx, env, args...)
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// dockerReady says why Docker can't be used, or "".
func (r *runnerCmd) dockerReady(ctx context.Context) string {
	if r.a.Docker == nil {
		if _, err := exec.LookPath("docker"); err != nil {
			return "Docker isn't installed: install Docker Desktop, OrbStack or Colima, start it, and run this again"
		}
	}
	if _, err := r.docker(ctx, nil, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return "Docker isn't running: start Docker Desktop (or OrbStack / Colima) and run this again"
	}
	return ""
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// infix is the short runner id in its boxes' names (ros-devbox-<infix>-<hash>), so two machines never share a box id.
func infix(id string) string {
	s := notSlug.ReplaceAllString(strings.ToLower(id), "")
	if len(s) > 8 {
		s = s[:8]
	}
	if s == "" {
		s = "runner"
	}
	return s
}

func machineName(given string) string {
	if strings.TrimSpace(given) != "" {
		return strings.TrimSpace(given)
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return strings.TrimSuffix(h, ".local")
	}
	return "My machine"
}

func (r *runnerCmd) up(ctx context.Context, name string) int {
	if why := r.dockerReady(ctx); why != "" {
		return r.fail("docker_unavailable", why)
	}
	cloud, c, code, ok := r.client(ctx)
	if !ok {
		return code
	}
	reg, err := c.RunnerRegister(ctx, machineName(name))
	if err != nil {
		return r.apiFail(err)
	}
	if reg.Image == "" || reg.Token == "" {
		return r.fail("unavailable", "ROS did not say which runner to start; is it up to date?")
	}
	if !r.json {
		fmt.Fprintf(r.a.Stdout, "Registered %s as %s. Starting the runner (%s) …\n", reg.Name, reg.Provider, reg.Image)
	}
	_, _ = r.docker(ctx, nil, "rm", "-f", RunnerContainer) // a previous one, with the old token
	if _, err := r.docker(ctx, nil, "pull", reg.Image); err != nil {
		return r.fail("docker_failed", "could not download the runner: "+err.Error())
	}
	// The token and the model credentials go to `docker` through its own environment and reach the container by
	// name (-e NAME): never on the command line, where other processes on this machine could read them.
	env := []string{"ROS_RUNNER_TOKEN=" + reg.Token}
	args := []string{"run", "-d", "--name", RunnerContainer, "--restart", "unless-stopped",
		"--label", "ros.runner=" + reg.ID,
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "ROS_CLOUD_URL=" + cloud, "-e", "ROS_RUNNER_TOKEN",
		"-e", "DOCKER_DEVBOX_NAME_INFIX=" + infix(reg.ID)}
	var passed []string
	for _, k := range modelEnv {
		if v := r.a.Getenv(k); v != "" {
			env = append(env, k+"="+v)
			args = append(args, "-e", k)
			passed = append(passed, k)
		}
	}
	if len(passed) > 0 {
		args = append(args, "-e", "DOCKER_DEVBOX_EXTRA_ARGS=-e "+strings.Join(passed, " -e "))
	}
	args = append(args, reg.Image)
	if _, err := r.docker(ctx, env, args...); err != nil {
		return r.fail("docker_failed", "could not start the runner: "+err.Error())
	}
	online := r.waitOnline(ctx, c, 90*time.Second)
	text := fmt.Sprintf("The runner is running. ROS can now place your own runs on %s (%s).", reg.Name, reg.Provider)
	if !online {
		text = "The runner started but hasn't reached ROS yet (the first start downloads a few GB). Check with `ros-local runner status`."
	}
	if len(passed) == 0 {
		text += "\nNo model credentials were set (ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN): runs here that call a model will fail."
	}
	return r.out(map[string]any{"ok": true, "runner": reg.ID, "provider": reg.Provider, "name": reg.Name,
		"image": reg.Image, "online": online, "model_credentials": passed}, text)
}

func (r *runnerCmd) waitOnline(ctx context.Context, c *api.Client, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if run, _, err := c.RunnerShow(ctx); err == nil && run != nil && run.Online {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(r.pollEvery()):
		}
	}
	return false
}

func (r *runnerCmd) pollEvery() time.Duration {
	if r.a.Docker != nil { // tests
		return 10 * time.Millisecond
	}
	return 3 * time.Second
}

// container is the runner container's state ("running", "exited", …) or "" when there is none.
func (r *runnerCmd) container(ctx context.Context) string {
	out, err := r.docker(ctx, nil, "inspect", "--format", "{{.State.Status}}", RunnerContainer)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func (r *runnerCmd) down(ctx context.Context) int {
	if why := r.dockerReady(ctx); why != "" {
		return r.fail("docker_unavailable", why)
	}
	had := r.container(ctx) != ""
	if had {
		if _, err := r.docker(ctx, nil, "rm", "-f", RunnerContainer); err != nil {
			return r.fail("docker_failed", err.Error())
		}
	}
	text := "The runner is stopped. Runs placed on this machine wait until `ros-local runner up`."
	if !had {
		text = "The runner wasn't running."
	}
	return r.out(map[string]any{"ok": true, "stopped": had}, text)
}

func (r *runnerCmd) status(ctx context.Context) int {
	state := ""
	if r.dockerReady(ctx) == "" {
		state = r.container(ctx)
	}
	_, c, code, ok := r.client(ctx)
	if !ok {
		return code
	}
	run, image, err := c.RunnerShow(ctx)
	if err != nil {
		return r.apiFail(err)
	}
	v := map[string]any{"container": state, "image": image, "registered": run != nil}
	var text string
	switch {
	case run == nil:
		text = "This machine isn't a runner. Start one with `ros-local runner up`."
	default:
		v["runner"], v["provider"], v["name"], v["online"] = run.ID, run.Provider, run.Name, run.Online
		seen := "not reaching ROS"
		if run.Online {
			seen = "connected to ROS"
		}
		cont := state
		if cont == "" {
			cont = "not started"
		}
		text = fmt.Sprintf("%s (%s): container %s, %s.", run.Name, run.Provider, cont, seen)
	}
	return r.out(v, text)
}

func (r *runnerCmd) remove(ctx context.Context) int {
	if r.dockerReady(ctx) == "" && r.container(ctx) != "" {
		if _, err := r.docker(ctx, nil, "rm", "-f", RunnerContainer); err != nil {
			return r.fail("docker_failed", err.Error())
		}
	}
	_, c, code, ok := r.client(ctx)
	if !ok {
		return code
	}
	if err := c.RunnerRemove(ctx); err != nil {
		return r.apiFail(err)
	}
	return r.out(map[string]any{"ok": true, "removed": true},
		"This machine is no longer a runner: ROS won't place runs here.")
}
