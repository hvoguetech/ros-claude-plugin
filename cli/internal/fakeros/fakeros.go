// Package fakeros is an in-memory fake of the ROS backend surface ros-local uses (`/v1/oauth/*`,
// `/v1/local/*`), for tests. Its wire format follows the backend's routers/local.py, routers/local_auth.py
// and services/device_auth.py.
package fakeros

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"
)

// Skill is one server-side skill: files keyed `<name>/<path>`, in order.
type Skill struct {
	Name    string
	ID      string
	Version int
	Files   [][2]string // (path relative to the skill dir, content)
}

// Server is the fake. Fields may be changed between requests (under Mu).
type Server struct {
	*httptest.Server
	Mu sync.Mutex

	// device flow
	PendingPolls  int    // authorization_pending answers before approval
	SlowDownPolls int    // slow_down answers (sent first)
	DenyLogin     bool   // answer access_denied
	ProjectID     string // the project approved for the device
	DeviceID      string
	AccessTTL     int // seconds

	// refresh
	RefreshError  string // OAuth error to answer refreshes with ("" = succeed)
	RefreshCalls  int
	RotateRefresh bool          // issue a new refresh token on every refresh; a spent one is reuse
	RefreshDelay  time.Duration // slow refreshes (concurrency tests)
	ReuseDetected bool          // set when a spent refresh token was presented
	spentRefresh  map[string]bool
	liveRefresh   map[string]bool

	// local agent switches
	LocalAgentDisabled  bool              // 403 local_agent_disabled on /v1/local/* and device sign-in
	UnavailableProjects map[string]string // project id -> reason: project_unavailable on /sessions
	LegacyUnavailable   bool              // answer unavailable projects with a bare 404 (pre-code backend)
	NoProject           bool              // nothing resolves when no project is named: 404 no_project
	MinPluginVersion    string
	MinCLIVersion       string

	// /v1/local
	Projects       map[string]string // id → name
	Repos          map[string]string // repo key → project id
	Skills         []Skill
	Context        string
	SessionStatus  int // non-zero: answer POST /sessions with this status
	SessionDetail  string
	Sessions       []map[string]any            // bodies received
	Ended          []string                    // run ids ended
	Spans          map[string][]map[string]any // run id -> spans received (POST .../spans)
	SpanLevels     []string                    // capture_level of each spans batch
	SpansTooLate   bool                        // answer spans batches with skipped=too_late
	CaptureCeiling string                      // the project's capture_level on POST /sessions ("" = metadata)
	CapNotice      string                      // cap_notice on POST /sessions
	RetainMode     string                      // retain on POST /sessions and the answer to .../retain ("" = off)
	Retained       []map[string]any            // turns received on .../retain
	RetainExplicit []bool
	Visibility     map[string]string // run id -> project | private (POST .../visibility)
	ManifestCalls  int
	BundleCalls    [][]string
	LastAuth       string // Authorization header of the last /v1/local request
	issued         int
	validTokens    map[string]bool
	RefreshTokenID string

	// pick up / send (routers/local_pickup.py)
	Pickups     map[string]map[string]any // run id → GET /v1/local/runs/{id}/pickup body
	Artifacts   map[string][]byte         // artifact id → bytes
	PickupMarks []map[string]any          // POST /v1/local/runs/{id}/pickup bodies (+ "run_id")
	Tasks       []map[string]any          // POST /v1/local/tasks bodies

	// desktop app menu bar (GET /v1/local/attention)
	Attention      map[string]any // the answer ("" cursor gets it without events)
	AttentionCalls []string       // cursors received

	// this machine as a runner (/v1/local/runner)
	Runner         map[string]any // the device's runner; nil = none
	RunnerImage    string
	RunnerMints    int    // registrations (each a new token)
	RunnerReplaces string // the last registration's "replaces"

	// model gateway (POST /v1/local/model-token)
	ModelTokenError  string           // "" = succeed; model_access_own | no_provider_key | insufficient_scope
	ModelTokenBodies []map[string]any // bodies received
	GatewayModels    []string
}

// New starts a fake with one project and an empty skill set.
func New() *Server {
	s := &Server{
		ProjectID: "p1", DeviceID: "dev1", AccessTTL: 3600,
		Projects:     map[string]string{"p1": "Payments"},
		Repos:        map[string]string{},
		validTokens:  map[string]bool{},
		spentRefresh: map[string]bool{}, liveRefresh: map[string]bool{"refresh-1": true},
		UnavailableProjects: map[string]string{},
		Pickups:             map[string]map[string]any{}, Artifacts: map[string][]byte{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/oauth/device_authorization", s.deviceAuthorization)
	mux.HandleFunc("POST /v1/oauth/token", s.token)
	mux.HandleFunc("GET /v1/local/me", s.auth(s.me))
	mux.HandleFunc("POST /v1/local/sessions", s.auth(s.openSession))
	mux.HandleFunc("POST /v1/local/sessions/{id}/end", s.auth(s.endSession))
	mux.HandleFunc("POST /v1/local/sessions/{id}/spans", s.auth(s.spans))
	mux.HandleFunc("POST /v1/local/sessions/{id}/visibility", s.auth(s.setVisibility))
	mux.HandleFunc("POST /v1/local/sessions/{id}/retain", s.auth(s.retain))
	mux.HandleFunc("GET /v1/local/skills/manifest", s.auth(s.manifest))
	mux.HandleFunc("GET /v1/local/skills/bundle", s.auth(s.bundle))
	mux.HandleFunc("GET /v1/local/runs/{id}/pickup", s.auth(s.pickup))
	mux.HandleFunc("POST /v1/local/runs/{id}/pickup", s.auth(s.markPickup))
	mux.HandleFunc("GET /v1/local/artifacts/{id}", s.auth(s.artifact))
	mux.HandleFunc("POST /v1/local/tasks", s.auth(s.createTask))
	mux.HandleFunc("GET /v1/local/attention", s.auth(s.attention))
	mux.HandleFunc("POST /v1/local/runner", s.auth(s.runnerRegister))
	mux.HandleFunc("GET /v1/local/runner", s.auth(s.runnerShow))
	mux.HandleFunc("DELETE /v1/local/runner", s.auth(s.runnerRemove))
	mux.HandleFunc("POST /v1/local/model-token", s.auth(s.modelToken))
	s.Server = httptest.NewServer(mux)
	return s
}

// IssueToken mints a valid access token (as if from a previous login).
func (s *Server) IssueToken() string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.issueLocked()
}

func (s *Server) issueLocked() string {
	s.issued++
	t := fmt.Sprintf("access-%d", s.issued)
	s.validTokens[t] = true
	return t
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, code, desc string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code, "error_description": desc})
}

// structured is backend #440's error body for /v1/local/*: top-level {"error", "reason", "detail"}.
func structured(w http.ResponseWriter, status int, code, reason, detail string, extra ...string) {
	body := map[string]string{"error": code, "reason": reason, "detail": detail}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i]] = extra[i+1]
	}
	writeJSON(w, status, body)
}

// oauthDisabled is the same condition on the OAuth endpoints: 400 with error_description.
func oauthDisabled(w http.ResponseWriter) {
	writeJSON(w, 400, map[string]string{"error": "local_agent_disabled",
		"error_description": "the local agent is not enabled on this server", "reason": "server_disabled"})
}

func (s *Server) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if s.LocalAgentDisabled {
		oauthDisabled(w)
		return
	}
	if r.PostForm.Get("client_id") == "" {
		oauthError(w, "invalid_client", "client_id is required")
		return
	}
	writeJSON(w, 200, map[string]any{
		"device_code": "dc-1", "user_code": "BCDF-GHJK", "verification_uri": s.URL + "/device",
		"verification_uri_complete": s.URL + "/device?user_code=BCDF-GHJK", "expires_in": 600, "interval": 5,
	})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.Mu.Lock()
	defer s.Mu.Unlock()
	switch r.PostForm.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		if r.PostForm.Get("device_code") != "dc-1" {
			oauthError(w, "invalid_grant", "unknown device_code")
			return
		}
		if s.SlowDownPolls > 0 {
			s.SlowDownPolls--
			oauthError(w, "slow_down", "poll slower")
			return
		}
		if s.PendingPolls > 0 {
			s.PendingPolls--
			oauthError(w, "authorization_pending", "waiting")
			return
		}
		if s.DenyLogin {
			oauthError(w, "access_denied", "denied")
			return
		}
		s.RefreshTokenID = "refresh-1"
		writeJSON(w, 200, map[string]any{
			"access_token": s.issueLocked(), "token_type": "Bearer", "expires_in": s.AccessTTL,
			"refresh_token": s.RefreshTokenID, "scope": "local:session memory:read skills:read",
			"device_id": s.DeviceID, "project_id": s.ProjectID,
		})
	case "refresh_token":
		s.RefreshCalls++
		if s.LocalAgentDisabled {
			oauthDisabled(w) // nothing rotated: the client must keep its refresh token
			return
		}
		if s.RefreshDelay > 0 {
			s.Mu.Unlock()
			time.Sleep(s.RefreshDelay)
			s.Mu.Lock()
		}
		if s.RotateRefresh {
			rt := r.PostForm.Get("refresh_token")
			if s.spentRefresh[rt] {
				s.ReuseDetected = true
				for k := range s.liveRefresh { // reuse revokes the whole family
					delete(s.liveRefresh, k)
				}
				oauthError(w, "invalid_grant", "refresh token reuse detected; the device was signed out")
				return
			}
			if !s.liveRefresh[rt] {
				oauthError(w, "invalid_grant", "unknown refresh token")
				return
			}
			delete(s.liveRefresh, rt)
			s.spentRefresh[rt] = true
			next := fmt.Sprintf("refresh-r%d", s.RefreshCalls)
			s.liveRefresh[next] = true
			writeJSON(w, 200, map[string]any{"access_token": s.issueLocked(), "token_type": "Bearer",
				"expires_in": s.AccessTTL, "refresh_token": next, "scope": "local:session", "device_id": s.DeviceID})
			return
		}
		if s.RefreshError != "" {
			if s.RefreshError == "unauthorized" {
				writeJSON(w, 401, map[string]string{"detail": "not authenticated"})
				return
			}
			if s.RefreshError == "server_error" {
				writeJSON(w, 503, map[string]string{"detail": "unavailable"})
				return
			}
			oauthError(w, s.RefreshError, "refused")
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": s.issueLocked(), "token_type": "Bearer",
			"expires_in": s.AccessTTL, "scope": "local:session", "device_id": s.DeviceID})
	default:
		oauthError(w, "unsupported_grant_type", "")
	}
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.Mu.Lock()
		h := r.Header.Get("Authorization")
		s.LastAuth = h
		ok := strings.HasPrefix(h, "Bearer ") && s.validTokens[strings.TrimPrefix(h, "Bearer ")]
		s.Mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, 401, map[string]string{"detail": "invalid token"})
			return
		}
		s.Mu.Lock()
		disabled := s.LocalAgentDisabled
		s.Mu.Unlock()
		if disabled {
			structured(w, 403, "local_agent_disabled", "server_disabled", "The local agent is not enabled on this server.")
			return
		}
		next(w, r)
	}
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var projects []map[string]string
	for _, id := range sortedKeys(s.Projects) {
		projects = append(projects, map[string]string{"id": id, "name": s.Projects[id]})
	}
	var repos []map[string]string
	for _, k := range sortedKeys(s.Repos) {
		repos = append(repos, map[string]string{"repo": k, "project_id": s.Repos[k]})
	}
	def := ""
	if _, ok := s.Projects[s.ProjectID]; ok {
		def = s.ProjectID
	}
	writeJSON(w, 200, map[string]any{
		"user": map[string]string{"id": "u1", "email": "dev@example.com"}, "via": "device", "device_id": s.DeviceID,
		"scopes": []string{"local:session"}, "projects": projects, "default_project_id": def, "repos": repos,
	})
}

func (s *Server) openSession(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Sessions = append(s.Sessions, body)
	if s.SessionStatus != 0 {
		writeJSON(w, s.SessionStatus, map[string]string{"detail": s.SessionDetail})
		return
	}
	pid, _ := body["project_id"].(string)
	if reason, gone := s.UnavailableProjects[pid]; pid != "" && gone {
		if s.LegacyUnavailable {
			writeJSON(w, 404, map[string]string{"detail": "project not found"})
			return
		}
		status := 403 // archived, no_access, local_agent_disabled
		if reason == "not_found" || reason == "deleted" {
			status = 404
		}
		structured(w, status, "project_unavailable", reason,
			"Project "+pid+" is unavailable ("+reason+"). Run `ros-local link` to pick another.", "project", pid)
		return
	}
	if pid == "" && s.NoProject {
		writeJSON(w, 404, map[string]string{"error": "no_project",
			"detail": "No project was named and none could be resolved for you."})
		return
	}
	if pid == "" {
		pid = s.ProjectID
	}
	etag := s.etagLocked()
	writeJSON(w, 201, map[string]any{
		"run_id": fmt.Sprintf("run-%d", len(s.Sessions)), "thread_id": "t1", "project_id": pid,
		"project_name": s.Projects[pid], "reopened": false, "run_token": "rt", "expires_at": time.Now().Add(time.Hour),
		"context": s.Context, "recall": map[string]any{"profile": "personal_agent", "counts": map[string]int{},
			"dropped": 0, "item_ids": []string{"m1", "m2"}},
		"skills_manifest_etag": etag,
		"policy": map[string]any{"deny_paths": []string{}, "deny_commands": []string{}, "mcp_allowlist": []string{},
			"egress_allowlist": []string{}, "enforcement": "audit", "etag": `"p"`},
		"trace_url":          s.URL + "/traces/t1",
		"min_plugin_version": nullable(s.MinPluginVersion), "min_cli_version": nullable(s.MinCLIVersion),
		"capture_level": firstOr(s.CaptureCeiling, "metadata"), "cap_notice": nullable(s.CapNotice),
		"retain": firstOr(s.RetainMode, "off"), "visibility": firstOr(s.Visibility["run-"+fmt.Sprint(len(s.Sessions))], "project"),
	})
}

func firstOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (s *Server) retain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Turns    []map[string]any `json:"turns"`
		Explicit bool             `json:"explicit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Mu.Lock()
	defer s.Mu.Unlock()
	mode := firstOr(s.RetainMode, "off")
	if mode == "off" || (mode == "ask" && !body.Explicit) {
		skipped := "retain_off"
		if mode == "ask" {
			skipped = "ask_first"
		}
		writeJSON(w, 200, map[string]any{"saved": 0, "mode": mode, "skipped": skipped})
		return
	}
	s.Retained = append(s.Retained, body.Turns...)
	s.RetainExplicit = append(s.RetainExplicit, body.Explicit)
	writeJSON(w, 200, map[string]any{"saved": len(body.Turns), "mode": mode})
}

func (s *Server) setVisibility(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Visibility string `json:"visibility"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.Visibility == nil {
		s.Visibility = map[string]string{}
	}
	s.Visibility[r.PathValue("id")] = body.Visibility
	writeJSON(w, 200, map[string]any{"run_id": r.PathValue("id"), "visibility": body.Visibility})
}

func (s *Server) endSession(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Ended = append(s.Ended, r.PathValue("id"))
	writeJSON(w, 200, map[string]any{"run_id": r.PathValue("id"), "status": "ended", "ended_at": time.Now()})
}

func (s *Server) spans(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Spans        []map[string]any `json:"spans"`
		CaptureLevel string           `json:"capture_level"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.SpansTooLate {
		writeJSON(w, 200, map[string]any{"accepted": 0, "skipped": "too_late"})
		return
	}
	if s.Spans == nil {
		s.Spans = map[string][]map[string]any{}
	}
	id := r.PathValue("id")
	s.Spans[id] = append(s.Spans[id], body.Spans...)
	s.SpanLevels = append(s.SpanLevels, body.CaptureLevel)
	writeJSON(w, 200, map[string]any{"accepted": len(body.Spans), "capture_level": body.CaptureLevel})
}

// SkillSHA is the backend's files_sha256 for one skill.
func SkillSHA(sk Skill) string {
	h := sha256.New()
	for _, f := range sk.Files {
		h.Write([]byte(sk.Name + "/" + f[0]))
		h.Write([]byte{0})
		h.Write([]byte(f[1]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) entriesLocked() []map[string]any {
	var out []map[string]any
	for _, sk := range s.Skills {
		out = append(out, map[string]any{"name": sk.Name, "skill_id": sk.ID, "version": sk.Version,
			"sha256": SkillSHA(sk), "label": nil})
	}
	return out
}

func (s *Server) etagLocked() string {
	b, _ := json.Marshal(s.entriesLocked())
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:])[:32] + `"`
}

func (s *Server) manifest(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.ManifestCalls++
	etag := s.etagLocked()
	if r.Header.Get("If-None-Match") == etag {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	writeJSON(w, 200, map[string]any{"project_id": r.URL.Query().Get("project_id"), "etag": etag,
		"skills": s.entriesLocked()})
}

func (s *Server) bundle(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	names := strings.Split(r.URL.Query().Get("names"), ",")
	s.BundleCalls = append(s.BundleCalls, names)
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, sk := range s.Skills {
		if !want[sk.Name] {
			continue
		}
		for _, f := range sk.Files {
			fw, _ := zw.Create(sk.Name + "/" + f[0])
			_, _ = fw.Write([]byte(f[1]))
		}
	}
	_ = zw.Close()
	w.Header().Set("Content-Type", "application/zip")
	_, _ = w.Write(buf.Bytes())
}

// nullable renders "" as JSON null, as the backend does for "no minimum".
func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --- pick up / send ------------------------------------------------------------------------------------

func (s *Server) pickup(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	body, ok := s.Pickups[r.PathValue("id")]
	s.Mu.Unlock()
	if !ok {
		writeJSON(w, 404, map[string]string{"detail": "run " + r.PathValue("id") + " not found"})
		return
	}
	writeJSON(w, 200, body)
}

func (s *Server) markPickup(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body == nil {
		body = map[string]any{}
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if _, ok := s.Pickups[r.PathValue("id")]; !ok {
		writeJSON(w, 404, map[string]string{"detail": "run not found"})
		return
	}
	body["run_id"] = r.PathValue("id")
	s.PickupMarks = append(s.PickupMarks, body)
	writeJSON(w, 200, map[string]any{"run_id": r.PathValue("id"), "status": "interrupted", "driver_id": "u1",
		"picked_up_at": time.Now().UTC().Format(time.RFC3339), "took_over": false})
}

func (s *Server) artifact(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	data, ok := s.Artifacts[r.PathValue("id")]
	s.Mu.Unlock()
	if !ok {
		writeJSON(w, 404, map[string]string{"detail": "artifact not found"})
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="workspace.tar.gz"`)
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

func (s *Server) attention(w http.ResponseWriter, r *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	cursor := r.URL.Query().Get("cursor")
	s.AttentionCalls = append(s.AttentionCalls, cursor)
	out := map[string]any{"cursor": "2026-12-16T10:00:00Z", "needs_you": 0, "running": 0, "projects": []any{}, "events": []any{}}
	for k, v := range s.Attention {
		out[k] = v
	}
	if cursor == "" {
		out["events"] = []any{}
	}
	writeJSON(w, 200, out)
}

func (s *Server) runnerRegister(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.RunnerMints++
	s.RunnerReplaces = body["replaces"]
	if s.Runner == nil {
		s.Runner = map[string]any{"id": "0f1e2d3c-aaaa-bbbb-cccc-000000000001", "provider": "runner:0f1e2d3c-aaaa-bbbb-cccc-000000000001",
			"local_keys": true, "tags": []string{"local"}, "online": true}
	}
	s.Runner["name"] = body["name"]
	out := map[string]any{"token": fmt.Sprintf("runner-token-%d", s.RunnerMints), "image": s.image()}
	for k, v := range s.Runner {
		out[k] = v
	}
	writeJSON(w, 200, out)
}

func (s *Server) image() string {
	if s.RunnerImage == "" {
		return "ghcr.io/hvoguetech/ros-runner:test"
	}
	return s.RunnerImage
}

func (s *Server) runnerShow(w http.ResponseWriter, _ *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	writeJSON(w, 200, map[string]any{"runner": s.Runner, "image": s.image()})
}

func (s *Server) runnerRemove(w http.ResponseWriter, _ *http.Request) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Runner = nil
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["message"] == "" {
		writeJSON(w, 422, map[string]string{"detail": "message required"})
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	pid, _ := body["project_id"].(string)
	if pid == "" {
		if s.NoProject {
			writeJSON(w, 404, map[string]any{"error": "no_project", "detail": "No project"})
			return
		}
		pid = s.ProjectID
	}
	s.Tasks = append(s.Tasks, body)
	id := fmt.Sprintf("t%d", len(s.Tasks))
	title, _ := body["title"].(string)
	writeJSON(w, 201, map[string]any{"task_id": id, "project_id": pid, "status": "queued", "title": title,
		"url": s.URL + "/?project=" + pid + "&screen=tasks&task=" + id})
}

func (s *Server) modelToken(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Mu.Lock()
	s.ModelTokenBodies = append(s.ModelTokenBodies, body)
	fail, models := s.ModelTokenError, s.GatewayModels
	s.Mu.Unlock()
	switch fail {
	case "model_access_own":
		structured(w, 403, fail, "", "Project 'Payments' uses your own model login, not Agent Studio's model gateway.")
		return
	case "no_provider_key":
		structured(w, 409, fail, "", "Project 'Payments' has no usable Anthropic API key. Add one in Settings → API keys.")
		return
	case "insufficient_scope":
		writeJSON(w, 403, map[string]string{"detail": "insufficient_scope: requires models:invoke"})
		return
	}
	pid, _ := body["project_id"].(string)
	writeJSON(w, 200, map[string]any{"token": "model-token-1", "expires_at": time.Now().Add(10 * time.Minute).UTC(),
		"base_url": s.URL + "/model-gateway", "provider": "anthropic", "models": models, "project_id": firstOr(pid, s.ProjectID)})
}
