package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/cairn/internal/annotation"
	"github.com/stump-wtf/cairn/internal/artifact"
	"github.com/stump-wtf/cairn/internal/errs"
	"github.com/stump-wtf/cairn/internal/sharetype"
	"github.com/stump-wtf/cairn/internal/trajectory"
)

// The trajectory viewer (SPEC-0004, ADR-0011): the MVP's keystone body slot.
// Unlike a bodied share type — whose viewer renders from a single streamed body
// via the ADR-0002 BodyViewer capability — a trajectory is bodyless: its render
// data is the ordered span tree the trajectory service reconstructs from the
// spans table, plus derived run stats. The BodyViewer(io.Reader) seam cannot
// carry that tree, so the viewer resolves through the trajectory service the web
// server already holds (the same service the /v1/runs* surface projects). It is
// still driven by registry DATA, not a switch on the type key: the /run/{id}
// route is reachable only for artifacts whose registry web URL-prefix is "run"
// (URLPrefixFor), which only the trajectory type declares — exactly as the
// bare-scheme shell route owns the empty-prefix types (ADR-0002, ADR-0005).
//
// The whole page is server-rendered so the waterfall, the activity stream, the
// run stats, and the comment thread are all present and readable with no
// JavaScript (SPEC-0001 REQ "Progressive Enhancement"); trajectory.js only
// layers on the span↔stream cross-highlight, the reaction/comment pickers, and —
// for a live run — the SSE incremental span append and its aria-live
// announcements.
//
// Governing: ADR-0011 (server-rendered viewer fragments), ADR-0002 (registry
// resolution; no switch on type), ADR-0006 (unified annotation layer: reactions
// on turns/tool calls, comments on spans/selections), ADR-0007 (link-capability
// read, uniform 404), SPEC-0004 (Trajectory Share), SPEC-0001 (app shell,
// a11y), SPEC-0006 (registry-gated anchors).

// Every category swatch color lives in trajectory.css keyed on [data-cat], so
// the server-rendered rows and the JS-appended live spans read one palette and
// Go never owns a rendered color. A category in neither recommended vocabulary
// is colored by trajectory.js from a hash of its name (ADR-0009) — also outside
// Go, for the same reason.

// trajectoryView is the fully server-computed view model the trajectory template
// renders. Every field is derived from the run tree + the annotation service, so
// the page carries no client data layer (ADR-0011).
type trajectoryView struct {
	// Header chrome (shared shell contract).
	ID        string
	Badge     string
	Title     string
	TypeLabel string // the share-type key, the data-type hook
	TypeName  string // the reader-facing type name ("run" — #68)
	WebURL    string
	MCPHandle string
	MetaLine  string

	// Live state: an open run streams; a closed run is complete (SPEC-0004).
	Live bool

	// Waterfall header + geometry.
	Model         string
	SubAgentCount int
	ToolCallCount int
	Ticks         []rulerTick
	Waterfall     []waterfallRow
	// Timeline is the overview strip under the waterfall: one tick per span,
	// positioned on a WORKING-TIME axis with idle and prompt time collapsed
	// out. It carries the "when" that the bars stopped encoding once they
	// switched to showing duration (see waterfallRow.DurPct).
	Timeline    []timelineTick
	LongestSpan string
	// CollapsedWallMS is the total working time the flame graph's axis spans,
	// idle and prompt time removed. The client turns each row's PosMS/DurMS into
	// geometry against it.
	CollapsedWallMS int
	// CollapsedWallSecs is CollapsedWallMS rendered as the slider's
	// aria-valuemax, in whole seconds (the scrubber announces position as a
	// time, and milliseconds would read as noise to a screen reader).
	CollapsedWallSecs int

	// Activity stream (the user prompt turn followed by the span rows).
	Prompt      string
	PromptReact reactionCluster
	Stream      []streamRow

	// Right RUN panel.
	Provenance provenanceLine
	ExpiresIn  string
	Stats      []statTile
	Categories []categorySeg
	TokenCount string

	// Legend is the waterfall's category legend: the categories this run used,
	// in orderCategories order. Derived per-run rather than fixed, because the
	// category set is open (ADR-0009) — a hard-coded legend would omit an
	// agent's own categories and advertise colors the run never uses.
	Legend []string

	// Comments + composer gating.
	Comments      []commentLine
	CommentCount  int
	ReactionCount int
	Authenticated bool
	Actor         string
	CSRFToken     string

	// ShareDialog is the Share button's view model (#46), the same shared
	// partial the generic shell renders (SPEC-0001 REQ "Share Affordance":
	// "Works on both the generic shell and the trajectory viewer").
	ShareDialog shareDialogView
}

// rulerTick is one time-axis label at a fractional position across the track.
type rulerTick struct {
	Label string
	Pct   string
}

// waterfallRow is one span bar in the pinned waterfall, positioned by percentage
// of wall time so the same run lays out identically every render (SPEC-0004
// "Deterministic layout").
type waterfallRow struct {
	SpanID     string
	Name       string
	Category   string
	Tool       string
	Depth      int
	IsChild    bool
	IsSubAgent bool
	// StartMS/DurMS are the raw offsets; trajectory.js lays out every bar's
	// left/width from these against the wall time it derives as max(start+dur),
	// so the initial render and a live-appended span share one layout path and a
	// late span that extends the timeline re-proportions the whole waterfall.
	StartMS int
	DurMS   int
	// PosMS is the bar's left edge on the collapsed working-time axis, in
	// MILLISECONDS — not a percentage. Percentages were tried and are unusable
	// here: a 7s span on a 5000s axis is 0.14%, and formatting that to one
	// decimal rounds it to 0.0, so every bar in a long run collapsed to the
	// minimum width and the ruler read 0.0s across the board. Milliseconds are
	// exact, and the client divides by CollapsedWallMS at render time.
	PosMS int
	// DurPct is the width against the p95 yardstick, kept as the no-JS fallback:
	// without the pan the track is only as wide as the viewport, where an axis
	// width would be sub-pixel, so a JS-less reader still gets a legible
	// duration-relative bar rather than 800 identical stubs.
	DurPct string
	// Clipped reports the span is longer than the p95 yardstick, so its bar
	// fills the track rather than reading as an exact proportion. The duration
	// text beside it is always the real figure.
	Clipped  bool
	Duration string
}

// timelineTick is one span on the overview strip: where it sits on the
// collapsed working-time axis, and how much of that axis it occupies.
type timelineTick struct {
	SpanID   string
	Category string
	PosPct   string
	WidPct   string
}

// streamRow is one activity-stream turn: a role marker + a collapsible card. A
// sub-agent row nests its child rows. Each row may carry a reaction cluster
// (turn or tool-call anchor) and is comment-targetable on its span anchor.
type streamRow struct {
	SpanID   string
	Role     string // user | assistant | reason | tool | sub-agent
	Category string
	Tool     string
	Name     string
	Meta     string // "· 2.9s", "· 2 tools · 10.6s", "· 2.9s · 1.2k tok · ttft 340ms"
	// DurMS is the span's own duration, rendered as data-dur-ms so
	// trajectory.js can recompute a sub-agent's "N tools · Xs" Meta line when a
	// live child streams in under it, without re-parsing the rendered Meta text
	// (#38 review note 2). TokenCount/TTFTMS ride along as data attributes for
	// the same recompute.
	DurMS      int
	TokenCount int64
	TTFTMS     *int
	Body       string // inline output / reasoning prose (escaped by the template)
	// Args is the span's structured arguments, pretty-printed for display and
	// empty when the span carried none (or carried only an empty object).
	// SPEC-0004 REQ "Activity Stream" requires the stream to show a span's args
	// alongside its output; they were previously ingested, stored, and returned
	// by the API but silently dropped by the viewer.
	Args string
	// Empty reports that this row has nothing at all to reveal — no args, no
	// body, no spilled output, no produced artifact, no children. The template
	// renders an explicit empty state rather than a collapsible that opens onto
	// blank space, which reads as a broken page instead of a thin capture.
	Empty bool
	// Spilled reports the body lives in a content-addressed blob fetched lazily
	// on expand (SPEC-0004 "Large outputs MUST be fetched lazily"); OutputURL is
	// where trajectory.js fetches it.
	Spilled       bool
	OutputURL     string
	OpenByDefault bool
	// Artifact cross-link (write span → produced markdown share, SPEC-0004
	// "Produced-Artifact Link").
	Artifact *artifactCard
	// Reaction anchor + current tallies. Turn rows anchor reactions to
	// trajectory_turn; tool/sub-agent/write rows to trajectory_toolcall.
	React    reactionCluster
	Children []streamRow
}

// artifactCard is the write→artifact cross-link (design t7a: MD chip + filename +
// SHARED badge, opening the produced markdown share).
type artifactCard struct {
	ID       string
	Filename string
	URL      string
}

// reactionCluster is a labeled group of reaction pills plus the anchor a new
// reaction attaches to. AnchorType/SpanID drive the /v1 reaction POST the picker
// issues; an empty SpanID means the whole-artifact anchor.
type reactionCluster struct {
	AnchorType string
	SpanID     string
	Label      string // accessible group name, e.g. "Reactions on npm ls"
	Pills      []reactionPill
}

// reactionPill is one emoji tally on an anchor: its count and whether the viewer
// already reacted (the toggle state the picker flips).
type reactionPill struct {
	Emoji   string
	Count   int
	Reacted bool
}

// statTile is one RUN-STATS figure (2×2 grid): a value, its unit, and a label.
type statTile struct {
	Value string
	Unit  string
	Label string
	Title string // tooltip for values that need explanation (e.g. "not reported")
}

// categorySeg is one segment of the TIME BY CATEGORY stacked bar and its legend
// row (SPEC-0004 "Derived Run Statistics": time-by-category sums the same span
// rows the waterfall draws).
type categorySeg struct {
	Category string
	Pct      string
	Duration string
}

// orderCategories puts the categories a run used into a stable render order:
// the recommended, color-mapped ones first in trajectory.RecommendedCategories
// order (so the legend reads the same across runs), then everything the agent
// invented, sorted alphabetically so the render is deterministic rather than
// map-iteration order. Categories absent from the run are dropped.
//
// Governing: ADR-0009 (open category set), SPEC-0004 REQ "Non-recommended
// category accepted"
func orderCategories(byCat map[trajectory.Category]int64) []trajectory.Category {
	out := make([]trajectory.Category, 0, len(byCat))
	recommended := make(map[trajectory.Category]bool, len(trajectory.RecommendedCategories))
	for _, cat := range trajectory.RecommendedCategories {
		recommended[cat] = true
		if _, used := byCat[cat]; used {
			out = append(out, cat)
		}
	}
	rest := make([]trajectory.Category, 0, len(byCat))
	for cat := range byCat {
		if !recommended[cat] {
			rest = append(rest, cat)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i] < rest[j] })
	return append(out, rest...)
}

// handleRunShell renders the trajectory viewer at GET /run/{id} (SPEC-0004,
// ADR-0011). It holds the same canonical-prefix discipline as the generic shell:
// the id must resolve AND its registry web prefix must be "run", else the same
// uniform 404 as an unknown id (ADR-0007). A storeless unit wiring (no
// trajectory service) falls back to the generic shell so URL/auth helper tests
// keep working without a database.
func (s *Server) handleRunShell(w http.ResponseWriter, r *http.Request) {
	if s.traj == nil {
		s.renderShellFor(w, r, "run")
		return
	}
	id := chi.URLParam(r, "id")
	a, err := s.store.GetByPublicID(r.Context(), id)
	if err != nil {
		s.renderWebError(w, r, err)
		return
	}
	if s.reg.URLPrefixFor(a.ShareType).Web != "run" {
		// Resolves, but not at this path: uniform 404 so each route owns exactly
		// its canonical prefix and leaks no signal (ADR-0007).
		s.renderWebError(w, r, errs.ErrNotFound)
		return
	}
	run, err := s.traj.GetRun(r.Context(), id)
	if err != nil {
		s.renderWebError(w, r, err)
		return
	}
	vm := s.buildTrajectoryView(r.Context(), a, run)
	viewer, ok := s.optionalPrincipal(r)
	if ok {
		vm.Authenticated = true
		vm.Actor = viewer.ActorID
		vm.ShareDialog.IsOwner = a.Access.OwnedByUser(viewer.UserID)
		if c, cerr := r.Cookie(csrfCookieName); cerr == nil {
			vm.CSRFToken = c.Value
		}
	}
	s.maskActors(r.Context(), viewer, &vm.Provenance, vm.Comments)
	vm.ShareDialog.Provenance.Actor = vm.Provenance.Actor
	s.renderWeb(w, r, "trajectory", vm)
}

// buildTrajectoryView projects a run + its artifact envelope into the viewer
// model: the header facts, the waterfall geometry, the activity stream, the RUN
// panel stats, and the annotation state (reaction tallies keyed by anchor, the
// comment thread). Stats come from run.Stats (derived from the same span rows
// the waterfall draws), so the panel and the waterfall can never disagree
// (SPEC-0004 "Derived Run Statistics").
func (s *Server) buildTrajectoryView(ctx context.Context, a *artifact.Artifact, run *trajectory.Run) trajectoryView {
	wall := run.Stats.WallTimeMS
	if wall <= 0 {
		wall = 1 // avoid divide-by-zero on a just-opened run with no spans
	}

	vm := trajectoryView{
		ID:            a.PublicID,
		Badge:         s.reg.BadgeFor(a),
		Title:         firstNonEmpty(run.Title, a.PublicID),
		TypeLabel:     string(a.ShareType),
		TypeName:      s.reg.DisplayNameFor(a.ShareType),
		WebURL:        s.webURL(a),
		MCPHandle:     s.mcpHandle(a),
		MetaLine:      itoa(run.Stats.SpanCount) + " spans · " + formatSeconds(wall),
		Live:          run.Status == trajectory.StatusOpen,
		Model:         run.Model,
		ToolCallCount: run.Stats.ToolCallCount,
		Prompt:        run.Prompt,
		TokenCount:    formatTokens(run.Stats.TokenCount),
		ReactionCount: a.ReactionCount,
		CommentCount:  a.CommentCount,
		Provenance: provenanceLine{
			Actor:      run.Provenance.ActorID,
			OnBehalfOf: run.Provenance.OnBehalfOf,
			Channel:    string(run.Provenance.Channel),
			Captured:   humanizeSince(run.Provenance.CapturedAt),
		},
		ExpiresIn: humanizeUntil(run.ExpiresAt),
	}
	vm.Provenance.Expires = vm.ExpiresIn
	vm.ShareDialog = shareDialogView{
		ID:          vm.ID,
		WebURL:      vm.WebURL,
		MCPHandle:   vm.MCPHandle,
		Visibility:  a.Access.Visibility,
		AccessLabel: shareAccessLabel(a.Access.Visibility),
		ExpiresIn:   vm.ExpiresIn,
		Provenance:  vm.Provenance,
	}

	// The ruler measures DURATION, not elapsed position: bars are sized against
	// the run's longest span (see buildTimeline), so the axis has to be read the
	// same way or it lies about what the bars mean. Filled in after the
	// waterfall rows exist, since it needs the longest span.

	// Reaction tallies, grouped by anchor (type|key). An anonymous read gets
	// all-false "reacted" flags; a signed-in viewer gets their own toggle state.
	tallies := s.reactionIndex(ctx, a.PublicID)

	// Waterfall rows: a depth-first walk of the ordered tree so a sub-agent's
	// children render directly beneath it, indented (design t7a nesting).
	vm.SubAgentCount = 0
	var walkWaterfall func(spans []*trajectory.Span)
	walkWaterfall = func(spans []*trajectory.Span) {
		for _, sp := range spans {
			if sp.Tool == "sub-agent" {
				vm.SubAgentCount++
			}
			vm.Waterfall = append(vm.Waterfall, waterfallRow{
				SpanID:     sp.SpanID,
				Name:       sp.Name,
				Category:   string(sp.Category),
				Tool:       sp.Tool,
				Depth:      sp.Depth,
				IsChild:    sp.Depth > 0,
				IsSubAgent: sp.Tool == "sub-agent",
				StartMS:    sp.StartOffsetMS,
				DurMS:      sp.DurationMS,
				Duration:   formatSeconds(int64(sp.DurationMS)),
			})
			walkWaterfall(sp.Children)
		}
	}
	walkWaterfall(run.Spans)

	// Every run READS as starting from its prompt, so the waterfall should too.
	// A capture that emitted no opening prompt span (most of them, so far) had
	// its graph open mid-thought on the first tool call. Synthesize a zero-length
	// prompt marker at offset 0 when the run has a prompt and its first span is
	// not already one. The id "__prompt__" is the stream's existing prompt-turn
	// anchor, so the span→stream jump lands on the real prompt card for free.
	if run.Prompt != "" && (len(vm.Waterfall) == 0 || vm.Waterfall[0].Category != string(trajectory.CategoryPrompt)) {
		vm.Waterfall = append([]waterfallRow{{
			SpanID:   "__prompt__",
			Name:     promptLabel(run.Prompt),
			Category: string(trajectory.CategoryPrompt),
			Duration: formatSeconds(0),
		}}, vm.Waterfall...)
	}

	// Duration-relative bars + the collapsed working-time strip.
	timeline, longest, longestLabel, collapsedWall := buildTimeline(vm.Waterfall)
	vm.Timeline, vm.LongestSpan, vm.CollapsedWallMS = timeline, longestLabel, collapsedWall
	vm.CollapsedWallSecs = collapsedWallSecs(collapsedWall)
	for i := range vm.Waterfall {
		vm.Waterfall[i].DurPct = formatPct(ratioPct(vm.Waterfall[i].DurMS, int64(max(longest, 1))))
		vm.Waterfall[i].Clipped = vm.Waterfall[i].DurMS > longest &&
			vm.Waterfall[i].Category != string(trajectory.CategoryPrompt)
	}
	for _, q := range []float64{0, 25, 50, 75, 100} {
		vm.Ticks = append(vm.Ticks, rulerTick{
			Label: formatSeconds(int64(float64(longest) * q / 100)),
			Pct:   formatPct(q),
		})
	}

	// The user prompt is the run's opening turn — not a span, so its reactions
	// pin to the whole-artifact anchor (a valid trajectory reaction anchor).
	vm.PromptReact = reactionCluster{
		AnchorType: string(sharetype.AnchorArtifact),
		Label:      "Reactions on the prompt",
		Pills:      tallies[string(sharetype.AnchorArtifact)+"|{}"],
	}

	// Activity stream: one row per top-level span, sub-agents nesting their
	// children (design t7a stream).
	for _, sp := range run.Spans {
		vm.Stream = append(vm.Stream, s.streamRowFor(a.PublicID, sp, tallies))
	}

	// RUN STATS 2×2 tiles (all derived). Tokens render "—" when the client
	// didn't report them, not a fabricated zero that reads as "no tokens used".
	// When the header reported nothing but the turns did, the tile falls back
	// to the per-span sum rather than claiming nothing was reported; when both
	// are present and disagree, the title says how much the turns account for
	// (SPEC-0004 "Derived Run Statistics": the span-token sum appears on every
	// surface that renders the stats).
	tokenVal := formatTokens(run.Stats.TokenCount)
	var tokenTitle string
	switch {
	case run.Stats.TokenCount == 0 && run.Stats.SpanTokenCount > 0:
		tokenVal = formatTokens(run.Stats.SpanTokenCount)
		tokenTitle = "sum of per-turn usage; the run header reported no total"
	case run.Stats.TokenCount == 0:
		tokenVal = "—"
		tokenTitle = "not reported by this client"
	case run.Stats.SpanTokenCount > 0 && run.Stats.SpanTokenCount != run.Stats.TokenCount:
		tokenTitle = "run total; the turns account for " + formatTokens(run.Stats.SpanTokenCount)
	}
	vm.Stats = []statTile{
		{Value: formatSecondsBare(wall), Unit: "s", Label: "wall time"},
		{Value: itoa(run.Stats.SpanCount), Label: "spans"},
		{Value: itoa(run.Stats.ToolCallCount), Label: "tool calls"},
		{Value: tokenVal, Label: "tokens", Title: tokenTitle},
	}
	// The generation-timing tile appears only once some span reported a
	// time-to-first-token: an average over an empty set reads as a fabricated
	// zero, and the tokens tile already says "—" when nothing was reported.
	if run.Stats.AvgTTFTMS > 0 {
		vm.Stats = append(vm.Stats, statTile{
			Value: strconv.FormatInt(run.Stats.AvgTTFTMS, 10),
			Unit:  "ms",
			Label: "avg first token",
			Title: "mean time-to-first-token across the spans that reported one",
		})
	}

	// TIME BY CATEGORY stacked bar + waterfall legend, both over the categories
	// this run actually used.
	//
	// Segments are percentages of the CATEGORIZED TOTAL, not of wall time. The
	// panel answers "of the time the agent spent working, where did it go?" —
	// a composition — so the bar should always fill. Divided by wall time it
	// instead answered "what fraction of the wall clock was categorized?", and
	// on a run that idled for 31 hours around 29 minutes of work every segment
	// came out under 1% and the bar rendered as a broken-looking sliver.
	// Prompt time is excluded from the denominator for the same reason it has
	// no segment of its own.
	var catTotal int64
	for cat, ms := range run.Stats.TimeByCategoryMS {
		if cat != trajectory.CategoryPrompt {
			catTotal += ms
		}
	}
	for _, cat := range orderCategories(run.Stats.TimeByCategoryMS) {
		// The legend names every category the run used, even one whose spans all
		// measured 0ms — the waterfall still draws them, so the legend must still
		// explain their color. The stacked bar skips them: a 0% segment is
		// invisible and would only confuse the percentages.
		vm.Legend = append(vm.Legend, string(cat))
		ms := run.Stats.TimeByCategoryMS[cat]
		if ms == 0 {
			continue
		}
		// `prompt` is elapsed time, not effort: it is the human composing their
		// next instruction. It stays OUT of the breakdown for the same reason
		// the waterfall draws it as a marker rather than a bar — a four-minute
		// think swamps the panel and buries where the run actually spent
		// itself. The waterfall still shows when each prompt happened, and the
		// legend still explains the colour, so nothing is hidden.
		if cat == trajectory.CategoryPrompt {
			continue
		}
		vm.Categories = append(vm.Categories, categorySeg{
			Category: string(cat),
			Pct:      formatPct(ratioPct(int(ms), max(catTotal, 1))),
			Duration: formatSeconds(ms),
		})
	}

	if s.annot != nil {
		if comments, err := s.annot.ListComments(ctx, a.PublicID); err == nil {
			vm.Comments = toCommentLines(comments)
		} else {
			s.log.WarnContext(ctx, "web: trajectory list comments failed", "id", a.PublicID, "error", err)
		}
	}
	return vm
}

// buildTimeline projects the waterfall rows onto the overview strip's axis and
// fills in each row's duration-relative bar width.
//
// TWO different axes come out of this, deliberately:
//
//   - The BAR is sized against the longest span (DurPct). Wall-clock width does
//     not work at this scale: a 611-minute run whose median span is 7.5s puts
//     that median at 0.02% — a quarter of a pixel — so every one of 793 bars
//     clamped to the same minimum stub and the picture said nothing.
//   - The STRIP is positioned on WORKING time, with idle and `prompt` time
//     collapsed out. On this run that is half the axis: 310 of 611 minutes were
//     the human typing, including one 155-minute gap that alone owned a quarter
//     of the timeline and pushed a wide empty band through the middle.
//
// Collapsing keeps a small fixed stub for each gap rather than closing it
// completely, so a reader can still see THAT the run paused without the pause
// dominating. Prompt spans contribute no working time — that is the whole point
// — but they keep a tick on the strip so the pauses stay visible in context.
// collapsedWallSecs renders the run's collapsed working time as the scrubber's
// aria-valuemax, in whole seconds.
//
// Rounded UP with a floor of 1, not truncated: any run under a second truncates
// to 0, and a slider whose max equals its min is a degenerate control that a
// screen reader announces as unmovable — precisely the outcome giving the
// viewport box role="slider" was meant to avoid (#61). A run with no working
// time at all keeps 0, because there is genuinely nothing to scrub.
func collapsedWallSecs(ms int) int {
	if ms <= 0 {
		return 0
	}
	return max((ms+999)/1000, 1)
}

func buildTimeline(rows []waterfallRow) ([]timelineTick, int, string, int) {
	if len(rows) == 0 {
		return nil, 0, "", 0
	}
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return rows[order[a]].StartMS < rows[order[b]].StartMS })

	// The yardstick bars are measured against is the 95th-PERCENTILE work span,
	// not the longest one, and prompt spans are excluded from it entirely.
	//
	// A single outlier otherwise flattens the whole picture. On the run this was
	// built for the longest work span is a 20-minute CI gate: against it the
	// MEDIAN span draws at 0.61% — still the invisible stub this change exists
	// to remove. Against p95 the median draws at 21.5% and the upper quartile at
	// 49%, which is a picture you can actually read, at the cost of 38 spans out
	// of 793 hitting the end of the track. Those keep their exact duration in
	// text and are marked as clipped, so nothing is misreported — the bar just
	// stops growing.
	durs := make([]int, 0, len(rows))
	for _, r := range rows {
		if r.Category == string(trajectory.CategoryPrompt) {
			continue
		}
		durs = append(durs, r.DurMS)
	}
	longest := 1
	if len(durs) > 0 {
		sort.Ints(durs)
		longest = durs[min(int(float64(len(durs))*0.95), len(durs)-1)]
		if longest <= 0 {
			longest = max(durs[len(durs)-1], 1)
		}
	}
	// The collapsed-gap stub is sized against the MEDIAN work span, because the
	// zoom is too (trajectory.js targets ~30 medians per viewport). It was
	// active/200 — 0.5% of the axis, which sounded small until the zoom made the
	// visible window itself only ~1% of the axis: on a 1500s run the stub came
	// out at 7.5s while the window showed ~6s, so every collapsed gap was wider
	// than the entire viewport and the graph read as mostly empty space with
	// occasional spans. A third of a median keeps the seam visible (a reader can
	// still see THAT the run paused) at about 1% of the window, and the clamp
	// keeps it sane for degenerate span distributions.
	sortedDurs := make([]int, 0, len(durs))
	for _, d := range durs {
		if d > 0 {
			sortedDurs = append(sortedDurs, d)
		}
	}
	sort.Ints(sortedDurs)
	gapStub := 250
	if len(sortedDurs) > 0 {
		gapStub = sortedDurs[len(sortedDurs)/2] / 3
	}
	gapStub = min(max(gapStub, 100), 2000)

	display := make([]int, len(rows))
	cursor, shift := 0, 0
	for _, i := range order {
		r := rows[i]
		if r.StartMS > cursor {
			gap := r.StartMS - cursor
			if gap > gapStub {
				shift += gap - gapStub
			}
		}
		display[i] = r.StartMS - shift
		end := r.StartMS
		// A prompt span advances the clock without contributing working time,
		// so the wait it represents collapses like any other idle stretch.
		if r.Category != string(trajectory.CategoryPrompt) {
			end += r.DurMS
		}
		if end > cursor {
			cursor = end
		}
	}

	wall := 1
	for i, r := range rows {
		end := display[i]
		if r.Category != string(trajectory.CategoryPrompt) {
			end += r.DurMS
		}
		if end > wall {
			wall = end
		}
	}

	// Hand the collapsed positions back to the rows too — the waterfall and the
	// strip must sit on ONE axis or the two pictures disagree.
	for i := range rows {
		rows[i].PosMS = display[i]
	}

	ticks := make([]timelineTick, 0, len(rows))
	for i, r := range rows {
		w := ratioPct(r.DurMS, int64(wall))
		if r.Category == string(trajectory.CategoryPrompt) || w < 0.3 {
			w = 0.3 // a tick a reader can actually see and click
		}
		ticks = append(ticks, timelineTick{
			SpanID:   r.SpanID,
			Category: r.Category,
			PosPct:   formatPct(ratioPct(display[i], int64(wall))),
			WidPct:   formatPct(w),
		})
	}
	return ticks, longest, formatSeconds(int64(longest)), wall
}

// promptLabel is a prompt's one-line waterfall label: its first line, bounded,
// with an ellipsis when either bound trims something.
func promptLabel(prompt string) string {
	line := prompt
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	runes := []rune(strings.TrimSpace(line))
	if len(runes) > 60 {
		return string(runes[:60]) + "…"
	}
	if string(runes) != strings.TrimSpace(prompt) {
		return string(runes) + "…"
	}
	return string(runes)
}

// streamRowFor projects one span onto an activity-stream row, recursively for a
// sub-agent's children. It picks the reaction anchor from the span's shape — a
// tool-bearing span (including a sub-agent or a write) reacts on
// trajectory_toolcall, a bare reasoning turn on trajectory_turn — matching the
// SPEC-0006 capability matrix.
func (s *Server) streamRowFor(publicID string, sp *trajectory.Span, tallies map[string][]reactionPill) streamRow {
	// The usage suffix: per-turn tokens and time-to-first-token, appended to
	// whatever base the row's role gives it, so a reader sees where the tokens
	// went and how fast generation started on every turn (SPEC-0004 "Per-Span
	// Usage and Generation Timing").
	usage := ""
	if sp.TokenCount > 0 {
		usage += " · " + formatTokens(sp.TokenCount) + " tok"
	}
	if sp.TTFTMS != nil {
		usage += " · ttft " + strconv.Itoa(*sp.TTFTMS) + "ms"
	}
	row := streamRow{
		SpanID:     sp.SpanID,
		Category:   string(sp.Category),
		Tool:       sp.Tool,
		Name:       sp.Name,
		Meta:       "· " + formatSeconds(int64(sp.DurationMS)) + usage,
		DurMS:      sp.DurationMS,
		TokenCount: sp.TokenCount,
		TTFTMS:     sp.TTFTMS,
		Body:       sp.Inline,
	}
	switch {
	case sp.Tool == "sub-agent":
		row.Role = "sub-agent"
		row.OpenByDefault = true
		row.Meta = "· " + itoa(len(sp.Children)) + " tools · " + formatSeconds(int64(sp.DurationMS)) + usage
	case sp.Tool != "":
		row.Role = "tool"
		// Exec + write cards read best open; reads collapse (design t7a).
		row.OpenByDefault = sp.Category == "exec" || sp.Category == "write"
	default:
		row.Role = "reason"
	}

	if sp.Ref != nil {
		row.Spilled = true
		row.Body = ""
		row.OutputURL = "/v1/runs/" + publicID + "/spans/" + sp.SpanID + "/output"
	}

	row.Args = formatSpanArgs(sp.Args)

	// Reaction anchor + tallies.
	anchorType := string(sharetype.AnchorTrajectoryTurn)
	if sp.Tool != "" {
		anchorType = string(sharetype.AnchorTrajectoryToolCall)
	}
	key := spanAnchorKey(sp.SpanID)
	row.React = reactionCluster{
		AnchorType: anchorType,
		SpanID:     sp.SpanID,
		Label:      "Reactions on " + firstNonEmpty(sp.Name, sp.SpanID),
		Pills:      tallies[anchorType+"|"+key],
	}

	// Write → produced-artifact cross-link card.
	if len(sp.ProducedArtifactIDs) > 0 {
		pid := sp.ProducedArtifactIDs[0]
		row.Artifact = &artifactCard{
			ID:       pid,
			Filename: firstNonEmpty(sp.Name, pid),
			URL:      "/" + pid,
		}
	}

	for _, child := range sp.Children {
		row.Children = append(row.Children, s.streamRowFor(publicID, child, tallies))
	}

	// Computed last: Children is only populated above, and a sub-agent whose
	// children are its entire content is not an empty row.
	row.Empty = row.Args == "" && row.Body == "" && !row.Spilled &&
		row.Artifact == nil && len(row.Children) == 0
	return row
}

// formatSpanArgs pretty-prints a span's structured args for display, returning
// "" when there is nothing worth showing.
//
// An absent, null, or *empty* object/array is treated as nothing: agents
// routinely send `{}` as a placeholder on spans that take no arguments (the
// run that prompted this did so on eleven of twelve spans), and rendering an
// empty object would add a labelled, bordered block of pure noise to every one
// of them.
//
// Args is unbounded, untrusted agent content. It is only ever emitted through
// html/template's escaping into a <pre> (never innerHTML, never a style or URL
// context), matching how span output is already handled — SPEC-0004 "Active
// content in a span output". Malformed JSON is passed through verbatim rather
// than dropped: the service stored it, so the viewer shows it.
func formatSpanArgs(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	switch trimmed {
	case "", "null", "{}", "[]":
		return ""
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(trimmed), "", "  "); err != nil {
		return trimmed
	}
	return buf.String()
}

// reactionIndex loads the run's reaction tallies and buckets them by
// "anchorType|anchorKey", so the viewer can hang each span's pills on its own
// anchor. actorID drives the "did I react" toggle state; an anonymous read
// leaves every pill un-reacted.
func (s *Server) reactionIndex(ctx context.Context, publicID string) map[string][]reactionPill {
	out := map[string][]reactionPill{}
	if s.annot == nil {
		return out
	}
	tallies, err := s.annot.ReactionTallies(ctx, publicID, annotation.Viewer{})
	if err != nil {
		s.log.WarnContext(ctx, "web: trajectory reaction tallies failed", "id", publicID, "error", err)
		return out
	}
	for _, t := range tallies {
		k := string(t.AnchorType) + "|" + t.AnchorKey
		out[k] = append(out[k], reactionPill{Emoji: t.Emoji, Count: t.Count, Reacted: t.Reacted})
	}
	return out
}

// spanAnchorKey is the canonical anchor_key for a trajectory span/turn/toolcall
// locator {"span_id":"..."} — encoding/json emits sorted keys with no
// whitespace, which is exactly the canonical form the annotation service stores
// (see annotation.CanonicalRef), so the server-rendered tally key matches the
// stored one without re-deriving it.
func spanAnchorKey(spanID string) string {
	b, _ := json.Marshal(struct {
		SpanID string `json:"span_id"`
	}{spanID})
	return string(b)
}

// --- formatting helpers ----------------------------------------------------

// ratioPct returns part/whole as a percentage in [0,100].
func ratioPct(part int, whole int64) float64 {
	if whole <= 0 {
		return 0
	}
	p := float64(part) / float64(whole) * 100
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// formatPct renders a percentage with one decimal place (e.g. "31.0"), the unit
// the template feeds straight into a `left`/`width` style.
func formatPct(p float64) string {
	return strconv.FormatFloat(p, 'f', 1, 64)
}

// formatSeconds renders a millisecond duration with a "s" suffix. Durations
// ≥ 90s are humanized ("1h 32m", "4m 20s"); below that, seconds are fine.
func formatSeconds(ms int64) string {
	if ms >= 90_000 {
		return humanizeDurationMS(ms)
	}
	return formatSecondsBare(ms) + "s"
}

// formatSecondsBare is formatSeconds without the unit, for a tile that renders
// the unit separately.
func formatSecondsBare(ms int64) string {
	return strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64)
}

// humanizeDurationMS renders a millisecond duration ≥ 90s as "Nh Mm" or
// "Nm Ns". Seconds are only included when the duration is under an hour.
func humanizeDurationMS(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	switch {
	case h > 0:
		return strconv.Itoa(h) + "h " + strconv.Itoa(m) + "m"
	case m > 0:
		return strconv.Itoa(m) + "m " + strconv.Itoa(s) + "s"
	default:
		return strconv.Itoa(s) + "s"
	}
}

// formatTokens renders a token count compactly (48100 → "48.1k", 900 → "900").
func formatTokens(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k"
}
