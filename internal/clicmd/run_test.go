package clicmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stump-wtf/cairn/internal/cliexit"
)

// fakeRunCairn is the run surface `cairn run` drives: POST /v1/runs,
// POST /v1/runs/{id}/spans, POST /v1/runs/{id}/close, GET /v1/runs/{id} and
// GET /v1/runs/{id}/spans/{span_id}/output. It keeps each run's spans in the
// order they arrived, exactly as the server does, so a test can prove what the
// CLI sent and in what order.
type fakeRunCairn struct {
	*httptest.Server
	runs   map[string]map[string]any
	spanID []string // every span_id posted, across every append, in order
	paths  []string
}

func newFakeRunCairn(t *testing.T) *fakeRunCairn {
	t.Helper()
	f := &fakeRunCairn{runs: map[string]map[string]any{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")

		// Everything under /v1/runs/{id}/... carries the id in the path.
		rest := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
		id, tail, _ := strings.Cut(rest, "/")
		if id == "" {
			id = "run1"
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs":
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode run create: %v", err)
			}
			run := map[string]any{
				"id":         id,
				"url":        f.URL + "/run/" + id,
				"mcp":        "mcp://cairn/run/" + id,
				"status":     "closed",
				"expires_at": "2026-12-19T12:00:00Z",
				"started_at": "2026-12-12T12:00:00Z",
				"stats": map[string]any{
					"wall_time_ms": 8500, "span_count": 1, "tool_call_count": 1,
					"token_count": 4200, "span_token_count": 4200, "avg_ttft_ms": 60,
					"time_by_category_ms": map[string]int64{"exec": 2000, "reason": 1000},
				},
				"spans": []any{map[string]any{"span_id": "s1", "category": "reason", "seq": 0}},
			}
			if raw, ok := body["title"]; ok {
				var title string
				_ = json.Unmarshal(raw, &title)
				run["title"] = title
			}
			if raw, ok := body["mode"]; ok {
				var mode string
				_ = json.Unmarshal(raw, &mode)
				if mode == "open" {
					run["status"] = "open"
					run["ended_at"] = nil
				}
			}
			f.runs[id] = run
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(run)

		case r.Method == http.MethodPost && tail == "spans" && strings.Contains(r.URL.Path, "run-bad"):
			// The server's own rejection of a span naming an unknown parent.
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "validation_failed",
					"message": `"ghost" is not allowed: it names no span in the run or in this batch`,
					"violations": []any{map[string]any{
						"field": "spans[0].parent_span_id", "location": "body",
						"reason": "not_allowed", "value": "ghost",
						"message": `"ghost" is not allowed: it names no span in the run or in this batch`,
					}},
					"request_id": "req-1",
				},
			})

		case r.Method == http.MethodPost && tail == "spans":
			var payload struct {
				Spans []map[string]any `json:"spans"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode append: %v", err)
			}
			for _, sp := range payload.Spans {
				if sid, ok := sp["span_id"].(string); ok {
					f.spanID = append(f.spanID, sid)
				}
			}
			run := f.runs[id]
			if run == nil {
				run = map[string]any{"id": id, "status": "open", "url": f.URL + "/run/" + id}
				f.runs[id] = run
			}
			spans, _ := run["spans"].([]any)
			for _, sp := range payload.Spans {
				spans = append(spans, sp)
			}
			run["spans"] = spans
			run["stats"] = map[string]any{
				"wall_time_ms": 12000, "span_count": len(spans), "tool_call_count": len(spans),
				"token_count": 9000, "span_token_count": 9000, "avg_ttft_ms": 0,
				"time_by_category_ms": map[string]int64{"exec": 6000, "read": 4000},
			}
			_ = json.NewEncoder(w).Encode(run)

		case r.Method == http.MethodPost && tail == "close":
			run := f.runs[id]
			if run == nil {
				run = map[string]any{"id": id, "url": f.URL + "/run/" + id}
				f.runs[id] = run
			}
			run["status"] = "closed"
			run["ended_at"] = "2026-12-12T12:00:08.500Z"
			run["stats"] = map[string]any{
				"wall_time_ms": 8500, "span_count": 3, "tool_call_count": 2,
				"token_count": 9000, "span_token_count": 9000, "avg_ttft_ms": 120,
				"time_by_category_ms": map[string]int64{"exec": 5000, "reason": 3500},
			}
			_ = json.NewEncoder(w).Encode(run)

		case r.Method == http.MethodGet && tail != "" && strings.HasSuffix(tail, "/output"):
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("the span's raw output\n"))

		case r.Method == http.MethodGet:
			run, ok := f.runs[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "not_found", "message": "not found or expired"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(run)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// writeFile writes a fixture file, failing the test on an error.
func writeFile(path, body string) error {
	return os.WriteFile(path, []byte(body), 0o600)
}

// toAny converts a slice of maps to []any for a fixture's spans field.
func toAny(in []map[string]any) []any {
	out := make([]any, 0, len(in))
	for _, m := range in {
		out = append(out, m)
	}
	return out
}

// TestRunCreateFromAFileIsTheRunJSON is `cairn run run.json`: the file's header
// fields and spans go up verbatim, and the create prints the id, the link and the
// handle.
func TestRunCreateFromAFileIsTheRunJSON(t *testing.T) {
	srv := newFakeRunCairn(t)
	dir := t.TempDir()
	path := dir + "/run.json"
	body := `{"mode":"open","title":"checkout-web audit","prompt":"Audit checkout.","model":"test-model",
		"token_count":4200,"started_at":"2026-12-12T12:00:00Z",
		"spans":[{"span_id":"s1","category":"reason","start_offset_ms":0,"duration_ms":1000,"output":"planned it"}]}`
	if err := writeFile(path, body); err != nil {
		t.Fatal(err)
	}

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", path, "--url", srv.URL, "--token", "pat")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	for _, want := range []string{"run1", "open", srv.URL + "/run/run1", "mcp://cairn/run/run1", "expires"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q, got:\n%s", want, stdout)
		}
	}
}

// TestRunCreateHeaderFlagsFillInWhatTheFileLeftOut: the flags are for when there
// is no file, or a file that carried only some of the header.
func TestRunCreateHeaderFlagsFillInWhatTheFileLeftOut(t *testing.T) {
	srv := newFakeRunCairn(t)

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", "--url", srv.URL, "--token", "pat",
		"--title", "from flags", "--mode", "open", "--model", "test-model",
		"--started-at", "2026-12-12T12:00:00Z", "--token-count", "7")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	if !strings.Contains(stdout, "run1") {
		t.Errorf("stdout = %q, want the created run", stdout)
	}
}

// TestRunCreateBadStartedAtIsUsage: a bad timestamp is caught before the request,
// so it is a usage error and never a server round trip.
func TestRunCreateBadStartedAtIsUsage(t *testing.T) {
	srv := newFakeRunCairn(t)

	_, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", "--url", srv.URL, "--token", "pat",
		"--started-at", "yesterday")
	if code != int(cliexit.Usage) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.Usage, errOut)
	}
	if !strings.Contains(errOut, "RFC 3339") {
		t.Errorf("stderr = %q, want it to say what format is wanted", errOut)
	}
}

// TestRunAppendPagesSpansInOrderAndStaysBounded: several files in one append are
// one request each, the spans keep their posted order, and the printed summary
// carries the cumulative figures rather than the whole span tree.
func TestRunAppendPagesSpansInOrderAndStaysBounded(t *testing.T) {
	srv := newFakeRunCairn(t)
	dir := t.TempDir()
	p1, p2 := dir+"/p1.json", dir+"/p2.json"
	if err := writeFile(p1, `[{"span_id":"a1","category":"exec","start_offset_ms":0,"duration_ms":10}]`); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(p2, `[{"span_id":"a2","category":"read","start_offset_ms":10,"duration_ms":10}]`); err != nil {
		t.Fatal(err)
	}

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", "append", "run1", p1, p2,
		"--url", srv.URL, "--token", "pat")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	if len(srv.spanID) != 2 || srv.spanID[0] != "a1" || srv.spanID[1] != "a2" {
		t.Errorf("span order = %v, want a1 then a2", srv.spanID)
	}
	var appends int
	for _, p := range srv.paths {
		if strings.HasSuffix(p, "/spans") {
			appends++
		}
	}
	if appends != 2 {
		t.Errorf("append requests = %d, want one per file (%v)", appends, srv.paths)
	}
	for _, want := range []string{"2 spans", "exec", "read", srv.URL + "/run/run1"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q, got:\n%s", want, stdout)
		}
	}
}

// TestRunAppendIdempotentRePost: re-posting a span_id is a no-op the server
// confirms, so a retry after a failed call is safe and the CLI does not have to
// remember what it already sent.
func TestRunAppendIdempotentRePost(t *testing.T) {
	srv := newFakeRunCairn(t)
	dir := t.TempDir()
	p := dir + "/p.json"
	if err := writeFile(p, `[{"span_id":"a1","category":"exec","start_offset_ms":0,"duration_ms":10}]`); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if _, _, code := runCLI(t, emptyConfigPath(t), "", "run", "append", "run1", p,
			"--url", srv.URL, "--token", "pat"); code != int(cliexit.Success) {
			t.Fatalf("exit code = %d, want 0", code)
		}
	}
	if len(srv.spanID) != 2 {
		t.Errorf("span posts = %v, want the re-post sent twice (the server makes it a no-op)", srv.spanID)
	}
}

// TestRunClosePrintsFrozenStats: close is the last step, and its summary carries
// the wall time and the per-category breakdown the server froze.
func TestRunClosePrintsFrozenStats(t *testing.T) {
	srv := newFakeRunCairn(t)

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", "close", "run1",
		"--url", srv.URL, "--token", "pat")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	for _, want := range []string{"closed", "wall 8.5s", "exec", "reason"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q, got:\n%s", want, stdout)
		}
	}
}

// TestRunOutputStreamsRawBytes: the lazy span-output fetch goes to stdout raw, so
// it composes with less, jq or a diff.
func TestRunOutputStreamsRawBytes(t *testing.T) {
	srv := newFakeRunCairn(t)

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", "output", "run1", "s2",
		"--url", srv.URL, "--token", "pat")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	if stdout != "the span's raw output\n" {
		t.Errorf("stdout = %q, want the raw bytes and nothing else", stdout)
	}
}

// TestRunAppendStdinAcceptsASpanArray: paging a large capture usually means
// piping each page in, so "-" and an omitted source both read stdin.
func TestRunAppendStdinAcceptsASpanArray(t *testing.T) {
	srv := newFakeRunCairn(t)

	stdout, errOut, code := runCLI(t, emptyConfigPath(t),
		`[{"span_id":"from-stdin","category":"exec","start_offset_ms":0,"duration_ms":10}]`,
		"run", "append", "run1", "-", "--url", srv.URL, "--token", "pat")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	if len(srv.spanID) != 1 || srv.spanID[0] != "from-stdin" {
		t.Errorf("span posts = %v, want the stdin span", srv.spanID)
	}
	if !strings.Contains(stdout, "1 spans") {
		t.Errorf("stdout = %q, want the cumulative count", stdout)
	}
}

// TestSplitRunBodyKeepsUnknownFields: a captured run carries fields the CLI does
// not model, and re-encoding it through a typed struct would drop them.
func TestSplitRunBodyKeepsUnknownFields(t *testing.T) {
	spans, header, err := splitRunBody([]byte(`{"title":"t","some_future_field":{"x":1},"spans":[{"span_id":"s1"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(spans) != `[{"span_id":"s1"}]` {
		t.Errorf("spans = %s, want the array verbatim", spans)
	}
	if _, ok := header["some_future_field"]; !ok {
		t.Errorf("header = %v, want the unknown field kept", header)
	}

	// A bare span array is what `cairn run append` is usually handed.
	spans, header, err = splitRunBody([]byte(`[{"span_id":"s1"},{"span_id":"s2"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(header) != 0 {
		t.Errorf("header = %v, want none for a bare array", header)
	}
	if !strings.HasPrefix(string(spans), "[") {
		t.Errorf("spans = %s, want the array", spans)
	}
}

func TestSplitRunBodyRejectsGarbage(t *testing.T) {
	if _, _, err := splitRunBody([]byte(``)); err == nil {
		t.Error("an empty body was accepted")
	}
	if _, _, err := splitRunBody([]byte(`not json`)); err == nil {
		t.Error("garbage was accepted")
	}
}

// TestRunAppendSurfacesTheServerViolation: a rejected batch prints one line per
// violation, naming the field the server refused, plus the request_id (SPEC-0019
// VE-8).
func TestRunAppendSurfacesTheServerViolation(t *testing.T) {
	srv := newFakeRunCairn(t)
	dir := t.TempDir()
	p := dir + "/p.json"
	if err := writeFile(p, `[{"span_id":"s1","parent_span_id":"ghost","category":"exec","start_offset_ms":0,"duration_ms":10}]`); err != nil {
		t.Fatal(err)
	}

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "run", "append", "run-bad", p,
		"--url", srv.URL, "--token", "pat")
	if code != int(cliexit.Usage) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.Usage, errOut)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty on failure", stdout)
	}
	for _, want := range []string{"spans[0].parent_span_id", "ghost", "request_id=req-1"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q, got:\n%s", want, errOut)
		}
	}
}

// deleteServer is the delete surface: DELETE /v1/artifacts/{id}, answering 204
// for an owner, a uniform not-found for a non-owner, and a forbidden for an agent
// token (ADR-0004 makes delete human-only).
func deleteServer(t *testing.T, mode string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "not found or expired"},
			})
			return
		}
		switch mode {
		case "agent":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "forbidden", "message": "forbidden", "request_id": "req-del-1"},
			})
		case "nonowner":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "not found or expired"},
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDeletePrintsConfirmation: an owned artifact deletes and the confirmation
// says it now reads as not found.
func TestDeletePrintsConfirmation(t *testing.T) {
	srv := deleteServer(t, "owner")

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "delete", "abc123", "--url", srv.URL, "--token", "tok")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	for _, want := range []string{"deleted abc123", "not found"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q, got:\n%s", want, stdout)
		}
	}
}

// TestDeleteAcceptsHandle: the mcp://cairn/<id> handle normalizes to the bare id
// on the wire.
func TestDeleteAcceptsHandle(t *testing.T) {
	srv := deleteServer(t, "owner")

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "delete", "mcp://cairn/abc123", "--url", srv.URL, "--token", "tok")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	if !strings.Contains(stdout, "deleted abc123") {
		t.Errorf("stdout = %q, want the bare id", stdout)
	}
}

// TestDeleteJSONIsOneObject: --json emits a single object a script can parse.
func TestDeleteJSONIsOneObject(t *testing.T) {
	srv := deleteServer(t, "owner")

	stdout, errOut, code := runCLI(t, emptyConfigPath(t), "", "delete", "abc123", "--json", "--url", srv.URL, "--token", "tok")
	if code != int(cliexit.Success) {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, errOut)
	}
	var out deleteResult
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout is not one JSON object: %v\n%s", err, stdout)
	}
	if out.ID != "abc123" || !out.Deleted {
		t.Errorf("result = %+v, want abc123 deleted", out)
	}
}

// TestDeleteNonOwnerIsNotFound: a non-owner gets the uniform not-found, which is
// what keeps a delete probe from leaking whether an id exists.
func TestDeleteNonOwnerIsNotFound(t *testing.T) {
	srv := deleteServer(t, "nonowner")

	stdout, stderr, code := runCLI(t, emptyConfigPath(t), "", "delete", "abc123", "--url", srv.URL, "--token", "tok")
	if code != int(cliexit.NotFound) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.NotFound, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty on failure", stdout)
	}
	if !strings.Contains(stderr, "not found") {
		t.Errorf("stderr = %q, want the not-found message", stderr)
	}
}

// TestDeleteAgentIsForbidden: delete is human-only by design, so an agent token
// gets a clear forbidden rather than a usage error.
func TestDeleteAgentIsForbidden(t *testing.T) {
	srv := deleteServer(t, "agent")

	stdout, stderr, code := runCLI(t, emptyConfigPath(t), "", "delete", "abc123", "--url", srv.URL, "--token", "agent-tok")
	if code != int(cliexit.Forbidden) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.Forbidden, stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty on failure", stdout)
	}
	for _, want := range []string{"cairn: forbidden:", "request_id=req-del-1"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q, got:\n%s", want, stderr)
		}
	}
}

// TestDeleteWithNoIDIsUsage: the argument count is checked before any request.
func TestDeleteWithNoIDIsUsage(t *testing.T) {
	srv := deleteServer(t, "owner")

	_, stderr, code := runCLI(t, emptyConfigPath(t), "", "delete", "--url", srv.URL, "--token", "tok")
	if code != int(cliexit.Usage) {
		t.Fatalf("exit code = %d, want %d (stderr: %s)", code, cliexit.Usage, stderr)
	}
	if !strings.Contains(stderr, "exactly one artifact id") {
		t.Errorf("stderr = %q, want it to say how many ids it takes", stderr)
	}
}
