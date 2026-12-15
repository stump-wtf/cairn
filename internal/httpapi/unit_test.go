package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/cairn/internal/artifact"
	"github.com/stump-wtf/cairn/internal/errs"
	"github.com/stump-wtf/cairn/internal/sharetype"
	"github.com/stump-wtf/cairn/internal/trajectory"
)

func TestRateLimiterTokenBucket(t *testing.T) {
	base := time.Unix(1000, 0)
	cur := base
	rl := &rateLimiter{
		buckets: map[string]*tokenBucket{},
		rate:    1, // 1 token/sec
		burst:   2,
		now:     func() time.Time { return cur },
	}

	if ok, _ := rl.allow("k"); !ok {
		t.Fatal("1st request should be allowed (burst)")
	}
	if ok, _ := rl.allow("k"); !ok {
		t.Fatal("2nd request should be allowed (burst)")
	}
	ok, retry := rl.allow("k")
	if ok {
		t.Fatal("3rd request should be denied")
	}
	if retry <= 0 {
		t.Fatalf("denied request should report a positive Retry-After, got %v", retry)
	}
	// A different key has its own bucket.
	if ok, _ := rl.allow("other"); !ok {
		t.Fatal("independent key should be allowed")
	}
	// After 1 second, one token refills.
	cur = base.Add(time.Second)
	if ok, _ := rl.allow("k"); !ok {
		t.Fatal("after 1s a refilled token should allow the request")
	}
}

func TestRateLimiterEvictsIdleBuckets(t *testing.T) {
	base := time.Unix(1000, 0)
	cur := base
	rl := &rateLimiter{
		buckets:   map[string]*tokenBucket{},
		rate:      1,
		burst:     2,
		idleTTL:   time.Minute,
		lastSweep: base,
		now:       func() time.Time { return cur },
	}

	rl.allow("a")
	rl.allow("b")
	if len(rl.buckets) != 2 {
		t.Fatalf("expected 2 buckets, got %d", len(rl.buckets))
	}

	// Past the idle TTL, a request for a fresh key sweeps the now-idle a and b.
	cur = base.Add(2 * time.Minute)
	rl.allow("c")
	if _, ok := rl.buckets["a"]; ok {
		t.Fatal("idle bucket a should have been evicted")
	}
	if _, ok := rl.buckets["b"]; ok {
		t.Fatal("idle bucket b should have been evicted")
	}
	if _, ok := rl.buckets["c"]; !ok {
		t.Fatal("the active bucket c must remain")
	}
}

func TestURLScheme(t *testing.T) {
	s := New(nil, nil, nil, Config{BaseURL: "https://cairn.sh/"}, slog.Default())
	tests := []struct {
		name       string
		shareType  artifact.ShareType
		id         string
		wantWebURL string
		wantMCP    string
	}{
		{"file", artifact.TypeFile, "abc123XY", "https://cairn.sh/abc123XY", "mcp://cairn/abc123XY"},
		{"markdown", sharetype.KeyMarkdown, "md345678", "https://cairn.sh/md345678", "mcp://cairn/md345678"},
		{"trajectory", sharetype.KeyTrajectory, "run45678", "https://cairn.sh/run/run45678", "mcp://cairn/run/run45678"},
		{"webhook", sharetype.KeyWebhook, "hk456789", "https://cairn.sh/hk456789", "mcp://cairn/hook/hk456789"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &artifact.Artifact{PublicID: tc.id, ShareType: tc.shareType}
			if got := s.webURL(a); got != tc.wantWebURL {
				t.Errorf("webURL = %q, want %q", got, tc.wantWebURL)
			}
			if got := s.mcpHandle(a); got != tc.wantMCP {
				t.Errorf("mcpHandle = %q, want %q", got, tc.wantMCP)
			}
		})
	}
}

func TestDevActorAuthenticator(t *testing.T) {
	a := DevActorAuthenticator{}

	// No credentials.
	if _, err := a.Authenticate(httptest.NewRequest(http.MethodPost, "/v1/artifacts", nil)); !errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("missing bearer should be unauthorized, got %v", err)
	}
	// Empty token.
	r := httptest.NewRequest(http.MethodPost, "/v1/artifacts", nil)
	r.Header.Set("Authorization", "Bearer ")
	if _, err := a.Authenticate(r); !errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("empty bearer should be unauthorized, got %v", err)
	}
	// The dev shortcut trusts the raw token AS the actor id, server-derived
	// channel. This is the INSECURE behavior gated behind the dev flag.
	r = httptest.NewRequest(http.MethodPost, "/v1/artifacts", nil)
	r.Header.Set("Authorization", "Bearer alice")
	p, err := a.Authenticate(r)
	if err != nil {
		t.Fatalf("valid bearer: %v", err)
	}
	if p.ActorID != "alice" {
		t.Errorf("actor = %q, want alice", p.ActorID)
	}
	if p.Channel != artifact.ChannelAPI {
		t.Errorf("channel = %q, want %q (server-derived)", p.Channel, artifact.ChannelAPI)
	}
	if p.HasScope(scopeSharingManage) {
		t.Error("dev principal must not carry sharing:manage")
	}
}

func TestRequireAuthRejectsUnauthenticated(t *testing.T) {
	s := New(nil, nil, nil, Config{}, slog.Default())
	called := false
	h := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/artifacts", nil))

	if called {
		t.Fatal("wrapped handler must not run without authentication")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if env.Error.Code != errs.CodeUnauthorized {
		t.Fatalf("code = %q, want unauthorized", env.Error.Code)
	}
}

func TestStatusFor(t *testing.T) {
	tests := []struct {
		code errs.Code
		want int
	}{
		{errs.CodeNotFound, 404},
		{errs.CodeUnauthorized, 401},
		{errs.CodeForbidden, 403},
		{errs.CodeValidation, 400},
		{errs.CodeConflict, 409},
		{errs.CodePayloadTooLarge, 413},
		{errs.CodeRateLimited, 429},
		{errs.CodeInternal, 500},
		{errs.Code("weird"), 500},
	}
	for _, tc := range tests {
		if got := statusFor(tc.code); got != tc.want {
			t.Errorf("statusFor(%q) = %d, want %d", tc.code, got, tc.want)
		}
	}
}

// TestMessageForErr pins the conflict message narrowing (cairn#512): a closed run
// says so, and every other conflict keeps the uniform "conflict". The sentinel
// decides, never the error's string, so a wrapped ErrRunClosed still names the
// reason.
func TestMessageForErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"closed run append", fmt.Errorf("trajectory: append to run abc: %w", trajectory.ErrRunClosed), "run is closed; appends are refused"},
		{"close of a closed run", fmt.Errorf("trajectory: close run abc: %w", trajectory.ErrRunClosed), "run is closed; appends are refused"},
		{"bare conflict", errs.ErrConflict, "conflict"},
		{"an unnamed conflict sentinel", errs.New(errs.CodeConflict, "something else happened"), "conflict"},
		{"not found", errs.ErrNotFound, "not found or expired"},
		{"validation", errs.ErrValidation, "the request was invalid"},
		{"forbidden", trajectory.ErrNotOwner, "forbidden"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := messageForErr(tc.err); got != tc.want {
				t.Errorf("messageForErr(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// TestConsentCSP pins consentCSP's origin-widening behavior, including the
// #64 hardening: the origin is rebuilt from Scheme + Hostname() + a
// validated port rather than the raw (unvalidated-charset) u.Host, and any
// host that fails the hostname-charset check falls back to the strict
// webCSP instead of emitting a malformed form-action directive.
func TestConsentCSP(t *testing.T) {
	tests := []struct {
		name        string
		redirectURI string
		wantOrigin  string // "" means "falls back to plain webCSP"
	}{
		{"plain https host", "https://client.example/cb", "https://client.example"},
		{"https host with port", "https://client.example:8443/cb", "https://client.example:8443"},
		{"loopback with port", "http://127.0.0.1:53682/cb", "http://127.0.0.1:53682"},
		{"ipv6 literal with port", "http://[::1]:8080/cb", "http://[::1]:8080"},
		{"private-use scheme, hostless", "wtf.stump.jackfield:/oauth-callback", "wtf.stump.jackfield:"},
		{"private-use scheme with host", "com.example.app://cb/path", "com.example.app:"},
		{"single-label scheme, hostless", "myapp:/cb", ""},
		{"empty redirect uri", "", ""},
		{"unparsable", "http://[::1", ""},
		{"missing host", "file:///etc/passwd", ""},
		// #64: a semicolon-in-host redirect_uri (which ValidateRedirectURI
		// now rejects at registration) must never make it into a malformed
		// CSP header — consentCSP falls back to the strict default.
		{"semicolon in host", "https://a;b/c", ""},
		{"angle bracket in host", "https://a<b>.example/cb", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := consentCSP(tc.redirectURI)
			if tc.wantOrigin == "" {
				if got != webCSP {
					t.Errorf("consentCSP(%q) = %q, want plain webCSP fallback", tc.redirectURI, got)
				}
				return
			}
			want := strings.Replace(webCSP, "form-action 'self'", "form-action 'self' "+tc.wantOrigin, 1)
			if got != want {
				t.Errorf("consentCSP(%q) = %q, want %q", tc.redirectURI, got, want)
			}
			// The header must be well-formed: no bare ';' or unmatched quote
			// artifacts introduced by a bad host, and no whitespace inside
			// the injected origin token itself.
			if strings.Contains(tc.wantOrigin, " ") {
				t.Fatalf("test bug: wantOrigin %q contains a space", tc.wantOrigin)
			}
		})
	}
}

// TestOrderCategories pins the render order the legend and the time-by-category
// breakdown share: the recommended categories first in their fixed order (so a
// legend reads the same across runs), then whatever the agent invented, sorted
// so the output is deterministic rather than Go map-iteration order. Categories
// the run never used are dropped — a legend that lists unused colors is noise.
//
// Governing: ADR-0009 (open category set), SPEC-0004 REQ "Waterfall legend
// covers the categories a run used"
func TestOrderCategories(t *testing.T) {
	got := orderCategories(map[trajectory.Category]int64{
		"vibes": 5, "write": 4, "reason": 3, "bikeshed": 2, "search": 1, "audit": 0,
	})
	want := []trajectory.Category{
		// recommended, in RecommendedCategories order (reason … write, search …)
		"reason", "write", "search",
		// the rest, alphabetically
		"audit", "bikeshed", "vibes",
	}
	if len(got) != len(want) {
		t.Fatalf("orderCategories = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orderCategories = %v, want %v", got, want)
		}
	}

	// A zero-duration category is still returned: the waterfall draws its spans,
	// so the legend must still explain its color. (The caller drops it from the
	// stacked bar, where a 0% segment would be invisible.)
	if got[3] != "audit" {
		t.Errorf("a 0ms category must survive ordering for the legend; got %v", got)
	}

	if len(orderCategories(map[trajectory.Category]int64{})) != 0 {
		t.Error("an empty run should produce an empty category order, not a default list")
	}

	// The workflow-phase vocabulary orders as recommended, not as invented: a
	// run labelled entirely in SDLC phases (the shape a client left to its own
	// devices actually produces) must render in workflow order ahead of
	// anything genuinely unrecognised, not alphabetically among it.
	phases := orderCategories(map[trajectory.Category]int64{
		"delivery": 1, "research": 2, "implementation": 3, "zzz-invented": 4,
	})
	wantPhases := []trajectory.Category{"research", "implementation", "delivery", "zzz-invented"}
	for i := range wantPhases {
		if i >= len(phases) || phases[i] != wantPhases[i] {
			t.Fatalf("phase ordering = %v, want %v", phases, wantPhases)
		}
	}
}

// TestFormatSpanArgs pins the args-rendering rules the activity stream depends
// on (SPEC-0004 REQ "Activity Stream": the stream MUST show a span's `args`).
// Args were previously ingested, stored, and returned by the API, then dropped
// by the viewer — a span arrived carrying {"repo":"…","issue":"227"} and the
// page showed none of it.
//
// The empty-object case is the one that matters in practice: agents routinely
// send `{}` on spans that take no arguments, and a labelled, bordered block of
// `{}` on every such span is pure noise.
func TestFormatSpanArgs(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want string
	}{
		"absent":       {"", ""},
		"null":         {"null", ""},
		"empty object": {"{}", ""},
		"empty array":  {"[]", ""},
		"whitespaced":  {"  {}  ", ""},
		"object":       {`{"issue":"227"}`, "{\n  \"issue\": \"227\"\n}"},
		"indents":      {`{"a":{"b":1}}`, "{\n  \"a\": {\n    \"b\": 1\n  }\n}"},
		"malformed":    {`{not json`, `{not json`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := formatSpanArgs(json.RawMessage(tc.in)); got != tc.want {
				t.Errorf("formatSpanArgs(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRunSpanSchemaAdvertisesEveryCategory is a drift guard between three
// places that must agree on the category vocabulary: trajectory.go (the Go
// constants), trajectory.css (the palette), and the `category` jsonschema tag
// on mcpRunSpanInput (the only one of the three an ingesting agent ever sees).
//
// The tag has to be a literal — struct tags cannot be computed — so nothing but
// a test stops someone adding a category and leaving agents unable to discover
// it. That is exactly the failure this whole change exists to fix, so it gets a
// test rather than a comment asking people to remember.
func TestRunSpanSchemaAdvertisesEveryCategory(t *testing.T) {
	field, ok := reflect.TypeOf(mcpRunSpanInput{}).FieldByName("Category")
	if !ok {
		t.Fatal("mcpRunSpanInput has no Category field")
	}
	desc := field.Tag.Get("jsonschema")
	if desc == "" {
		t.Fatal("Category needs a jsonschema description — it is the only category guidance an agent gets")
	}
	for _, cat := range trajectory.RecommendedCategories {
		if !strings.Contains(desc, string(cat)) {
			t.Errorf("category %q is recommended but absent from the run_create schema description", cat)
		}
	}
}

// TestRunSpanSchemaDescribesEveryField pins that no span field ships bare. A
// field with no description is one an agent has to guess at, and the run that
// prompted this change was produced entirely by plausible guessing.
func TestRunSpanSchemaDescribesEveryField(t *testing.T) {
	typ := reflect.TypeOf(mcpRunSpanInput{})
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).Tag.Get("jsonschema") == "" {
			t.Errorf("mcpRunSpanInput.%s has no jsonschema description", typ.Field(i).Name)
		}
	}
}

// TestRunCapturePrompt covers the `run_capture` prompt handler: it must serve
// the full vocabulary (both lists, derived from the trajectory package rather
// than retyped), must state the output rule that the schema alone kept failing
// to convey, and must survive being called with no arguments at all.
func TestRunCapturePrompt(t *testing.T) {
	s := New(nil, nil, nil, Config{}, slog.Default())

	res, err := s.mcpRunCapturePrompt(context.Background(), nil)
	if err != nil {
		t.Fatalf("prompt with nil request: %v", err)
	}
	if len(res.Messages) == 0 {
		t.Fatal("prompt returned no messages")
	}
	text, ok := res.Messages[0].Content.(*mcp.TextContent)
	if !ok {
		t.Fatalf("prompt content = %T, want *mcp.TextContent", res.Messages[0].Content)
	}
	body := text.Text

	for _, cat := range trajectory.RecommendedCategories {
		if !strings.Contains(body, string(cat)) {
			t.Errorf("run_capture prompt omits the recommended category %q", cat)
		}
	}
	// The two failures that produced an unreadable run in the first place.
	if !strings.Contains(body, "output") {
		t.Error("run_capture prompt must tell the agent to populate output")
	}
	if !strings.Contains(body, "One span per turn") {
		t.Error("run_capture prompt must state the span-granularity rule")
	}
	// The transport rule from the 4 MB single-call stress test: granularity
	// says "many spans", so the very next thing said must be "page them".
	if !strings.Contains(body, "Mind the transport") || !strings.Contains(body, "run_append_spans` in batches") {
		t.Error("run_capture prompt must steer large captures to paged appends, never one huge MCP call")
	}

	// The optional `task` argument is woven in when supplied.
	// The prompt is self-sufficient — no task argument needed.
	if !strings.Contains(body, "current session") {
		t.Error("run_capture prompt should reference the current session as the run to capture")
	}
}

// TestPromptCategoryIsRecommendedAndLast pins `prompt` as part of the workflow
// vocabulary and, with `wait`, at the end of it — both describe elapsed time
// rather than work, so they sort after the phases that describe effort.
func TestPromptCategoryIsRecommendedAndLast(t *testing.T) {
	last := trajectory.PhaseCategories[len(trajectory.PhaseCategories)-1]
	if last != trajectory.CategoryPrompt {
		t.Errorf("last phase category = %q, want prompt", last)
	}
	var found bool
	for _, c := range trajectory.RecommendedCategories {
		if c == trajectory.CategoryPrompt {
			found = true
		}
	}
	if !found {
		t.Error("prompt must be a recommended category so the palette maps it and the schema advertises it")
	}
}

// TestBuildTimelineCollapsesIdleAndPromptTime pins the overview strip's axis.
//
// The run this was built for spent 310 of its 611 minutes on the human typing,
// including one 155-minute pause that alone owned a quarter of the timeline. On
// a wall-clock axis that leaves the actual work crushed into the margins with a
// wide empty band through the middle, which is exactly what it looked like.
func TestBuildTimelineCollapsesIdleAndPromptTime(t *testing.T) {
	rows := []waterfallRow{
		{SpanID: "a", Category: "research", StartMS: 0, DurMS: 10_000},
		// A 100× longer human pause than the work either side of it.
		{SpanID: "p", Category: "prompt", StartMS: 10_000, DurMS: 1_000_000},
		{SpanID: "b", Category: "implementation", StartMS: 1_010_000, DurMS: 10_000},
	}
	ticks, longest, label, collapsedWall := buildTimeline(rows)
	if len(ticks) != 3 {
		t.Fatalf("got %d ticks, want one per span", len(ticks))
	}
	// The yardstick every bar is measured against must EXCLUDE prompt spans.
	// Scaling a 10s command against a 1000s pause puts it at 1% — straight back
	// to the invisible stub this whole change exists to fix.
	if longest != 10_000 {
		t.Errorf("longest span = %d, want the longest WORK span (10000); a prompt must never set the bar scale", longest)
	}
	if label == "" {
		t.Error("expected a human-readable longest-span label for the hint line")
	}
	// The axis the flame graph is drawn on covers WORKING time only. Uncollapsed
	// it would be 1,020,000ms; the two 10s spans plus one collapsed gap stub is
	// a small fraction of that.
	if collapsedWall > 100_000 {
		t.Errorf("collapsed axis = %dms; the 1000s prompt was not collapsed out", collapsedWall)
	}
	// And the rows carry exact millisecond positions on it — percentages were
	// tried and rounded a 7s span on a 5000s axis to 0.0%.
	if rows[2].PosMS <= rows[0].PosMS {
		t.Errorf("second work span at %dms must follow the first at %dms", rows[2].PosMS, rows[0].PosMS)
	}
	if rows[2].PosMS > collapsedWall {
		t.Errorf("span position %dms lies outside the %dms axis", rows[2].PosMS, collapsedWall)
	}

	pos := func(id string) float64 {
		for _, k := range ticks {
			if k.SpanID == id {
				var f float64
				_, _ = fmt.Sscanf(k.PosPct, "%f", &f)
				return f
			}
		}
		t.Fatalf("no tick for %q", id)
		return 0
	}
	// Uncollapsed, `b` would sit at 1_010_000/1_020_000 ≈ 99% — jammed against
	// the right edge with everything before it invisible. Collapsed, the two
	// 10s spans should sit at opposite ends of a mostly-work axis.
	if pos("a") != 0 {
		t.Errorf("first span should anchor the axis, got %v%%", pos("a"))
	}
	if p := pos("b"); p > 80 {
		t.Errorf("second work span at %v%% — the prompt gap was not collapsed", p)
	}
	if p := pos("p"); p >= pos("b") {
		t.Errorf("prompt tick at %v%% must still precede the work that follows it", p)
	}
}

// TestBuildTimelineEdgeCases covers the degenerate inputs the happy-path test
// does not reach. Each one has crashed or produced silent garbage in a
// predecessor of this code.
// TestBuildTimelineGapStubScalesWithMedian pins the collapsed-gap stub to the
// MEDIAN work span rather than the active total. The old active/200 stub grew
// with the run: a 1500s-active run of 0.2s tool calls got a 7.5s stub, and at
// a zoom whose visible window is ~30 medians (~6s) every collapsed gap was
// wider than the whole viewport — the graph read as empty space.
func TestBuildTimelineGapStubScalesWithMedian(t *testing.T) {
	// A Karakeep-shaped run: a few long turns push the active total up while
	// the median span stays tiny, with a real ~3s think-gap before each call.
	rows := []waterfallRow{{SpanID: "turn", Category: "reason", StartMS: 0, DurMS: 500_000}}
	cursor := 500_000
	for i := 0; i < 100; i++ {
		cursor += 3_000 // uncaptured inference gap
		rows = append(rows, waterfallRow{SpanID: fmt.Sprintf("c%d", i), Category: "tool", StartMS: cursor, DurMS: 200})
		cursor += 200
	}
	_, _, _, wall := buildTimeline(rows)

	spanSum := 500_000 + 100*200
	// Median span is 200ms, so each of the 100 gaps must collapse to the 100ms
	// clamp floor — not survive at 3s (the old stub was 5.2s here, preserving
	// them all and adding five minutes of empty axis).
	if wall > spanSum+100*500 {
		t.Errorf("collapsed wall = %dms; think-gaps were not collapsed against the median (span sum %dms)", wall, spanSum)
	}
	if wall < spanSum {
		t.Errorf("collapsed wall = %dms is smaller than the spans it contains (%dms)", wall, spanSum)
	}
}

func TestBuildTimelineEdgeCases(t *testing.T) {
	t.Run("empty rows return zero values without panicking", func(t *testing.T) {
		ticks, longest, label, wall := buildTimeline(nil)
		if ticks != nil {
			t.Errorf("expected nil ticks for empty input, got %d", len(ticks))
		}
		if longest != 0 || label != "" || wall != 0 {
			t.Errorf("expected zero returns, got longest=%d label=%q wall=%d", longest, label, wall)
		}
	})

	t.Run("all-prompt spans produce a floor yardstick without crashing", func(t *testing.T) {
		// No work spans means the p95 computation has an empty slice. The
		// yardstick must fall back to 1, not panic on an empty sort.
		rows := []waterfallRow{
			{SpanID: "p1", Category: "prompt", StartMS: 0, DurMS: 5_000},
			{SpanID: "p2", Category: "prompt", StartMS: 5_000, DurMS: 10_000},
		}
		ticks, longest, _, wall := buildTimeline(rows)
		if longest < 1 {
			t.Fatalf("yardstick must be at least 1 even with no work spans, got %d", longest)
		}
		if len(ticks) != 2 {
			t.Errorf("expected a tick per prompt span, got %d", len(ticks))
		}
		if wall < 1 {
			t.Errorf("collapsed wall must be at least 1, got %d", wall)
		}
	})

	t.Run("single work span anchors the axis at zero", func(t *testing.T) {
		rows := []waterfallRow{
			{SpanID: "solo", Category: "research", StartMS: 0, DurMS: 42_000},
		}
		ticks, longest, _, wall := buildTimeline(rows)
		if longest != 42_000 {
			t.Errorf("yardstick = %d, want 42000 (the only span)", longest)
		}
		if rows[0].PosMS != 0 {
			t.Errorf("first span must anchor at PosMS=0, got %d", rows[0].PosMS)
		}
		if wall != 42_000 {
			t.Errorf("wall = %d, want 42000", wall)
		}
		if len(ticks) != 1 || ticks[0].SpanID != "solo" {
			t.Errorf("expected one tick for the single span, got %v", ticks)
		}
	})

	t.Run("collapsed wall is never zero", func(t *testing.T) {
		// A zero-duration span and a zero-start prompt: the collapse logic
		// must still produce a wall >= 1, or the client divides by zero.
		rows := []waterfallRow{
			{SpanID: "z", Category: "research", StartMS: 0, DurMS: 0},
		}
		_, _, _, wall := buildTimeline(rows)
		if wall < 1 {
			t.Fatalf("wall = %d; must be at least 1 to avoid client-side div-by-zero", wall)
		}
	})

	t.Run("prompt span gets a position on the collapsed axis", func(t *testing.T) {
		rows := []waterfallRow{
			{SpanID: "w1", Category: "research", StartMS: 0, DurMS: 5_000},
			{SpanID: "p", Category: "prompt", StartMS: 5_000, DurMS: 100_000},
			{SpanID: "w2", Category: "implementation", StartMS: 105_000, DurMS: 5_000},
		}
		ticks, _, _, _ := buildTimeline(rows)
		var promptTick *timelineTick
		for i := range ticks {
			if ticks[i].SpanID == "p" {
				promptTick = &ticks[i]
			}
		}
		if promptTick == nil {
			t.Fatal("no tick produced for the prompt span")
		}
		// The prompt tick must sit between the two work spans on the axis.
		var w1Pos, w2Pos float64
		for _, tk := range ticks {
			var f float64
			_, _ = fmt.Sscanf(tk.PosPct, "%f", &f)
			if tk.SpanID == "w1" {
				w1Pos = f
			}
			if tk.SpanID == "w2" {
				w2Pos = f
			}
		}
		var promptPos float64
		_, _ = fmt.Sscanf(promptTick.PosPct, "%f", &promptPos)
		if promptPos <= w1Pos || promptPos >= w2Pos {
			t.Errorf("prompt at %.1f%% must sit between w1 (%.1f%%) and w2 (%.1f%%)",
				promptPos, w1Pos, w2Pos)
		}
	})
}

// The scrubber's aria-valuemax is the run's collapsed working time in whole
// seconds. It is rounded UP with a floor of 1 so a short run still gets a
// movable slider: truncation gave anything under a second valuemax="0", which
// equals valuemin and announces as an unmovable control — the precise defect
// adding role="slider" was meant to fix (#61).
func TestCollapsedWallSecsNeverDegenerate(t *testing.T) {
	for _, tc := range []struct {
		name string
		ms   int
		want int
	}{
		{"no working time at all", 0, 0},
		{"a single millisecond still gets a second", 1, 1},
		{"sub-second run rounds up", 400, 1},
		{"just over a second rounds up", 1001, 2},
		{"whole seconds are exact", 30000, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collapsedWallSecs(tc.ms)
			if got != tc.want {
				t.Errorf("collapsed wall %dms → %ds, want %ds", tc.ms, got, tc.want)
			}
		})
	}
}

// TestA2UIBodylessHint pins the redirect hint for each bodyless share type to
// a surface that actually exists: a trajectory's a2ui surface is keyed "run",
// and a webhook stream has no a2ui surface at all — a hint naming "the
// trajectory a2ui surface" or "the webhook a2ui surface" would send a caller
// to a URI no matcher accepts.
func TestA2UIBodylessHint(t *testing.T) {
	cases := []struct {
		shareType artifact.ShareType
		want      string
	}{
		{artifact.TypeTrajectory, "use cairn://run/abc123/a2ui instead"},
		{artifact.TypeBundle, "use cairn://bundle/abc123/a2ui instead"},
		{artifact.TypeWebhook, "webhook streams have no a2ui surface; read mcp://cairn/hook/abc123 instead"},
	}
	for _, tc := range cases {
		if got := a2uiBodylessHint("abc123", tc.shareType); got != tc.want {
			t.Errorf("a2uiBodylessHint(%s) = %q, want %q", tc.shareType, got, tc.want)
		}
	}
}

// TestRunSpanOrderDocumented pins the span-ordering rule the schemas and the
// run_capture prompt state (cairn#514): seq is arrival order per parent, so spans
// are sent in the order they started. The old text claimed order did not matter,
// which was false and left an agent posting a batch out of order with a timeline
// whose sibling order did not match.
func TestRunSpanOrderDocumented(t *testing.T) {
	create := fieldTag(t, mcpRunCreateInput{}, "Spans")
	appendIn := fieldTag(t, mcpRunAppendInput{}, "Spans")
	span := fieldTag(t, mcpRunSpanInput{}, "StartOffsetMS")

	for name, desc := range map[string]string{"run_create.spans": create, "run_append_spans.spans": appendIn} {
		if strings.Contains(desc, "Order does not matter") {
			t.Errorf("%s still says order does not matter: %q", name, desc)
		}
		if !strings.Contains(desc, "order they ") {
			t.Errorf("%s does not say to send spans in start order: %q", name, desc)
		}
	}
	if !strings.Contains(span, "arrival order") {
		t.Errorf("start_offset_ms description does not mention arrival order: %q", span)
	}

	s := New(nil, nil, nil, Config{}, slog.Default())
	res, err := s.mcpRunCapturePrompt(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	text := res.Messages[0].Content.(*mcp.TextContent).Text
	if !strings.Contains(text, "in the order they started") {
		t.Error("the run_capture prompt does not state the ordering rule")
	}
	if strings.Contains(text, "Order does not matter") {
		t.Error("the run_capture prompt still says order does not matter")
	}
}

// fieldTag reads a struct field's jsonschema description.
func fieldTag(t *testing.T, v any, name string) string {
	t.Helper()
	f, ok := reflect.TypeOf(v).FieldByName(name)
	if !ok {
		t.Fatalf("%T has no field %s", v, name)
	}
	return f.Tag.Get("jsonschema")
}
