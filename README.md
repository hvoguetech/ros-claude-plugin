# ROS for Claude Code

The `ros` Claude Code plugin and its helper CLI, `ros-local`. Together they connect your local Claude Code
sessions to ROS:

- **Memory.** Each session starts with what ROS remembers about you, the project and this repo. The
  `ros` MCP tools (`recall_memory`, `remember`, `ask_team_memory`, `search_knowledge_base`,
  `search_past_runs`) are available throughout the session.
- **Agents and workflows.** Ask Claude Code to run one of your team's ROS agents or workflows ("run the PRD
  review workflow on this file", "ask the release agent for the changelog"): it runs in ROS as you, and the
  answer and the files it produced come back into the session (`list_agents_and_workflows`, `run`,
  `run_result`). Needs the `runs:start` permission: run `ros-local login` again if you signed in before
  2026-11-18.
- **Skills.** The project's approved skills are synced into `.claude/skills/ros-*` in the repo. They are
  git-excluded and never committed.
- **Identity.** Sign-in uses a device code. The refresh token stays in your OS keychain. Connector
  credentials never leave ROS.

Local sessions are *assisted, not governed*. The plugin runs on your machine and you can turn it off.
Enforced guarantees stay on the ROS devbox.

## Install

1. Install the helper CLI. Use Homebrew (macOS, Linux):

   ```bash
   brew install hvoguetech/tap/ros-local
   ```

   Or use the install script. It verifies the SHA-256 checksum, and also the cosign signature when
   `cosign` is installed:

   ```bash
   curl -fsSL https://raw.githubusercontent.com/hvoguetech/ros-claude-plugin/main/install.sh | sh
   ```

2. Add the marketplace and install the plugin:

   ```bash
   claude plugin marketplace add hvoguetech/ros-claude-plugin
   claude plugin install ros@ros
   ```

   Claude Code doesn't auto-update third-party marketplaces by default. Turn on auto-update for the
   `ros` marketplace in `/plugin` → Marketplaces.

3. Sign in:

   ```bash
   ros-local login                                   # production
   ros-local login --url https://ros.example.com     # self-hosted or staging
   ```

   If you sign in to a URL other than production, also export `ROS_URL` with the same value wherever
   you start Claude Code, so the plugin's MCP server points there too:

   ```bash
   export ROS_URL=https://ros.example.com
   ```

4. In each repo, link it once. This is optional: the first session links it automatically.

   ```bash
   cd ~/src/payments-api
   ros-local link            # matches the git remote to a ROS project; --project <id> to choose
   ```

   Linking writes `.git/ros.json`, creates `.claude/skills/`, and adds the ROS skill paths to
   `.git/info/exclude`.

## Local traces

Every session is traced into ROS (Traces → Local) so you and your team can see what local Claude Code work
did: turns, tool calls, files touched, model calls and token use (API-equivalent cost).

- The hooks only append to `~/.ros/spool/<run>.jsonl` (no network, a few ms each). `ros-local flush` ships
  the spool in the background after each turn and at the end of the session; offline spans ship next time.
- **Turn it off:** `ros-local capture off` — nothing about your sessions leaves the machine; ROS memory, skills
  and tools keep working. The banner shows `traces off`. `ros-local capture metadata` turns it back on.
- **What is captured is your choice, capped by the project:** `metadata` (default) is names, durations,
  file paths and token counts only — no prompts, no code. `prompts` adds your prompts and the model's
  replies; `full` adds tool input/output. `ros-local capture <level>` shows what a level records and asks
  before raising it. Text is only written to the spool above `metadata`, and ROS scrubs secrets and enforces
  the project's ceiling. The session banner says when the project allows more than you share.
- **Session memory (if the project turns it on).** With *Retain from sessions* = ask, `/ros:remember-session`
  saves this session's turns (what you asked, what Claude answered) to your own ROS memory; with auto, new
  turns are saved after each one. Secrets are removed on your machine and again by ROS. It only ever writes
  to your memory, never the project's — ask ROS later "what did I do in payments-api last week?".
- **Sessions are shared with the project by default.** `/ros:private` makes the current session's trace
  visible to you only; `/ros:share` shares it again (also on the trace page). Admins can't override it.

## Every session

```text
ROS · project "Payments" · 14 skills (synced 2m ago) · memory: personal_agent · recalled 5
```

- `/ros:status` shows sign-in, link and sync state.
- `/ros:sync` syncs the project's skills now.
- If the banner says `ROS skills installed — run /reload-skills`, run `/reload-skills` once.
- If it says `ROS: signed out — run ros-local login`, do that.
- If it says the repo is linked to a project that is **unavailable** (deleted, no access, or the local
  agent turned off for it), run `ros-local link`. Until then the stale link isn't sent to ROS, so
  sessions and tools fall back to the project ROS resolves for you.
- `Local agent isn't enabled for your org/project` means an admin has to turn it on in the project's
  settings (Local agent).
- Below the minimum version ROS supports, the banner tells you to update the plugin or `ros-local`,
  and ROS stays off for that session.

**Synced skills** live in `.claude/skills/ros-<name>/`. `ros-local` only writes and removes the
directories it lists in `.claude/skills/.ros-manifest.json`. Your own skills are never touched. If you
edit a synced skill, the next sync warns you. When ROS publishes a new version, your edited copy is moved
to `.claude/skills/.ros-backup/` before it is replaced.

## Pick a cloud run up, or send your work to the cloud

**Cloud → laptop.** In ROS, open a run (My agents → Pick up, or the Live runs page) and copy the one-liner, or
pass the run's console URL:

```bash
ros-local pickup <run id>          # or: ros-local pickup "https://…&run=<id>"
```

It fetches the conversation's latest workspace snapshot (its files and repository working trees), unpacks it into
`~/ros/<run folder>` (`--dir` for elsewhere; a non-empty directory is refused unless `--force`), writes the briefing —
what the run was asked, what it is waiting on, its last report, the repositories and pull requests — to
`ROS-PICKUP.md`, records on the run that you picked it up (while the run is still live you become its driver, so its
questions come to you), and starts Claude Code in that directory with the briefing as the first message. The ros plugin
then gives that session the project's memory and skills as usual. `--no-claude` stops before starting Claude Code.
Archives are unpacked defensively: entries that would land outside the directory are refused.

**Laptop → cloud.** From a linked repository:

```bash
ros-local send --message "Goal … Done … Remaining … Gotchas …"
```

or `/ros:send [instruction]` inside Claude Code, which writes the hand-off note from the session and runs the same
command. Uncommitted changes are committed on a new `ros/handoff-<time>` branch (`--branch` to name it), the branch is
pushed with your own git credentials, and a task is created on the repo's ROS project with the branch and your note; the
agent continues from that branch on the warm devbox and its questions and result land in your ROS inbox. `--no-push`
skips the commit and push when the branch is already on the remote. Needs the `tasks:write` scope (granted at sign-in)
and the right to create tasks in the project.

## Use the project's model key (model gateway)

By default Claude Code uses your own model login. When a project admin sets **Settings → Local agent → Model
access** to *Through ROS*, Claude Code can call the model through ROS instead: the project's API key pays, and the
key never reaches your machine. Your machine only ever holds a token that lasts ten minutes.

```bash
cd your-repo                 # a repo linked to that project (ros-local link)
ros-local gateway setup      # writes .claude/settings.local.json for this repo (kept out of git)
claude                       # /status shows the gateway
ros-local gateway off        # back to your own login
```

`gateway setup` sets Claude Code's `apiKeyHelper` to `ros-local model-token` and `ANTHROPIC_BASE_URL` to ROS's
gateway, after checking with ROS that the project allows it. `--global` does the same for every session on this
machine (`~/.claude/settings.json`). While it is on, your saved Claude login isn't used for those sessions, and
Remote Control and voice dictation are unavailable (they need that login). Spend counts toward the project and the
team's cap; ROS can restrict which models are allowed. If you signed this device in before model access existed,
run `ros-local login` again.

## `ros-local` commands

| Command | What it does |
|---|---|
| `ros-local login [--url URL] [--project ID] [--no-browser]` | Sign in with a device code and store the refresh token in the OS keychain (or `~/.ros/credentials.json`, mode 0600, where there is no keychain). |
| `ros-local link [--project ID]` | Link the current repo to a ROS project. |
| `ros-local sync` | Sync the project's skills into this repo. |
| `ros-local status` | Show sign-in, link and sync state. |
| `ros-local logout` | Forget this device's tokens. To revoke the device everywhere, use Settings → Devices in ROS. |
| `ros-local pickup <run id or console URL> [--dir DIR] [--no-claude] [--force]` | Continue a cloud run on this machine: unpack its workspace snapshot (or clone its repositories) into `~/ros/<run folder>`, save the briefing as `ROS-PICKUP.md`, record the pickup on the run, and start Claude Code there with the briefing as the first message. |
| `ros-local send --message "…" [--title T] [--branch B] [--no-push] [--project ID]` | Hand this repo's work to a cloud agent: commits uncommitted changes on a new `ros/handoff-<time>` branch, pushes it with your git credentials, and creates a task on the repo's ROS project with your note. `/ros:send` in Claude Code writes the note for you. |
| `ros-local attention [--since CURSOR] [--json]` | What waits on you across your local-agent projects, what is running, and (since the cursor of the previous answer) your notifications: your tasks finishing or failing, agent PRs on your tasks, reviews asked of you. The ROS desktop app's menu bar calls it with `--json`, so the device's tokens never leave ros-local. |
| `ros-local gateway [setup\|off\|status] [--global] [--force]` | Call models through ROS with the project's key (see above). `setup` refuses to replace an `apiKeyHelper` it didn't write unless `--force`; `off` only removes what `setup` wrote. |
| `ros-local mcp-headers --project-dir DIR` | Used by the plugin: prints the MCP auth and project headers. |
| `ros-local model-token [--project-dir DIR]` | Used by Claude Code (`apiKeyHelper`): prints a short-lived model token and nothing else. |
| `ros-local hook session-start` / `session-end` | Used by the plugin's hooks. |

State lives in `~/.ros/` (override with `ROS_HOME`).

## How it works

- **SessionStart** runs `ros-local hook session-start`. It opens a local session in ROS
  (`POST /v1/local/sessions`), syncs skills if the manifest changed (an ETag check), and gives Claude the
  recalled memory. The recalled memory is capped below Claude Code's 10,000-character hook limit.
- **MCP**: `.mcp.json` points at `/v1/mcp/me`. Its `headersHelper` runs `ros-local mcp-headers` on every
  connection. The helper prints a fresh access token (refreshed well before expiry) and the repo's
  project as `X-ROS-Project`.
- **SessionEnd** runs `ros-local hook session-end`. It hands the "end session" call to a detached
  process and returns immediately, because Claude Code gives this hook about 1.5 s.
- **Hooks never download or run anything else.** If `ros-local` isn't installed, the plugin's launcher
  (`plugins/ros/bin/ros-local`) prints install instructions and the session starts normally.

## Develop

```bash
cd cli
go test -race ./...          # unit tests, against an in-process fake ROS backend
go vet ./...
go build -o ros-local .
```

Plugin checks:

```bash
claude plugin validate --strict .
claude plugin validate --strict plugins/ros
python3 scripts/check_plugin.py
```

Release: push a `v<semver>` tag. `.github/workflows/release.yml` runs GoReleaser
(`.goreleaser.yaml`). It builds macOS and Linux binaries for amd64 and arm64, publishes `checksums.txt`
with a keyless cosign signature bundle, and updates the formula in `hvoguetech/homebrew-tap`. Keep the
version in `.claude-plugin/marketplace.json` and `plugins/ros/.claude-plugin/plugin.json` in step with
the tag.

To dry-run a release locally:

```bash
goreleaser release --snapshot --clean --skip=sign,publish
```
