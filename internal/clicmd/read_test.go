package clicmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/cairn/internal/cliexit"
)

// fakeCairn is the routes `cairn read`, `cairn comment` and `cairn comments`
// touch, keyed by the bare public id: the metadata read, the body read, and the
// comment listing. It records the paths it served so a test can prove which read
// a command chose.
type fakeCairn struct {
	*httptest.Server
	metadata     map[string]map[string]any
	bodies       map[string]string
	members      map[string]map[string]string
	commentLists map[string][]map[string]any
	runs         map[string]map[string]any
	comments     []string
	parentIDs    []*int64
	paths        []string
}

func newFakeCairn(t *testing.T) *fakeCairn {
	t.Helper()
	f := &fakeCairn{
		metadata:     map[string]map[string]any{},
		bodies:       map[string]string{},
		members:      map[string]map[string]string{},
		commentLists: map[string][]map[string]any{},
		runs:         map[string]map[string]any{},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/body"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/artifacts/"), "/body")
			body, ok := f.bodies[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/members/"):
			rest := strings.TrimPrefix(r.URL.Path, "/v1/artifacts/")
			id, name, _ := strings.Cut(rest, "/members/")
			body, ok := f.members[id][name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/artifacts/"), "/comments")
			list, ok := f.commentLists[id]
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "not_found", "message": "artifact not found"},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"comments": list})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/runs/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
			run, ok := f.runs[id]
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "not_found", "message": "not found or expired"},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(run)
		case r.Method == http.MethodGet:
			id := strings.TrimPrefix(r.URL.Path, "/v1/artifacts/")
			meta, ok := f.metadata[id]
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "not_found", "message": "artifact not found"},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(meta)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			var payload struct {
				AnchorType string `json:"anchor_type"`
				ParentID   *int64 `json:"parent_id"`
				Body       string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode comment: %v", err)
			}
			if payload.AnchorType != "artifact" {
				t.Errorf("anchor_type = %q, want artifact", payload.AnchorType)
			}
			f.comments = append(f.comments, payload.Body)
			f.parentIDs = append(f.parentIDs, payload.ParentID)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 12, "anchor_type": "artifact", "actor_id": "joe@stump.rocks", "body": payload.Body,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCairn) artifact(id string, meta map[string]any) {
	f.metadata[id] = meta
}

// commentThread stubs GET /v1/artifacts/<id>/comments in the server's thread
// order, tombstones included. An id never listed answers 404, exactly as an
// unknown or expired artifact does.
func (f *fakeCairn) commentThread(id string, comments ...map[string]any) {
	f.commentLists[id] = comments
}

// run stubs GET /v1/runs/<id>, the read a trajectory takes instead of a body.
func (f *fakeCairn) run(id string, body map[string]any) {
	f.runs[id] = body
}

func TestReadPrintsBodyToStdout(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("abc123", map[string]any{"id": "abc123", "share_type": "markdown", "url": srv.URL + "/abc123"})
	srv.bodies["abc123"] = "# the body\n"

	stdout, _, code := runCLI(t, emptyConfigPath(t), "", "read", "abc123", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stdout)
	}
	if stdout != "# the body\n" {
		t.Fatalf("stdout = %q, want the bare body and nothing else", stdout)
	}
}

// The handle is what a Switchboard work order carries, so accepting it is the
// whole point of `read` for an agent.
func TestReadAcceptsMCPHandle(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("abc123", map[string]any{"id": "abc123", "share_type": "markdown", "url": srv.URL + "/abc123"})
	srv.bodies["abc123"] = "handle body"

	stdout, _, code := runCLI(t, emptyConfigPath(t), "", "read", "mcp://cairn/abc123", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if stdout != "handle body" {
		t.Fatalf("stdout = %q", stdout)
	}
	for _, p := range srv.paths {
		if strings.Contains(p, "mcp://") {
			t.Fatalf("handle reached the wire un-normalized: %v", srv.paths)
		}
	}
}

func TestReadBundleWithoutPathListsMembers(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("bnd1", map[string]any{
		"id": "bnd1", "share_type": "bundle", "url": srv.URL + "/bnd1",
		"members": []any{
			map[string]any{"name": "notes.md", "size": 12, "media_type": "text/markdown"},
			map[string]any{"name": "run.log", "size": 7, "media_type": "text/plain"},
		},
	})
	srv.bodies["bnd1"] = "should never be fetched"

	stdout, _, code := runCLI(t, emptyConfigPath(t), "", "read", "bnd1", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0", code)
	}
	for _, want := range []string{"2 files", "notes.md", "run.log", srv.URL + "/bnd1"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("member listing missing %q, got:\n%s", want, stdout)
		}
	}
	for _, p := range srv.paths {
		if strings.HasSuffix(p, "/body") {
			t.Fatalf("a bundle with no --path must not fetch a body: %v", srv.paths)
		}
	}
}

func TestReadBundleWithPathPrintsMember(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("bnd1", map[string]any{
		"id": "bnd1", "share_type": "bundle", "url": srv.URL + "/bnd1",
		"members": []any{map[string]any{"name": "notes.md", "size": 9, "media_type": "text/markdown"}},
	})
	srv.members["bnd1"] = map[string]string{"notes.md": "# member"}

	stdout, _, code := runCLI(t, emptyConfigPath(t), "", "read", "bnd1", "--path", "notes.md", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if stdout != "# member" {
		t.Fatalf("stdout = %q, want the member's bytes", stdout)
	}
}

func TestReadJSONEmitsMetadataEnvelope(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("abc123", map[string]any{
		"id": "abc123", "share_type": "markdown", "url": srv.URL + "/abc123",
		"mcp": "mcp://cairn/abc123", "tags": []string{"handoff", "lane:m"}, "size": 5,
	})
	srv.bodies["abc123"] = "hello"

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "read", "abc123", "--json", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	var env readEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("--json stdout is not one JSON object: %v\n%s", err, stdout)
	}
	if env.ShareType != "markdown" || env.MCP != "mcp://cairn/abc123" || env.Body != "hello" {
		t.Fatalf("envelope = %+v", env)
	}
	if env.BodyEncoding != "utf8" || env.BodyTruncated {
		t.Fatalf("body_encoding=%q truncated=%v, want utf8/false", env.BodyEncoding, env.BodyTruncated)
	}
	if len(env.Tags) != 2 || env.Tags[0] != "handoff" {
		t.Fatalf("tags = %v, want the routing tags to be visible to a script", env.Tags)
	}
}

func TestInlineBodyFlagsTruncation(t *testing.T) {
	restore := maxInlineReadBodyBytes
	maxInlineReadBodyBytes = 4
	t.Cleanup(func() { maxInlineReadBodyBytes = restore })

	env, err := inlineBody(readEnvelope{}, strings.NewReader("abcdef"))
	if err != nil {
		t.Fatalf("inlineBody: %v", err)
	}
	if env.Body != "abcd" || !env.BodyTruncated {
		t.Fatalf("body = %q truncated = %v, want a flagged 4-byte prefix", env.Body, env.BodyTruncated)
	}

	exact, err := inlineBody(readEnvelope{}, strings.NewReader("abcd"))
	if err != nil {
		t.Fatalf("inlineBody: %v", err)
	}
	if exact.Body != "abcd" || exact.BodyTruncated {
		t.Fatalf("body = %q truncated = %v, want the whole body and no flag", exact.Body, exact.BodyTruncated)
	}
}

func TestReadUnknownIDExitsNotFound(t *testing.T) {
	srv := newFakeCairn(t)

	stdout, _, code := runCLI(t, emptyConfigPath(t), "", "read", "nope", "--url", srv.URL)
	if code != int(cliexit.NotFound) {
		t.Fatalf("exit code = %d, want %d (stdout: %s)", code, cliexit.NotFound, stdout)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty on failure", stdout)
	}
}

func TestReadWithNoIDIsUsage(t *testing.T) {
	_, _, code := runCLI(t, emptyConfigPath(t), "", "read", "--url", "https://cairn.test")
	if code != int(cliexit.Usage) {
		t.Fatalf("exit code = %d, want %d", code, cliexit.Usage)
	}
}

// trajectoryFixture is a run as GET /v1/runs/{id} returns it: a header, derived
// stats, and a two-level span tree with one inline output and one spilled.
func trajectoryFixture(id string) map[string]any {
	return map[string]any{
		"id":         id,
		"url":        "https://cairn.sh/run/" + id,
		"mcp":        "mcp://cairn/run/" + id,
		"status":     "closed",
		"title":      "checkout-web audit",
		"model":      "test-model",
		"started_at": "2026-07-08T12:00:00Z",
		"ended_at":   "2026-07-08T12:00:08.500Z",
		"expires_at": time.Now().Add(7 * 24 * time.Hour).Format(time.RFC3339),
		"stats": map[string]any{
			"wall_time_ms": 8500, "span_count": 3, "tool_call_count": 2,
			"token_count": 4200, "span_token_count": 4200, "avg_ttft_ms": 60,
			"time_by_category_ms": map[string]int64{"exec": 2000, "reason": 1000, "read": 500},
		},
		"spans": []any{
			map[string]any{
				"span_id": "s1", "depth": 0, "seq": 0, "category": "reason",
				"name": "planned the audit", "start_offset_ms": 0, "duration_ms": 1000,
				"token_count": 1000, "ttft_ms": 120,
				"output": "first line of reasoning\nsecond line\nthird line nobody reads",
				"children": []any{
					map[string]any{
						"span_id": "s2", "parent_span_id": "s1", "depth": 1, "seq": 0,
						"category": "exec", "tool": "bash", "name": "npm ls --all",
						"start_offset_ms": 1000, "duration_ms": 2000, "token_count": 3200,
						"output_ref": map[string]any{"sha256": "abc", "size": 20480},
					},
				},
			},
			map[string]any{
				"span_id": "s3", "depth": 0, "seq": 1, "category": "read", "tool": "read",
				"name": "package.json", "start_offset_ms": 3000, "duration_ms": 500,
				"output": "{ name: checkout-web }",
			},
		},
	}
}

// TestReadTrajectoryPrintsTheTimeline is cairn#506's headline: a trajectory has
// no body bytes, so `cairn read` used to 400 on GET /v1/artifacts/{id}/body. It
// now reads the run and prints its span tree.
func TestReadTrajectoryPrintsTheTimeline(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("run1", map[string]any{
		"id": "run1", "share_type": "trajectory", "title": "checkout-web audit",
		"url": srv.URL + "/run/run1", "size": 0,
	})
	srv.run("run1", trajectoryFixture("run1"))

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "read", "run1", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	for _, want := range []string{
		"checkout-web audit", "closed", "3 spans", "2 tool calls", "4200 tokens",
		"wall 8.5s", "reason", "planned the audit", "exec", "[bash]", "npm ls --all",
		"read", "[read]", "package.json", "https://cairn.sh/run/run1",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("timeline missing %q, got:\n%s", want, stdout)
		}
	}
	// The two-line preview and the lazy-fetch URL for the spilled output.
	if !strings.Contains(stdout, "first line of reasoning") || !strings.Contains(stdout, "second line") {
		t.Errorf("timeline missing the output preview:\n%s", stdout)
	}
	if strings.Contains(stdout, "third line nobody reads") {
		t.Errorf("preview is not capped at two lines:\n%s", stdout)
	}
	if !strings.Contains(stdout, "/v1/runs/run1/spans/s2/output") {
		t.Errorf("timeline missing the lazy-fetch URL for the spilled output:\n%s", stdout)
	}
	for _, p := range srv.paths {
		if strings.HasSuffix(p, "/body") {
			t.Errorf("a trajectory must not fetch a body: %v", srv.paths)
		}
	}
}

// TestReadTrajectoryAcceptsRunHandle: the mcp://cairn/run/<id> handle is what a
// handoff carries, and id.Normalize has to strip the /run/ segment for it.
func TestReadTrajectoryAcceptsRunHandle(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("run1", map[string]any{
		"id": "run1", "share_type": "trajectory", "url": srv.URL + "/run/run1",
	})
	srv.run("run1", trajectoryFixture("run1"))

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "read", "mcp://cairn/run/run1", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	if !strings.Contains(stdout, "planned the audit") {
		t.Errorf("stdout = %q, want the timeline", stdout)
	}
	if !strings.Contains(stdout, "mcp://cairn/run/run1") {
		t.Errorf("stdout = %q, want the run's MCP handle printed", stdout)
	}
}

// TestReadTrajectoryJSONIsOneValidObject: --json emits the whole envelope, with
// no prefix cut, so jq can parse it. A truncated prefix of structured JSON is
// not parseable, which is why the run path does not reuse BodyTruncated.
func TestReadTrajectoryJSONIsOneValidObject(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("run1", map[string]any{
		"id": "run1", "share_type": "trajectory", "url": srv.URL + "/run/run1",
	})
	srv.run("run1", trajectoryFixture("run1"))

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "read", "run1", "--json", "--url", srv.URL)
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	var env struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Artifact struct {
			ShareType string `json:"share_type"`
		} `json:"artifact"`
		Stats struct {
			SpanCount      int              `json:"span_count"`
			TimeByCategory map[string]int64 `json:"time_by_category_ms"`
		} `json:"stats"`
		Spans []struct {
			SpanID   string `json:"span_id"`
			Children []struct {
				SpanID    string `json:"span_id"`
				OutputRef *struct {
					SHA256 string `json:"sha256"`
					Size   int64  `json:"size"`
				} `json:"output_ref"`
			} `json:"children"`
		} `json:"spans"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("--json stdout is not one JSON object: %v\n%s", err, stdout)
	}
	if env.ID != "run1" || env.Artifact.ShareType != "trajectory" || env.Status != "closed" {
		t.Errorf("envelope = %+v, want the run's own fields", env)
	}
	if env.Stats.SpanCount != 3 || env.Stats.TimeByCategory["exec"] != 2000 {
		t.Errorf("stats = %+v, want the server's figures", env.Stats)
	}
	if len(env.Spans) != 2 || len(env.Spans[0].Children) != 1 {
		t.Fatalf("spans = %+v, want the two-level tree", env.Spans)
	}
	if env.Spans[0].Children[0].OutputRef == nil || env.Spans[0].Children[0].OutputRef.Size != 20480 {
		t.Errorf("child output_ref = %+v, want the spill reference", env.Spans[0].Children[0].OutputRef)
	}
}

// TestReadTrajectoryUnknownIsNotFound: an unknown run id is a uniform 404 and
// never a usage error.
func TestReadTrajectoryUnknownIsNotFound(t *testing.T) {
	srv := newFakeCairn(t)
	srv.artifact("gone", map[string]any{
		"id": "gone", "share_type": "trajectory", "url": srv.URL + "/run/gone",
	})

	_, stderr, code := runCLI(t, emptyConfigPath(t), "", "read", "gone", "--url", srv.URL)
	if code != int(cliexit.NotFound) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.NotFound, stderr)
	}
}

// TestReadServer4xxIsNotAUsageError is the second half of cairn#506: a server
// rejection from `cairn read` used to print under a "cairn: usage:" prefix, so a
// server failure read as CLI misuse. It now carries the server's own code, its
// violations and its request_id.
func TestReadServer4xxIsNotAUsageError(t *testing.T) {
	srv := newFakeCairn(t)
	// An id whose metadata read answers a validation failure with violations.
	srv.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":       "validation_failed",
				"message":    "title is required",
				"violations": []any{map[string]any{"field": "title", "location": "body", "reason": "required", "message": "is required"}},
				"request_id": "req-read-1",
			},
		})
	})

	stdout, stderr, code := runCLI(t, emptyConfigPath(t), "", "read", "anything", "--url", srv.URL)
	if code != int(cliexit.Usage) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.Usage, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty on failure", stdout)
	}
	if strings.HasPrefix(stderr, "cairn: usage:") {
		t.Errorf("stderr = %q, want the server's own tag rather than the usage one", stderr)
	}
	for _, want := range []string{"cairn: --title is required", "request_id=req-read-1"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q, got:\n%s", want, stderr)
		}
	}

	// With no violations to render, the tagged line carries the server's own
	// code rather than the usage one.
	stdout, stderr, code = runCLI(t, emptyConfigPath(t), "", "read", "nope", "--url", srv.URL+"?bare=1")
	_ = stdout
	_ = code
	if strings.HasPrefix(stderr, "cairn: usage:") {
		t.Errorf("stderr = %q, want the server's own tag", stderr)
	}
}
