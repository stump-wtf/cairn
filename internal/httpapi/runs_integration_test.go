package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/cairn/internal/redact"
	"github.com/stump-wtf/cairn/internal/store"
)

// fixedRunStart is the runs' started_at; span offsets are relative to it, so the
// derived wall time is deterministic regardless of when the suite runs.
var fixedRunStart = time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)

// bigSpanOutput is a deterministic 20 KiB blob — above the 16 KiB inline
// threshold — so the span carrying it spills to a content-addressed blob.
func bigSpanOutput() []byte {
	b := bytes.Repeat([]byte{'x'}, 20*1024)
	copy(b, []byte("BEGIN npm ls --all\n"))
	return b
}

// fixtureSpans is the canonical run body: a reasoning turn, a bash exec with an
// oversized (spilled) output, a small inline read, a two-span sub-agent
// excursion, and a write span producing a markdown artifact. Ingesting these in
// one batch and appending them one-by-one to an open run MUST converge.
func fixtureSpans(producedID string) []spanRequest {
	arg := func(k, v string) json.RawMessage { return json.RawMessage(`{"` + k + `":"` + v + `"}`) }
	return []spanRequest{
		{SpanID: "s1", Category: "reason", Name: "planned the audit", StartOffsetMS: 0, DurationMS: 1000},
		{SpanID: "s2", Category: "exec", Tool: "bash", Name: "npm ls --all", Args: arg("command", "npm ls --all"), Output: string(bigSpanOutput()), StartOffsetMS: 1000, DurationMS: 2000},
		{SpanID: "s3", Category: "read", Tool: "read", Name: "package.json", Args: arg("path", "package.json"), Output: "{ name: checkout-web }", StartOffsetMS: 3000, DurationMS: 500},
		{SpanID: "s6", Category: "net", Tool: "sub-agent", Name: "advisory lookup", StartOffsetMS: 3500, DurationMS: 4000},
		{SpanID: "s6a", ParentSpanID: "s6", Category: "net", Tool: "web_search", Name: "CVE search", Args: arg("query", "checkout CVE"), StartOffsetMS: 3600, DurationMS: 2000},
		{SpanID: "s9", Category: "write", Tool: "write", Name: "checkout-web-audit.md", Args: arg("path", "checkout-web-audit.md"), ProducedArtifactID: producedID, StartOffsetMS: 7500, DurationMS: 1000},
	}
}

func decodeRun(t *testing.T, resp *http.Response) runResponse {
	t.Helper()
	defer resp.Body.Close()
	var r runResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatalf("decode run: %v", err)
	}
	return r
}

func flattenSpans(spans []spanView) map[string]spanView {
	out := map[string]spanView{}
	var walk func([]spanView)
	walk = func(ss []spanView) {
		for _, s := range ss {
			out[s.SpanID] = s
			walk(s.Children)
		}
	}
	walk(spans)
	return out
}

// TestIntegrationRunBatchAndIncrementalConverge is the story's headline
// acceptance: a batch POST and the equivalent open→append→close sequence yield
// identical stored runs — same span tree, same derived stats — read back over
// the API (SPEC-0004 "Batch and incremental converge").
func TestIntegrationRunBatchAndIncrementalConverge(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())
	produced := createArtifact(t, srv.URL, "markdown", "joe", "# Checkout Web Audit")

	// Batch: one POST with the full tree, created closed.
	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "batch", Title: "checkout-web-audit", Prompt: "Audit checkout.",
			Model: "claude-sonnet-4.6", TokenCount: 4200, StartedAt: fixedRunStart, Spans: fixtureSpans(produced)}),
		"application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("batch create = %d, want 201", resp.StatusCode)
	}
	batchCreated := decodeRun(t, resp)
	if batchCreated.Status != "closed" {
		t.Fatalf("batch status = %q, want closed", batchCreated.Status)
	}
	batch := decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+batchCreated.ID, "", nil, ""))

	// Incremental: open empty, append each span in tree order, close.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "open", Title: "checkout-web-audit", Prompt: "Audit checkout.",
			Model: "claude-sonnet-4.6", TokenCount: 4200, StartedAt: fixedRunStart}),
		"application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("open = %d, want 201", resp.StatusCode)
	}
	open := decodeRun(t, resp)
	if open.Status != "open" {
		t.Fatalf("open status = %q, want open", open.Status)
	}
	if open.URL != "https://cairn.sh/run/"+open.ID {
		t.Fatalf("open URL = %q, want the shareable https://cairn.sh/run/%s link before any span", open.URL, open.ID)
	}
	for _, sp := range fixtureSpans(produced) {
		resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
			jsonReader(t, appendSpansRequest{Spans: []spanRequest{sp}}), "application/json")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("append %s = %d, want 200", sp.SpanID, resp.StatusCode)
		}
		resp.Body.Close()
	}
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/close", "joe", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("close = %d, want 200", resp.StatusCode)
	}
	incr := decodeRun(t, resp)

	// Derived stats converge.
	assertStatsEqual(t, batch.Stats, incr.Stats)
	if batch.Stats.SpanCount != 6 || batch.Stats.ToolCallCount != 5 || batch.Stats.WallTimeMS != 8500 {
		t.Fatalf("batch stats = %+v, want span=6 tool=5 wall=8500", batch.Stats)
	}

	// Span trees converge structurally (id/parent/depth/seq/category/timing).
	bf, inf := flattenSpans(batch.Spans), flattenSpans(incr.Spans)
	if len(bf) != len(inf) {
		t.Fatalf("span count diverges: batch %d vs incr %d", len(bf), len(inf))
	}
	for id, b := range bf {
		i, ok := inf[id]
		if !ok {
			t.Fatalf("span %s present in batch, missing from incremental", id)
		}
		if b.ParentSpanID != i.ParentSpanID || b.Depth != i.Depth || b.Seq != i.Seq ||
			b.Category != i.Category || b.StartOffsetMS != i.StartOffsetMS || b.DurationMS != i.DurationMS {
			t.Fatalf("span %s diverges:\n batch = %+v\n incr  = %+v", id, b, i)
		}
	}

	// The sub-agent nests under s6 at depth+1 in both.
	if s6 := inf["s6"]; len(s6.Children) != 1 || s6.Children[0].SpanID != "s6a" || s6.Children[0].Depth != 1 {
		t.Fatalf("s6 children = %+v, want [s6a] at depth 1", s6.Children)
	}
	// The write span links to its produced markdown artifact in both.
	for _, f := range []runResponse{batch, incr} {
		s9 := flattenSpans(f.Spans)["s9"]
		if len(s9.ProducedArtifactIDs) != 1 || s9.ProducedArtifactIDs[0] != produced {
			t.Fatalf("s9 produced = %v, want [%s]", s9.ProducedArtifactIDs, produced)
		}
	}
	// The oversized bash output spilled to a ref, not inline, in both.
	for _, f := range []runResponse{batch, incr} {
		s2 := flattenSpans(f.Spans)["s2"]
		if s2.OutputRef == nil || s2.Output != "" {
			t.Fatalf("s2 must carry an output_ref, not inline bytes: %+v", s2)
		}
	}
}

// assertStatsEqual fails unless two stat views are equal field-by-field,
// including the category map (statsView is not comparable with ==).
func assertStatsEqual(t *testing.T, want, got statsView) {
	t.Helper()
	if got.WallTimeMS != want.WallTimeMS || got.SpanCount != want.SpanCount ||
		got.ToolCallCount != want.ToolCallCount || got.TokenCount != want.TokenCount ||
		got.SpanTokenCount != want.SpanTokenCount || got.AvgTTFTMS != want.AvgTTFTMS ||
		len(got.TimeByCategoryMS) != len(want.TimeByCategoryMS) {
		t.Fatalf("stats diverge:\n want = %+v\n got  = %+v", want, got)
	}
	for k, v := range want.TimeByCategoryMS {
		if got.TimeByCategoryMS[k] != v {
			t.Fatalf("time_by_category[%s] diverges: want %d, got %d", k, v, got.TimeByCategoryMS[k])
		}
	}
}

// TestIntegrationRunAuthAndUniform404 covers the endpoint-security guarantees:
// an unauthenticated ingest is 401, and any operation against an unknown run id
// is an indistinguishable 404 (SPEC-0004 endpoint security, ADR-0007 uniform
// not-found).
func TestIntegrationRunAuthAndUniform404(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())

	// Unauthenticated ingest → 401.
	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "",
		jsonReader(t, runRequest{Prompt: "x"}), "application/json")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth ingest = %d, want 401", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "unauthorized" {
		t.Fatalf("code = %q, want unauthorized", env.Error.Code)
	}

	// Unknown run: read, append, close all return the same uniform 404.
	resp = do(t, http.MethodGet, srv.URL+"/v1/runs/zzzzzzzz", "", nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get unknown run = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/zzzzzzzz/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{{SpanID: "a", Category: "reason"}}}), "application/json")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("append to unknown run = %d, want 404", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "not_found" {
		t.Fatalf("code = %q, want not_found", env.Error.Code)
	}
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/zzzzzzzz/close", "joe", nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("close unknown run = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// Unknown span output → uniform 404.
	resp = do(t, http.MethodGet, srv.URL+"/v1/runs/zzzzzzzz/spans/s1/output", "", nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("output of unknown run = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestIntegrationRunSpanIngestIdempotent proves an append is idempotent on
// span_id: re-posting already-present spans is a no-op that neither duplicates
// nor conflicts, while a partial replay (mixing new and present spans) is
// rejected whole (SPEC-0004 "appends are additive only").
func TestIntegrationRunSpanIngestIdempotent(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())
	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "open", Prompt: "p", StartedAt: fixedRunStart}), "application/json")
	open := decodeRun(t, resp)

	s1 := spanRequest{SpanID: "s1", Category: "reason", StartOffsetMS: 0, DurationMS: 10}
	// First append.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{s1}}), "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first append = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// Replay the same span → idempotent no-op, still 200, count unchanged.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{s1}}), "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replay append = %d, want 200", resp.StatusCode)
	}
	replayed := decodeRun(t, resp)
	if replayed.Stats.SpanCount != 1 {
		t.Fatalf("span count after replay = %d, want 1 (no duplicate)", replayed.Stats.SpanCount)
	}

	// A partial replay — one present span + one new — is rejected whole.
	s2 := spanRequest{SpanID: "s2", Category: "reason", StartOffsetMS: 10, DurationMS: 10}
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{s1, s2}}), "application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("partial replay = %d, want 400", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", env.Error.Code)
	}
	// Nothing from the rejected mixed batch persisted (still just s1).
	got := decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+open.ID, "", nil, ""))
	if got.Stats.SpanCount != 1 {
		t.Fatalf("span count after rejected partial replay = %d, want 1", got.Stats.SpanCount)
	}
}

// TestIntegrationRunOrderedTreeValidity proves an append naming an unknown
// parent is rejected atomically — validation_failed, none of its spans
// persisted (SPEC-0004 "Malformed tree rejected atomically").
func TestIntegrationRunOrderedTreeValidity(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())
	open := decodeRun(t, do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "open", Prompt: "p", StartedAt: fixedRunStart}), "application/json"))

	resp := do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{
			{SpanID: "ok", Category: "reason", StartOffsetMS: 0, DurationMS: 10},
			{SpanID: "bad", ParentSpanID: "ghost", Category: "reason", StartOffsetMS: 10, DurationMS: 10},
		}}), "application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown-parent append = %d, want 400", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", env.Error.Code)
	}
	got := decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+open.ID, "", nil, ""))
	if got.Stats.SpanCount != 0 {
		t.Fatalf("span count after atomic-rejected append = %d, want 0", got.Stats.SpanCount)
	}

	// An EMPTY category is a validation failure (SPEC-0004 "Empty or missing
	// category rejected") …
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{{SpanID: "z", Category: "  ", StartOffsetMS: 0, DurationMS: 1}}}),
		"application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty-category append = %d, want 400", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", env.Error.Code)
	}

	// … but a category outside the recommended set is NOT: the set is open, and
	// the DB CHECK must agree with the service or this 201 comes back a 500
	// (issue #5 — the closed CHECK in 0004, dropped by 0013). Reading the run
	// back proves the value round-trips verbatim rather than being coerced.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{{SpanID: "z", Category: "teleport", StartOffsetMS: 0, DurationMS: 1}}}),
		"application/json")
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("unrecommended-category append = %d, want 2xx (the category set is open)", resp.StatusCode)
	}
	resp.Body.Close()

	got = decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+open.ID, "", nil, ""))
	if got.Stats.SpanCount != 1 {
		t.Fatalf("span count after accepted append = %d, want 1", got.Stats.SpanCount)
	}
	sp, ok := flattenSpans(got.Spans)["z"]
	if !ok {
		t.Fatal("span z is absent from the run after a 2xx append")
	}
	if sp.Category != "teleport" {
		t.Fatalf("category round-tripped as %q, want %q", sp.Category, "teleport")
	}

	// The service bounds the category in runes and the schema in characters, so a
	// 64-character multibyte value must satisfy BOTH. A byte-counting service (or
	// a byte-counting CHECK) makes this a 400 or a 500 respectively — the two
	// layers disagreeing about one value, which is the shape of bug #5 itself.
	multibyte := strings.Repeat("調", 64)
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{{SpanID: "m", Category: multibyte, StartOffsetMS: 1, DurationMS: 1}}}),
		"application/json")
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("64-character multibyte category = %d, want 2xx (the bound counts characters)", resp.StatusCode)
	}
	resp.Body.Close()

	// The other side of that bound, through the same boundary: one character
	// over is a 400 from the service. This has to be asserted end-to-end and not
	// only in the trajectory unit test, because a 400 here is what proves the
	// service refuses FIRST — if validation ever regressed, the request would
	// reach 0013's CHECK and surface as a 500 instead, and only an HTTP-level
	// test can tell those two apart.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{{SpanID: "n", Category: strings.Repeat("x", 65), StartOffsetMS: 2, DurationMS: 1}}}),
		"application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("65-character category = %d, want 400 (open is not unbounded)", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "validation_failed" {
		t.Fatalf("over-long category code = %q, want validation_failed", env.Error.Code)
	}

	// Rejected atomically, like every other validation failure: the two spans
	// that were accepted are still all that is persisted.
	got = decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+open.ID, "", nil, ""))
	if got.Stats.SpanCount != 2 {
		t.Fatalf("span count after rejected over-long append = %d, want 2", got.Stats.SpanCount)
	}
}

// TestIntegrationRunClosedConflict proves an append to a closed run (a batch run
// is created closed) is a typed conflict, and a non-owner cannot close a run
// (SPEC-0004 "Append to a closed run refused", "Non-owner cannot close").
func TestIntegrationRunClosedConflict(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())

	// A batch run is created closed; appending to it is a 409.
	batch := decodeRun(t, do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "batch", Prompt: "done", StartedAt: fixedRunStart,
			Spans: []spanRequest{{SpanID: "s1", Category: "reason", StartOffsetMS: 0, DurationMS: 10}}}),
		"application/json"))
	resp := do(t, http.MethodPost, srv.URL+"/v1/runs/"+batch.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{{SpanID: "s2", Category: "reason", StartOffsetMS: 10, DurationMS: 10}}}),
		"application/json")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("append to closed run = %d, want 409", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Code != "conflict" {
		t.Fatalf("code = %q, want conflict", env.Error.Code)
	}
	// The message names the reason, so a caller can tell "closed" from any
	// other conflict (cairn#512).
	if env.Error.Message != "run is closed; appends are refused" {
		t.Errorf("message = %q, want it to name the closed run as the reason", env.Error.Message)
	}

	// Non-owner cannot close an open run.
	open := decodeRun(t, do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "open", Prompt: "p", StartedAt: fixedRunStart}), "application/json"))
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/close", "mallory", nil, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner close = %d, want 403", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "forbidden" {
		t.Fatalf("code = %q, want forbidden", env.Error.Code)
	}
	// The run stays open after the refused close.
	if got := decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+open.ID, "", nil, "")); got.Status != "open" {
		t.Fatalf("status after refused close = %q, want open", got.Status)
	}
}

// TestIntegrationRunLazyOutputFetch proves a spilled span output is fetched
// lazily and byte-exactly over GET /v1/runs/{id}/spans/{span_id}/output, with a
// re-verifiable checksum and a non-executable disposition (SPEC-0004 "Large
// outputs MUST be fetched lazily", security headers).
func TestIntegrationRunLazyOutputFetch(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())
	produced := createArtifact(t, srv.URL, "markdown", "joe", "# md")
	created := decodeRun(t, do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "batch", Prompt: "p", StartedAt: fixedRunStart, Spans: fixtureSpans(produced)}),
		"application/json"))

	resp := do(t, http.MethodGet, srv.URL+"/v1/runs/"+created.ID+"/spans/s2/output", "", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fetch span output = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("output content-type = %q, want application/octet-stream", ct)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("span output missing nosniff header")
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("output disposition = %q, want attachment", resp.Header.Get("Content-Disposition"))
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, bigSpanOutput()) {
		t.Fatal("lazily fetched span output differs from ingested bytes")
	}

	// A small inline output streams back too.
	resp = do(t, http.MethodGet, srv.URL+"/v1/runs/"+created.ID+"/spans/s3/output", "", nil, "")
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "{ name: checkout-web }" {
		t.Fatalf("inline output = %q, want the read body", got)
	}
}

// TestIntegrationRunOversizeBatchRejected proves an oversize batch is rejected
// with 413 before it is buffered (SPEC-0004 endpoint security — request-size
// caps).
func TestIntegrationRunOversizeBatchRejected(t *testing.T) {
	srv := testServer(t, Config{BaseURL: "https://cairn.sh", MaxUploadBytes: 1 << 20,
		DefaultTTL: time.Hour, MaxRunRequestBytes: 512}, store.Options{MaxUploadBytes: 1 << 20})

	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "batch", Prompt: strings.Repeat("a", 2048), StartedAt: fixedRunStart}),
		"application/json")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize batch = %d, want 413", resp.StatusCode)
	}
	if env := decodeError(t, resp); env.Error.Code != "payload_too_large" {
		t.Fatalf("code = %q, want payload_too_large", env.Error.Code)
	}
}

// TestIntegrationRunPerSpanUsage pins the per-span usage figures end to end:
// token_count and ttft_ms round-trip through POST /v1/runs and GET
// /v1/runs/{id}, a reported ttft of 0 survives as a measurement (not an
// absence), an unreported one stays absent, and the derived stats sum the
// span tokens and average the reported TTFTs over the same span rows the
// waterfall draws (SPEC-0004 "Derived Run Statistics").
func TestIntegrationRunPerSpanUsage(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())
	ttft0 := 0

	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "batch", Title: "usage round trip", Prompt: "measure the turns",
			Model: "test-model", TokenCount: 9000, StartedAt: fixedRunStart,
			Spans: []spanRequest{
				{SpanID: "s1", Category: "reason", Name: "plan", StartOffsetMS: 0, DurationMS: 1000, TokenCount: 1000, TTFTMS: &ttft0},
				{SpanID: "s2", Category: "exec", Tool: "bash", Name: "run", StartOffsetMS: 1000, DurationMS: 2000, TokenCount: 3000, TTFTMS: intPtr(120)},
				{SpanID: "s3", Category: "read", Tool: "read", Name: "read", StartOffsetMS: 3000, DurationMS: 500, TokenCount: 5000},
			}}),
		"application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d, want 201", resp.StatusCode)
	}
	created := decodeRun(t, resp)

	got := decodeRun(t, do(t, http.MethodGet, srv.URL+"/v1/runs/"+created.ID, "", nil, ""))
	f := flattenSpans(got.Spans)

	if f["s1"].TokenCount != 1000 || f["s1"].TTFTMS == nil || *f["s1"].TTFTMS != 0 {
		t.Fatalf("s1 usage = %+v, want token_count 1000 and ttft_ms 0 (a measurement, not an absence)", f["s1"])
	}
	if f["s2"].TokenCount != 3000 || f["s2"].TTFTMS == nil || *f["s2"].TTFTMS != 120 {
		t.Fatalf("s2 usage = %+v, want token_count 3000 and ttft_ms 120", f["s2"])
	}
	if f["s3"].TokenCount != 5000 || f["s3"].TTFTMS != nil {
		t.Fatalf("s3 usage = %+v, want token_count 5000 and no ttft_ms (unreported stays absent)", f["s3"])
	}

	// Derived stats: the sum over every span's tokens, and the mean over only
	// the spans that reported one ((0 + 120) / 2 = 60).
	if got.Stats.SpanTokenCount != 9000 {
		t.Fatalf("span_token_count = %d, want 9000", got.Stats.SpanTokenCount)
	}
	if got.Stats.AvgTTFTMS != 60 {
		t.Fatalf("avg_ttft_ms = %d, want 60", got.Stats.AvgTTFTMS)
	}
	// The run header's own figure is untouched by the per-span sum.
	if got.Stats.TokenCount != 9000 || got.TokenCount != 9000 {
		t.Fatalf("run token_count = stats %d / header %d, want 9000/9000", got.Stats.TokenCount, got.TokenCount)
	}
}

func intPtr(v int) *int { return &v }

// TestIntegrationRunSpanOutputIsPlainText is cairn#509: REST takes a span's
// output as plain text, exactly as MCP does. It was []byte, so JSON expected
// base64 and a plain-text output holding a space or a colon failed the whole-body
// decode with an opaque "body: is not valid". The alphabet-only cases matter
// most: "OK", "test" and "done" are all valid base64, so a guess-then-fallback
// decoder would have stored decoded junk with no error. This one does not guess.
func TestIntegrationRunSpanOutputIsPlainText(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())

	// A create whose outputs hold spaces, colons, quotes and a newline.
	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		strings.NewReader(`{"mode":"batch","title":"plain text","prompt":"p","started_at":"2026-07-08T12:00:00Z","spans":[
			{"span_id":"s1","category":"exec","tool":"bash","start_offset_ms":0,"duration_ms":10,
			 "output":"ok  \tmsgbrowse\t0.4s\nsecond line: with: colons"},
			{"span_id":"s2","category":"read","start_offset_ms":10,"duration_ms":10,"output":"OK"},
			{"span_id":"s3","category":"read","start_offset_ms":20,"duration_ms":10,"output":"test"},
			{"span_id":"s4","category":"read","start_offset_ms":30,"duration_ms":10,"output":"done"},
			{"span_id":"s5","category":"write","start_offset_ms":40,"duration_ms":10,"output":"{\"key\": \"value\"}"}
		]}`),
		"application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d, want 201", resp.StatusCode)
	}
	created := decodeRun(t, resp)
	got := flattenSpans(created.Spans)

	want := map[string]string{
		"s1": "ok  \tmsgbrowse\t0.4s\nsecond line: with: colons",
		"s2": "OK",
		"s3": "test",
		"s4": "done",
		"s5": `{"key": "value"}`,
	}
	for id, w := range want {
		if got[id].Output != w {
			t.Errorf("%s output = %q, want %q byte-identical", id, got[id].Output, w)
		}
	}

	// The same on an append, including an output over the inline threshold so it
	// spills to a blob and still reads back byte-identical.
	open := decodeRun(t, do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "open", Title: "append", StartedAt: fixedRunStart}), "application/json"))
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		strings.NewReader(`{"spans":[
			{"span_id":"a1","category":"exec","tool":"bash","start_offset_ms":0,"duration_ms":10,"output":"first: line\nsecond: line"},
			{"span_id":"a2","category":"exec","tool":"bash","start_offset_ms":10,"duration_ms":10,"output":"`+strings.Repeat(`x\n`, 12*1024)+`"}
		]}`),
		"application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("append = %d, want 200", resp.StatusCode)
	}
	appended := decodeRun(t, resp)
	af := flattenSpans(appended.Spans)
	if af["a1"].Output != "first: line\nsecond: line" {
		t.Errorf("a1 output = %q, want the plain text kept", af["a1"].Output)
	}
	if af["a2"].OutputRef == nil {
		t.Fatalf("a2 did not spill past the inline threshold: %+v", af["a2"])
	}
	outResp := do(t, http.MethodGet, srv.URL+"/v1/runs/"+open.ID+"/spans/a2/output", "", nil, "")
	body, _ := io.ReadAll(outResp.Body)
	outResp.Body.Close()
	spilled := strings.Repeat("x\n", 12*1024)
	if string(body) != spilled {
		t.Errorf("spilled output = %d bytes, want %d", len(body), len(spilled))
	}
}

// TestIntegrationRunEmptyEnvelopeRejected is cairn#513: a run body that decodes
// to nothing meaningful is a 400 naming the missing fields, and creates no run.
// Go's decoder ignores unknown keys, so a caller that guesses a {"body": ...}
// envelope used to get a 201 with an empty run and all of its content dropped —
// worse than the 400 it should have been. Unknown fields stay allowed, so a
// client sending a field newer than the server is never refused for it.
func TestIntegrationRunEmptyEnvelopeRejected(t *testing.T) {
	cfg := noRateLimit()
	cfg.DevInsecureBearerAuth = true
	srv, subs := subsTestServer(t, cfg, storeOpts(), nil)

	// A guessed envelope: every header field decodes to its zero value.
	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		strings.NewReader(`{"body":{"mode":"batch","title":"guessed","prompt":"p","spans":[{"span_id":"s1","category":"reason","start_offset_ms":0,"duration_ms":5}]}}`),
		"application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("guessed envelope = %d, want 400", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", env.Error.Code)
	}
	fields := map[string]bool{}
	for _, v := range env.Error.Violations {
		fields[v.Field] = true
	}
	for _, want := range []string{"title", "prompt", "spans"} {
		if !fields[want] {
			t.Errorf("violations name %v, want %q among them", fields, want)
		}
	}
	var runs int
	if err := subs.pool.QueryRow(context.Background(), `SELECT count(*) FROM runs`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Errorf("%d runs created; want none", runs)
	}

	// An empty object is the same failure.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{}), "application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty body = %d, want 400", resp.StatusCode)
	}

	// A valid minimal open run — title only — still creates.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs", "joe", strings.NewReader(`{"mode":"open","title":"minimal"}`), "application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("minimal open run = %d, want 201", resp.StatusCode)
	}
	open := decodeRun(t, resp)
	if open.Title != "minimal" || open.Status != "open" {
		t.Fatalf("open run = %+v, want title minimal and status open", open)
	}

	// A batch run with only spans, and one with only a prompt, both create.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		strings.NewReader(`{"spans":[{"span_id":"s1","category":"reason","start_offset_ms":0,"duration_ms":5}]}`),
		"application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("spans-only batch = %d, want 201", resp.StatusCode)
	}
	decodeRun(t, resp)
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs", "joe", strings.NewReader(`{"mode":"open","prompt":"just a prompt"}`), "application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("prompt-only open = %d, want 201", resp.StatusCode)
	}
	decodeRun(t, resp)

	// An unknown field beside a valid header is accepted, not refused.
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs", "joe", strings.NewReader(`{"title":"forward compatible","some_future_field":{"x":1}}`), "application/json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("forward-compatible body = %d, want 201", resp.StatusCode)
	}
	decodeRun(t, resp)
}

// TestIntegrationRunRedactionRejectionNamesTheField is cairn#510: a run field the
// redaction scanner refuses comes back as validation_failed with a violation
// whose field is that span's field, so a caller bisects one field instead of
// the whole body. A scanner with a small scan cap is how a refusal is reached on
// a short field: over the cap is too_large_to_scan, with the cap in bytes
// (SPEC-0017 RD-7, RD-11; SPEC-0019 VE-1, VE-2).
func TestIntegrationRunRedactionRejectionNamesTheField(t *testing.T) {
	sc, err := redact.New(redact.Config{MaxScanBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	cfg := noRateLimit()
	cfg.Redaction = sc
	srv := testServer(t, cfg, store.Options{MaxUploadBytes: 1 << 20})

	resp := do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "batch", Title: "big", Prompt: "p", StartedAt: fixedRunStart,
			Spans: []spanRequest{
				{SpanID: "s1", Category: "reason", StartOffsetMS: 0, DurationMS: 10},
				{SpanID: "s2", Category: "exec", Tool: "bash", StartOffsetMS: 10, DurationMS: 10},
				{SpanID: "s3", Category: "read", StartOffsetMS: 20, DurationMS: 10, Output: strings.Repeat("a", 2048)},
			}}),
		"application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("create = %d, want 400", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", env.Error.Code)
	}
	if len(env.Error.Violations) != 1 {
		t.Fatalf("violations = %+v, want one", env.Error.Violations)
	}
	v := env.Error.Violations[0]
	if v.Field != "spans[2].output" || v.Reason != "too_large_to_scan" {
		t.Fatalf("violation = %+v, want spans[2].output too_large_to_scan", v)
	}
	if v.Limit == nil || fmt.Sprint(v.Limit) != "1024" || v.Unit != "bytes" {
		t.Errorf("violation limit = %v %s, want 1024 bytes", v.Limit, v.Unit)
	}
	if !strings.Contains(env.Error.Message, "spans[2].output") {
		t.Errorf("message = %q, want it to name the field", env.Error.Message)
	}

	// The same refusal on an append, where the field index is that append's own.
	open := decodeRun(t, do(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		jsonReader(t, runRequest{Mode: "open", Title: "live", StartedAt: fixedRunStart}), "application/json"))
	resp = do(t, http.MethodPost, srv.URL+"/v1/runs/"+open.ID+"/spans", "joe",
		jsonReader(t, appendSpansRequest{Spans: []spanRequest{
			{SpanID: "a1", Category: "reason", StartOffsetMS: 0, DurationMS: 10},
			{SpanID: "a2", Category: "read", StartOffsetMS: 10, DurationMS: 10,
				Args: json.RawMessage(`{"path":"` + strings.Repeat("p", 1200) + `"}`)},
		}}),
		"application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("append = %d, want 400", resp.StatusCode)
	}
	env = decodeError(t, resp)
	if len(env.Error.Violations) != 1 || env.Error.Violations[0].Field != "spans[1].args" {
		t.Fatalf("violations = %+v, want spans[1].args", env.Error.Violations)
	}
}
