package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hvoguetech/ros-claude-plugin/cli/internal/api"
	"github.com/hvoguetech/ros-claude-plugin/cli/internal/auth"
)

// attention prints what the ROS desktop app's menu bar shows (GET /v1/local/attention, ros desktop spec §4.4):
// how much waits on you, what is running, and — since --since, the cursor of the previous answer — your
// notifications (your tasks finishing or failing, agent PRs on your tasks, reviews asked of you).
//
// The desktop app calls `ros-local attention --json` so the device's tokens stay with ros-local (spec D4): it never
// reads them. With --json the answer is always one JSON object on stdout: the server's, plus "ros_url", or
// {"error": "signed_out" | "local_agent_disabled" | "unavailable", "detail": "…"} with exit code 1.
func (a *App) attention(args []string) int {
	fs := a.flags("attention")
	since := fs.String("since", "", "cursor from the previous answer: only notifications after it (default: none, just counts)")
	asJSON := fs.Bool("json", false, "machine-readable output (for the desktop app)")
	if fs.Parse(args) != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fail := func(code, detail string) int {
		if *asJSON {
			b, _ := json.Marshal(map[string]string{"error": code, "detail": detail})
			fmt.Fprintln(a.Stdout, string(b))
			return 1
		}
		return a.errorf("%s", detail)
	}
	cfg, c, err := a.signedInClient(ctx)
	if errors.Is(err, auth.ErrSignedOut) {
		return fail("signed_out", "not signed in — run `ros-local login`")
	}
	if err != nil {
		return fail("unavailable", err.Error())
	}
	out, err := c.Attention(ctx, *since)
	switch {
	case api.HasCode(err, api.CodeLocalAgentDisabled):
		return fail("local_agent_disabled", auth.LocalAgentDisabledMsg)
	case api.IsStatus(err, 401):
		return fail("signed_out", "ROS refused this device's sign-in — run `ros-local login`")
	case err != nil:
		return fail("unavailable", err.Error())
	}
	out["ros_url"] = cfg.URL
	if *asJSON {
		b, _ := json.Marshal(out)
		fmt.Fprintln(a.Stdout, string(b))
		return 0
	}
	fmt.Fprintf(a.Stdout, "Needs you:  %v\nRunning:    %v\n", out["needs_you"], out["running"])
	if evs, _ := out["events"].([]any); len(evs) > 0 {
		fmt.Fprintln(a.Stdout, "Since then:")
		for _, e := range evs {
			if m, ok := e.(map[string]any); ok {
				fmt.Fprintf(a.Stdout, "  %-17v %v\n", m["kind"], m["title"])
			}
		}
	}
	return 0
}
