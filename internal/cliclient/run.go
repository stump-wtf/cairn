package cliclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Run is the CLI's view of GET /v1/runs/{id} and of a run create or append
// response (internal/httpapi/runs.go runResponse): the run's artifact envelope,
// its shareable links, the server-derived stats, and its ordered span tree.
// Every figure here is the server's; the CLI displays them and sums nothing
// (SPEC-0008 "Data the CLI shows but never decides").
type Run struct {
	ID         string     `json:"id"`
	URL        string     `json:"url"`
	MCP        string     `json:"mcp,omitempty"`
	Status     string     `json:"status"`
	Title      string     `json:"title,omitempty"`
	Prompt     string     `json:"prompt,omitempty"`
	Model      string     `json:"model,omitempty"`
	TokenCount int64      `json:"token_count"`
	Provenance Provenance `json:"provenance"`
	StartedAt  time.Time  `json:"started_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	ExpiresAt  time.Time  `json:"expires_at"`
	Stats      RunStats   `json:"stats"`
	// Spans is the ordered span tree: roots in sibling (seq) order, each with
	// its Children nested.
	Spans []RunSpan `json:"spans"`

	// RedactionStatus, Redacted and Redactions are the ingest secret scan's
	// outcome, which an owner's response carries (SPEC-0017 RD-9). On a create
	// it is the run's; on an append it is that append's; on a read it is the
	// run's total.
	RedactionStatus string      `json:"redaction_status,omitempty"`
	Redacted        *bool       `json:"redacted,omitempty"`
	Redactions      *Redactions `json:"redactions,omitempty"`
}

// RunStats are the run panel's figures, all derived by the server from the same
// span rows the waterfall draws (SPEC-0004 "Derived Run Statistics").
type RunStats struct {
	WallTimeMS       int64            `json:"wall_time_ms"`
	SpanCount        int              `json:"span_count"`
	ToolCallCount    int              `json:"tool_call_count"`
	TokenCount       int64            `json:"token_count"`
	TimeByCategoryMS map[string]int64 `json:"time_by_category_ms"`
	// SpanTokenCount sums the per-span token figures, so a reader can see how
	// much of the run's reported total the turns account for.
	SpanTokenCount int64 `json:"span_token_count"`
	// AvgTTFTMS is the mean time-to-first-token over the spans that reported
	// one (0 when none did).
	AvgTTFTMS int64 `json:"avg_ttft_ms"`
}

// RunSpan is one node of a run's ordered span tree. Exactly one of Output /
// OutputRef describes its content: an inline output up to the server's inline
// threshold, or a reference to a blob fetched lazily.
type RunSpan struct {
	SpanID        string          `json:"span_id"`
	ParentSpanID  string          `json:"parent_span_id,omitempty"`
	Depth         int             `json:"depth"`
	Seq           int             `json:"seq"`
	Category      string          `json:"category"`
	Name          string          `json:"name,omitempty"`
	Tool          string          `json:"tool,omitempty"`
	Args          json.RawMessage `json:"args,omitempty"`
	Output        string          `json:"output,omitempty"`
	OutputRef     *RunOutputRef   `json:"output_ref,omitempty"`
	StartOffsetMS int             `json:"start_offset_ms"`
	DurationMS    int             `json:"duration_ms"`
	TokenCount    int64           `json:"token_count,omitempty"`
	TTFTMS        *int            `json:"ttft_ms,omitempty"`
	// ProducedArtifactIDs are the public ids of artifacts this span produced;
	// only a write span declares one, and the server resolves the edge.
	ProducedArtifactIDs []string  `json:"produced_artifact_ids,omitempty"`
	Children            []RunSpan `json:"children,omitempty"`
}

// RunOutputRef points at a span's oversized output, stored as a
// content-addressed blob and fetched lazily.
type RunOutputRef struct {
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated,omitempty"`
}

// RunCreateOptions carries a POST /v1/runs body. Mode selects the ingest shape:
// "" and "batch" create a complete run that is closed on creation; "open" starts
// a live run whose id and link come back immediately. Provenance, access and
// expiry are all server-derived from the credential, so the CLI sends only the
// header fields and the spans.
type RunCreateOptions struct {
	Mode       string
	Title      string
	Prompt     string
	Model      string
	TokenCount int64
	StartedAt  time.Time
	OnBehalfOf string
	// Spans is the raw JSON of the run body's "spans" array, forwarded
	// verbatim: a captured run is usually read from a file, and re-encoding it
	// through a typed struct would drop every field the CLI does not know.
	Spans json.RawMessage
}

// runCreatePayload is the wire body. It is kept unexported: callers compose a
// RunCreateOptions, never wire shape.
type runCreatePayload struct {
	Mode       string          `json:"mode,omitempty"`
	Title      string          `json:"title,omitempty"`
	Prompt     string          `json:"prompt,omitempty"`
	Model      string          `json:"model,omitempty"`
	TokenCount int64           `json:"token_count,omitempty"`
	StartedAt  time.Time       `json:"started_at,omitempty"`
	OnBehalfOf string          `json:"on_behalf_of,omitempty"`
	Spans      json.RawMessage `json:"spans,omitempty"`
}

// CreateRun posts a run to POST /v1/runs and returns the created run. It is a
// mutating command's request, so the caller must have resolved a token before
// calling (SPEC-0008 "Every mutating command carries auth").
func (c *Client) CreateRun(ctx context.Context, opts RunCreateOptions) (*Run, error) {
	payload := runCreatePayload{
		Mode: opts.Mode, Title: opts.Title, Prompt: opts.Prompt, Model: opts.Model,
		TokenCount: opts.TokenCount, StartedAt: opts.StartedAt, OnBehalfOf: opts.OnBehalfOf,
		Spans: opts.Spans,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, http.MethodPost, "/v1/runs", bytes.NewReader(body), "application/json")
	if err != nil {
		return nil, err
	}
	var run Run
	if err := DecodeInto(resp, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// AppendSpans posts spans to POST /v1/runs/{id}/spans and returns the run's
// current state. The server echoes the whole run on every append, so a caller
// paging a large capture gets a response that grows with the run; re-posting a
// span_id already present is an idempotent no-op, which is what makes paging and
// retries safe (SPEC-0004 "appends are additive only").
func (c *Client) AppendSpans(ctx context.Context, id string, spans json.RawMessage) (*Run, error) {
	body, err := json.Marshal(struct {
		Spans json.RawMessage `json:"spans"`
	}{Spans: spans})
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(id)+"/spans", bytes.NewReader(body), "application/json")
	if err != nil {
		return nil, err
	}
	var run Run
	if err := DecodeInto(resp, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// CloseRun closes an open run through POST /v1/runs/{id}/close, stamping its end
// from the span tree so it matches a batch run. Owner-only.
func (c *Client) CloseRun(ctx context.Context, id string) (*Run, error) {
	resp, err := c.Do(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(id)+"/close", nil, "")
	if err != nil {
		return nil, err
	}
	var run Run
	if err := DecodeInto(resp, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// GetRun reads a run through GET /v1/runs/{id}: its header, ordered span tree
// and derived stats. Like every other read it rides the run's link capability
// (ADR-0007), so no credential is needed.
func (c *Client) GetRun(ctx context.Context, id string) (*Run, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/v1/runs/"+url.PathEscape(id), nil, "")
	if err != nil {
		return nil, err
	}
	var run Run
	if err := DecodeInto(resp, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// OpenSpanOutput streams one span's output from
// GET /v1/runs/{id}/spans/{spanID}/output — the lazy fetch a viewer performs only
// when a span is expanded. The caller closes the returned reader.
func (c *Client) OpenSpanOutput(ctx context.Context, id, spanID string) (io.ReadCloser, BodyMeta, error) {
	return c.open(ctx, "/v1/runs/"+url.PathEscape(id)+"/spans/"+url.PathEscape(spanID)+"/output")
}

// DeleteArtifact removes an artifact through DELETE /v1/artifacts/{id}, owner
// only. Delete is a human capability by design (ADR-0004): an agent token gets a
// 403 from the server, which the CLI shows rather than working around.
func (c *Client) DeleteArtifact(ctx context.Context, id string) error {
	resp, err := c.Do(ctx, http.MethodDelete, "/v1/artifacts/"+url.PathEscape(id), nil, "")
	if err != nil {
		return err
	}
	return DecodeError(resp)
}
