package clicmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/stump-wtf/cairn/internal/cliclient"
	"github.com/stump-wtf/cairn/internal/id"
)

// newRunCmd builds the `cairn run` group (SPEC-0008 "Command Surface and
// REST-Client Boundary"): the run lifecycle a captured agent trace goes through,
// which previously meant hand-rolled POST /v1/runs, .../spans and .../close.
//
// The group itself takes the run body (`cairn run run.json`, or stdin), and its
// subcommands carry the lifecycle. Cobra resolves `cairn run append` to the
// subcommand and `cairn run run.json` to the group, so an explicit arg-count
// check is what keeps the two from being ambiguous.
//
// Governing: SPEC-0008, ADR-0003 (the CLI is a REST client with no domain
// logic), SPEC-0004 (Trajectory Share).
func newRunCmd(streams IOStreams, flags *globalFlags, configPathOverride string) *cobra.Command {
	var (
		mode       string
		prompt     string
		model      string
		startedAt  string
		tokenCount int64
	)

	cmd := &cobra.Command{
		Use:   "run [file.json|-]",
		Short: "Create a run (an agent trace) and page spans into it",
		Long: `Run creates a Cairn run — an agent trace — and carries its lifecycle.

  cairn run run.json                 create from a run JSON file
  cat run.json | cairn run -         ...or from stdin
  cairn run --title "audit" --mode open
  cairn run append <id> p1.json p2.json   page spans in (re-posting a span_id is a no-op)
  cairn run close <id>               close the run LAST: a closed run refuses appends
  cairn run output <id> <span_id>    fetch one span's oversized output, raw, to stdout

The run JSON carries the top-level header fields (mode, title, prompt, model,
token_count, started_at) and spans as a flat list; nesting is expressed through
parent_span_id. mode "batch" (the default) creates a complete run that is closed
on creation; mode "open" starts a live run whose link comes back immediately.

The header flags fill in what the file did not carry, so a run with no file at
all is a single command.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usageErrorf("cairn run takes at most one run JSON file, got %d arguments", len(args))
			}
			source := ""
			if len(args) == 1 {
				source = args[0]
			}
			return runCreateRun(cmd, streams, flags, configPathOverride, source, runCreateFlags{
				Mode: mode, Prompt: prompt, Model: model,
				StartedAt: startedAt, TokenCount: tokenCount,
			})
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "", `ingest shape: "batch" (the default) creates a closed run, "open" starts a live one`)
	cmd.Flags().StringVar(&prompt, "prompt", "", "the human's originating request, rendered as the opening turn")
	cmd.Flags().StringVar(&model, "model", "", "model identifier that produced the run")
	cmd.Flags().StringVar(&startedAt, "started-at", "", "RFC 3339 start time; every span's start_offset_ms is measured from it (default: now)")
	cmd.Flags().Int64Var(&tokenCount, "token-count", 0, "total tokens the run consumed")

	cmd.AddCommand(
		newRunAppendCmd(streams, flags, configPathOverride),
		newRunCloseCmd(streams, flags, configPathOverride),
		newRunOutputCmd(streams, flags, configPathOverride),
	)
	return cmd
}

// runCreateFlags are the header flags `cairn run` fills in from, for when the
// run body came from a file that did not carry them.
type runCreateFlags struct {
	Mode       string
	Prompt     string
	Model      string
	StartedAt  string
	TokenCount int64
}

func newRunAppendCmd(streams IOStreams, flags *globalFlags, configPathOverride string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "append <id|handle> [spans.json|-]...",
		Short: "Append spans to an open run",
		Long: `Append posts spans to an open run, one request per file, and prints the
run's cumulative span count and time by category rather than its whole tree — the
server echoes the full run on every append, and a captured run outgrows a terminal.

  cairn run append 9qz1a page1.json page2.json
  cat spans.json | cairn run append mcp://cairn/run/9qz1a -

Re-posting a span_id already in the run is an idempotent no-op, so paging and
retries are safe. Use --json for the server's full response.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAppendSpans(cmd, streams, flags, configPathOverride, args[0], args[1:])
		},
	}
	return cmd
}

func newRunCloseCmd(streams IOStreams, flags *globalFlags, configPathOverride string) *cobra.Command {
	return &cobra.Command{
		Use:   "close <id|handle>",
		Short: "Close an open run and print its frozen stats",
		Long: `Close stamps an open run's end from its span tree, so it matches a batch run,
and freezes it against further spans. Close LAST: a closed run refuses appends.

  cairn run close 9qz1a`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCloseRun(cmd, streams, flags, configPathOverride, args[0])
		},
	}
}

func newRunOutputCmd(streams IOStreams, flags *globalFlags, configPathOverride string) *cobra.Command {
	return &cobra.Command{
		Use:   "output <id|handle> <span_id>",
		Short: "Fetch one span's output, raw, to stdout",
		Long: `Output streams a span's content — inline or spilled to a blob — as raw bytes,
so it composes:

  cairn run output 9qz1a s2 | less`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSpanOutput(cmd, streams, flags, configPathOverride, args[0], args[1])
		},
	}
}

// runCreateRun is `cairn run [file]`: POST /v1/runs.
func runCreateRun(cmd *cobra.Command, streams IOStreams, flags *globalFlags, configPathOverride, source string, hf runCreateFlags) error {
	cfg, err := resolveConfig(flags, configPathOverride)
	if err != nil {
		return err
	}
	if cfg.Token == "" {
		return fmt.Errorf("not authenticated: run `cairn login` (or set --token/CAIRN_TOKEN): %w", cliclient.ErrNotAuthenticated)
	}

	// With no file the header flags carry the whole header, so an empty stdin is
	// not a failure there — it is the documented "no file at all" shape.
	body, err := readRunSource(streams, source)
	if err != nil {
		if source != "" && source != "-" {
			return err
		}
		if !hasRunHeaderFlags(hf, flags) {
			return err
		}
		body = []byte(`{}`)
	}
	spans, header, err := splitRunBody(body)
	if err != nil {
		return err
	}

	opts := cliclient.RunCreateOptions{Spans: spans}
	// The file's header fields win; a flag fills in what the file left out.
	if v, ok := headerString(header, "mode"); ok {
		opts.Mode = v
	} else {
		opts.Mode = hf.Mode
	}
	if v, ok := headerString(header, "title"); ok {
		opts.Title = v
	} else if flags.title != "" {
		opts.Title = flags.title
	}
	if v, ok := headerString(header, "prompt"); ok {
		opts.Prompt = v
	} else {
		opts.Prompt = hf.Prompt
	}
	if v, ok := headerString(header, "model"); ok {
		opts.Model = v
	} else {
		opts.Model = hf.Model
	}
	if n, ok := headerInt(header, "token_count"); ok {
		opts.TokenCount = n
	} else {
		opts.TokenCount = hf.TokenCount
	}
	if v, ok := headerString(header, "on_behalf_of"); ok {
		opts.OnBehalfOf = v
	}
	if v, ok := headerString(header, "started_at"); ok {
		parsed, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return usageErrorf("started_at %q is not RFC 3339: %v", v, err)
		}
		opts.StartedAt = parsed
	} else if hf.StartedAt != "" {
		parsed, err := time.Parse(time.RFC3339, hf.StartedAt)
		if err != nil {
			return usageErrorf("--started-at %q is not RFC 3339: %v", hf.StartedAt, err)
		}
		opts.StartedAt = parsed
	}

	client := cliclient.New(cfg.APIBaseURL, cfg.Token)
	run, err := client.CreateRun(cmd.Context(), opts)
	if err != nil {
		return err
	}

	if flags.verbose {
		fmt.Fprintf(streams.ErrOut, "cairn: verbose: run create id=%s status=%s spans=%d source=%s\n",
			run.ID, run.Status, run.Stats.SpanCount, cfg.TokenSource)
	}

	if flags.jsonOut {
		return writeJSON(streams.Out, run)
	}
	printRunSummary(streams, run)
	return nil
}

// runAppendSpans is `cairn run append <id> [files...]`: one POST per file.
func runAppendSpans(cmd *cobra.Command, streams IOStreams, flags *globalFlags, configPathOverride, rawID string, sources []string) error {
	cfg, err := resolveConfig(flags, configPathOverride)
	if err != nil {
		return err
	}
	publicID := id.Normalize(rawID)
	if publicID == "" {
		return usageErrorf("no run id in %q", rawID)
	}
	if cfg.Token == "" {
		return fmt.Errorf("not authenticated: run `cairn login` (or set --token/CAIRN_TOKEN): %w", cliclient.ErrNotAuthenticated)
	}

	client := cliclient.New(cfg.APIBaseURL, cfg.Token)
	// Every append returns the run's current state, so the last one is the
	// cumulative view the summary prints. The server's response grows with the
	// run; only the figures are shown unless --json asks for all of it.
	var last *cliclient.Run
	for _, source := range sources {
		body, err := readRunSource(streams, source)
		if err != nil {
			return err
		}
		spans, _, err := splitRunBody(body)
		if err != nil {
			return err
		}
		run, err := client.AppendSpans(cmd.Context(), publicID, spans)
		if err != nil {
			return err
		}
		last = run
	}
	if last == nil {
		return usageErrorf("cairn run append needs at least one spans file or - for stdin")
	}

	if flags.verbose {
		fmt.Fprintf(streams.ErrOut, "cairn: verbose: run append id=%s files=%d span_count=%d source=%s\n",
			publicID, len(sources), last.Stats.SpanCount, cfg.TokenSource)
	}

	if flags.jsonOut {
		return writeJSON(streams.Out, last)
	}
	printRunSummary(streams, last)
	return nil
}

// runCloseRun is `cairn run close <id>`.
func runCloseRun(cmd *cobra.Command, streams IOStreams, flags *globalFlags, configPathOverride, rawID string) error {
	cfg, err := resolveConfig(flags, configPathOverride)
	if err != nil {
		return err
	}
	publicID := id.Normalize(rawID)
	if publicID == "" {
		return usageErrorf("no run id in %q", rawID)
	}
	if cfg.Token == "" {
		return fmt.Errorf("not authenticated: run `cairn login` (or set --token/CAIRN_TOKEN): %w", cliclient.ErrNotAuthenticated)
	}

	client := cliclient.New(cfg.APIBaseURL, cfg.Token)
	run, err := client.CloseRun(cmd.Context(), publicID)
	if err != nil {
		return err
	}

	if flags.verbose {
		fmt.Fprintf(streams.ErrOut, "cairn: verbose: run close id=%s status=%s source=%s\n",
			publicID, run.Status, cfg.TokenSource)
	}

	if flags.jsonOut {
		return writeJSON(streams.Out, run)
	}
	printRunSummary(streams, run)
	return nil
}

// runSpanOutput is `cairn run output <id> <span_id>`: raw bytes to stdout, so it
// composes with less, jq or a diff.
func runSpanOutput(cmd *cobra.Command, streams IOStreams, flags *globalFlags, configPathOverride, rawID, spanID string) error {
	cfg, err := resolveConfig(flags, configPathOverride)
	if err != nil {
		return err
	}
	publicID := id.Normalize(rawID)
	if publicID == "" {
		return usageErrorf("no run id in %q", rawID)
	}

	client := cliclient.New(cfg.APIBaseURL, cfg.Token)
	body, _, err := client.OpenSpanOutput(cmd.Context(), publicID, spanID)
	if err != nil {
		return err
	}
	defer body.Close()
	if _, err := io.Copy(streams.Out, body); err != nil {
		return fmt.Errorf("cairn run output: write output: %w", err)
	}
	return nil
}

// hasRunHeaderFlags reports whether any header flag was set, which is what makes
// `cairn run` with no file and no piped body a valid command.
func hasRunHeaderFlags(hf runCreateFlags, flags *globalFlags) bool {
	return hf.Mode != "" || hf.Prompt != "" || hf.Model != "" || hf.StartedAt != "" ||
		hf.TokenCount != 0 || flags.title != ""
}

// readRunSource reads one run or spans payload: "-" and an empty source read
// stdin, anything else reads the named file.
func readRunSource(streams IOStreams, source string) ([]byte, error) {
	if source == "" || source == "-" {
		body, err := io.ReadAll(streams.In)
		if err != nil {
			return nil, fmt.Errorf("cairn: read stdin: %w", err)
		}
		if len(body) == 0 {
			return nil, usageErrorf("stdin is empty: pass a file or pipe JSON on stdin")
		}
		return body, nil
	}
	body, err := os.ReadFile(source)
	if err != nil {
		return nil, usageErrorf("open %s: %v", source, err)
	}
	return body, nil
}

// splitRunBody separates a payload's top-level header fields from its spans
// array, keeping both as raw JSON so a field the CLI does not know survives the
// round trip. A payload that is just a spans array is accepted too, which is what
// `cairn run append` is usually handed.
//
// Governing: SPEC-0004 "Run Ingestion", SPEC-0008 "Data the CLI shows but never
// decides"
func splitRunBody(body []byte) (spans json.RawMessage, header map[string]json.RawMessage, err error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, nil, usageErrorf("empty run body: pass a JSON object or a JSON array of spans")
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
			return nil, nil, usageErrorf("run body is not valid JSON: %v", err)
		}
		if len(arr) == 0 {
			return nil, nil, usageErrorf("run body holds no spans")
		}
		return json.RawMessage(trimmed), map[string]json.RawMessage{}, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return nil, nil, usageErrorf("run body is not valid JSON: %v", err)
	}
	raw, ok := obj["spans"]
	if !ok {
		return nil, obj, nil
	}
	// A "spans" key that is not an array would fail at the server; passing it
	// through untouched lets the server say so in its own words.
	inner := strings.TrimSpace(string(raw))
	if inner == "" || inner == "null" {
		return nil, obj, nil
	}
	if !strings.HasPrefix(inner, "[") {
		return nil, obj, nil
	}
	return json.RawMessage(inner), obj, nil
}

// headerString reads one string header field out of a decoded run body.
func headerString(header map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := header[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || s == "" {
		return "", false
	}
	return s, true
}

// headerInt reads one integer header field out of a decoded run body.
func headerInt(header map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := header[key]
	if !ok {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

// printRunSummary is the one-line header every run command prints, followed by
// the server's own figures. Nothing is summed here: wall time, span count, tool
// calls and the per-category breakdown all come from the server.
func printRunSummary(streams IOStreams, run *cliclient.Run) {
	label := run.Title
	if strings.TrimSpace(label) == "" {
		label = run.ID
	}
	// The bare id is printed because the next command in the recipe (`run
	// append`, `run close`) takes it, and the URL only carries it embedded.
	fmt.Fprintf(streams.Out, "%s · %s · %d spans · %d tool calls · %s · ⧗ expires %s\n",
		label, run.Status, run.Stats.SpanCount, run.Stats.ToolCallCount,
		formatRunTokens(run), formatTTL(run.ExpiresAt))
	fmt.Fprintf(streams.Out, "  id %s\n", run.ID)
	if cats := runCategoryLine(run.Stats.TimeByCategoryMS); cats != "" {
		fmt.Fprintf(streams.Out, "  %s\n", cats)
	}
	if run.Stats.WallTimeMS > 0 {
		fmt.Fprintf(streams.Out, "  wall %s · tokens %d · spans report %d · avg ttft %s\n",
			formatDurationMS(run.Stats.WallTimeMS), run.Stats.TokenCount,
			run.Stats.SpanTokenCount, formatDurationMS(run.Stats.AvgTTFTMS))
	}
	fmt.Fprintln(streams.Out, run.URL)
	if run.MCP != "" {
		fmt.Fprintln(streams.Out, run.MCP)
	}
}

// formatRunTokens states the run's token figure the way a reader wants it.
func formatRunTokens(run *cliclient.Run) string {
	if run.TokenCount == 0 && run.Stats.SpanTokenCount == 0 {
		return "tokens —"
	}
	return fmt.Sprintf("%d tokens", run.TokenCount)
}

// runCategoryLine renders the server's time-by-category breakdown as a single
// "category duration" list, longest first. It is the server's map, reformatted
// and never recomputed.
func runCategoryLine(byCat map[string]int64) string {
	if len(byCat) == 0 {
		return ""
	}
	type kv struct {
		name string
		ms   int64
	}
	items := make([]kv, 0, len(byCat))
	for k, v := range byCat {
		items = append(items, kv{k, v})
	}
	slices.SortFunc(items, func(a, b kv) int {
		if a.ms != b.ms {
			return int(b.ms - a.ms)
		}
		return strings.Compare(a.name, b.name)
	})
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s %s", it.name, formatDurationMS(it.ms)))
	}
	return strings.Join(parts, " · ")
}

// formatDurationMS renders a millisecond figure as a compact duration.
func formatDurationMS(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	case d >= time.Second:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmt.Sprintf("%dms", ms)
	}
}
