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
	// Download first: registering rotates the token, so a failed download must not leave the machine without a runner.
	_, image, err := c.RunnerShow(ctx)
	if err != nil {
		return r.apiFail(err)
	}
	if !validImage(image) {
		return r.fail("unavailable", fmt.Sprintf("ROS named a runner image this version won't start (%q); update ros-local", image))
	}
	if !r.json {
		fmt.Fprintf(r.a.Stdout, "Downloading the runner (%s) …\n", image)
	}
	if _, err := r.docker(ctx, nil, "pull", image); err != nil {
		return r.fail("docker_failed", "could not download the runner: "+err.Error())
	}
	reg, err := c.RunnerRegister(ctx, machineName(name), r.label(ctx))
	if err != nil {
		return r.apiFail(err)
	}
	if reg.Token == "" {
		return r.fail("unavailable", "ROS did not return a runner token; is it up to date?")
	}
	if reg.Image != "" && reg.Image != image && validImage(reg.Image) {
		image = reg.Image // changed in between: start what ROS wants now
		if _, err := r.docker(ctx, nil, "pull", image); err != nil {
			return r.fail("docker_failed", "could not download the runner: "+err.Error())
		}
	}
	if !r.json {
		fmt.Fprintf(r.a.Stdout, "Registered %s as %s. Starting the runner …\n", reg.Name, reg.Provider)
	}
	_, _ = r.docker(ctx, nil, "rm", "-f", RunnerContainer) // the previous one, with the old token
	// The token and the model credentials go to `docker` through its own environment and reach the container by
	// name (-e NAME): never on the command line, where other processes on this machine could read them.
	env := []string{"ROS_RUNNER_TOKEN=" + reg.Token}
	args := []string{"run", "-d", "--name", RunnerContainer, "--restart", "unless-stopped",
		"--label", "ros.runner=" + reg.ID,
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "ROS_CLOUD_URL=" + cloud, "-e", "ROS_RUNNER_TOKEN",
		"-e", "DOCKER_DEVBOX_NAME_INFIX=" + infix(reg.ID)}
	passed := []string{}
	var boxArgs []string
	for _, k := range modelEnv {
		if v := r.a.Getenv(k); v != "" {
			env = append(env, k+"="+v)
			args = append(args, "-e", k)
			passed = append(passed, k)
			boxArgs = append(boxArgs, "-e", k)
		}
	}
	// New apps a run builds land in ~/ros-apps on this machine (spec §4.8, R6): every box gets it at /ros-apps.
	appsNote := ""
	if dir, err := r.a.appsDir(); err != nil {
		appsNote = "\nApps won't be saved on this machine: " + err.Error()
	} else if err := r.appsMountWorks(ctx, dir, image); err != nil {
		appsNote = "\nApps won't be saved on this machine: " + err.Error()
	} else {
		boxArgs = append(boxArgs, "-v", dir+":"+BoxAppsDir, "-e", "ROS_LOCAL_APPS="+BoxAppsDir, "-e", "ROS_LOCAL_APPS_HOST="+dir)
	}
	if len(boxArgs) > 0 {
		// the runner splits this on spaces: appsDir refuses a path with any
		args = append(args, "-e", "DOCKER_DEVBOX_EXTRA_ARGS="+strings.Join(boxArgs, " "))
	}
	args = append(args, image)
	if _, err := r.docker(ctx, env, args...); err != nil {
		return r.fail("docker_failed", "could not start the runner: "+err.Error())
	}
	online := r.waitOnline(ctx, c, 90*time.Second)
	text := fmt.Sprintf("The runner is running. ROS can now place your own runs on %s (%s).", reg.Name, reg.Provider)
	if !online {
		text = "The runner started but hasn't reached ROS yet (the first start downloads a few GB). Check with `ros-local runner status`."
	}
	text += appsNote
	if len(passed) == 0 {
		text += "\nNo model credentials were set (ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN): runs here that call a model will fail."
	}
	return r.out(map[string]any{"ok": true, "runner": reg.ID, "provider": reg.Provider, "name": reg.Name,
		"image": image, "online": online, "model_credentials": passed}, text)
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

var imageRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(:[0-9]+)?(/[a-z0-9][a-z0-9._-]*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)

// validImage: a plain image reference (never an option), from a registry host with a path. The runner gets this
// machine's Docker socket, so only a well-formed name is started.
func validImage(ref string) bool {
	return ref != "" && !strings.HasPrefix(ref, "-") && imageRef.MatchString(ref)
}

// label is the runner id the current container was started for (its ros.runner label), or "".
func (r *runnerCmd) label(ctx context.Context) string {
	out, err := r.docker(ctx, nil, "inspect", "--format", `{{index .Config.Labels "ros.runner"}}`, RunnerContainer)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// boxes are the run boxes this machine's runner started (ros-devbox-<infix>-…, label ros.devbox=1).
func (r *runnerCmd) boxes(ctx context.Context, runnerID string) []string {
	if runnerID == "" {
		return nil
	}
	out, err := r.docker(ctx, nil, "ps", "-a", "--filter", "label=ros.devbox=1",
		"--filter", "name=^ros-devbox-"+infix(runnerID)+"-", "--format", "{{.Names}}")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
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
	boxes := r.boxes(ctx, r.label(ctx))
	if had {
		if _, err := r.docker(ctx, nil, "rm", "-f", RunnerContainer); err != nil {
			return r.fail("docker_failed", err.Error())
		}
	}
	if len(boxes) > 0 { // stopped, not removed: their files stay, and the runner starts them again when needed
		_, _ = r.docker(ctx, nil, append([]string{"stop"}, boxes...)...)
	}
	text := "The runner is stopped. Runs placed on this machine wait until `ros-local runner up`."
	if !had {
		text = "The runner wasn't running."
	}
	return r.out(map[string]any{"ok": true, "stopped": had, "boxes_stopped": len(boxes)}, text)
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
	_, c, code, ok := r.client(ctx)
	if !ok {
		return code
	}
	left := r.dockerReady(ctx) != ""
	removedBoxes := 0
	if !left && r.container(ctx) != "" {
		boxes := r.boxes(ctx, r.label(ctx))
		if _, err := r.docker(ctx, nil, "rm", "-f", RunnerContainer); err != nil {
			return r.fail("docker_failed", err.Error())
		}
		if len(boxes) > 0 {
			if _, err := r.docker(ctx, nil, append([]string{"rm", "-f"}, boxes...)...); err == nil {
				removedBoxes = len(boxes)
			}
		}
	}
	if err := c.RunnerRemove(ctx); err != nil {
		return r.apiFail(err)
	}
	text := "This machine is no longer a runner: ROS won't place runs here."
	if left {
		text += "\nDocker isn't running, so the runner container is still on this machine: once Docker is up, run " +
			"`ros-local runner down` (it can't reach ROS any more either way)."
	}
	return r.out(map[string]any{"ok": true, "removed": true, "container_left": left, "boxes_removed": removedBoxes}, text)
}
