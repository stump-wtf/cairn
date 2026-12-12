// Package webhook is the core service for the webhook (requestbin) share
// type: it provisions a capture endpoint as an ordinary Cairn artifact, holds
// its captured requests in a bounded, seq-ordered ring buffer — metadata in
// PostgreSQL, oversized bodies spilled to content-addressed object storage —
// and evicts the oldest record whenever a capture would push the buffer past
// its cap. Capture is the core method the public, anonymous-write ingress
// (internal/httpapi's `ANY /h/{id}` route, issue #84) calls for every
// real inbound request; this package's own integration tests also call it
// directly to simulate captures without going through HTTP.
//
// The REST (and later MCP) surfaces are thin adapters over this one package
// (ADR-0003), exactly mirroring internal/trajectory's split for the other live
// share type.
//
// Governing: ADR-0010 (Live Webhook Endpoints and Real-Time Stream Capture),
// ADR-0008 (Storage & Content Model), SPEC-0005 (Webhook Inspector),
// ADR-0029 (Teams and Tenancy), SPEC-0023 (Teams and Tenancy).
//
// @joestump-agent 12/12/2026 - Added the operator request_cap ceiling
// (cairn#341, audit finding A15): DefaultRequestCapMax and the clamp in
// CreateEndpoint.
package webhook

import (
	"fmt"
	"strconv"
	"time"

	"github.com/stump-wtf/cairn/internal/artifact"
	"github.com/stump-wtf/cairn/internal/errs"
	"github.com/stump-wtf/cairn/internal/redact"
	"github.com/stump-wtf/cairn/internal/user"
)

// DefaultRequestCap is the per-endpoint ring-buffer size: at most the last N
// captured requests are retained; overflow evicts the oldest (SPEC-0005
// "Ring-Buffer Retention and Caps", e.g. N = 500).
const DefaultRequestCap = 500

// DefaultRequestCapMax is the operator's default ceiling on a hook's
// request_cap (CAIRN_HOOK_REQUEST_CAP_MAX): a hook created with a larger
// ring buffer is clamped to it, so one user cannot monopolize shared
// storage with a giant buffer (SPEC-0023 REQ "Closing the Audited
// Surfaces", audit finding A15).
const DefaultRequestCapMax = 5000

// DefaultResponseStatus is the fixed, benign status the open ingress
// (internal/httpapi's `ANY /h/{id}` route) records for every capture unless
// the endpoint is configured otherwise — data Cairn returns, never behavior
// an inbound payload can steer (SPEC-0005 "Fixed Benign Response").
const DefaultResponseStatus = 200

// Sentinel domain errors callers distinguish, each mapped to a stable code by
// a transport adapter via errs.CodeOf without string matching (SPEC-0005
// "Error Handling Standards").
var (
	// ErrEndpointNotFound is returned uniformly for an unknown, unauthorized, or
	// expired endpoint id so probing leaks no signal (ADR-0007 link-capability,
	// SPEC-0005 "Unguessable ID & No Enumeration").
	ErrEndpointNotFound = errs.New(errs.CodeNotFound, "webhook endpoint not found")
	// ErrRequestNotFound is returned uniformly for an unknown or evicted
	// captured-request seq.
	ErrRequestNotFound = errs.New(errs.CodeNotFound, "captured request not found")
)

// EndpointInput is the input to CreateEndpoint. Provenance, Access, and
// ExpiresAt are the ordinary artifact envelope a webhook endpoint gets for
// free (SPEC-0002); RequestCap defaults to DefaultRequestCap when zero.
type EndpointInput struct {
	Title      string
	RequestCap int
	Provenance artifact.Provenance
	Access     artifact.AccessPolicy
	ExpiresAt  time.Time
}

func (in EndpointInput) validate() error {
	switch {
	case in.Provenance.Channel == "":
		return errs.Validationf("webhook: provenance channel is required")
	case in.Provenance.ActorID == "" || in.Provenance.CreatedByUserID == "":
		return errs.Validationf("webhook: provenance actor is required")
	case in.Provenance.CapturedAt.IsZero():
		return errs.Validationf("webhook: provenance capture time is required")
	case in.Access.OwnerUserID == "" && in.Access.OwnerTeamID == "":
		return errs.Validationf("webhook: access owner is required")
	case !validOptionalID(in.Provenance.CreatedByUserID) || !validOptionalID(in.Access.OwnerUserID) || !validOptionalID(in.Access.OwnerTeamID):
		return errs.Validationf("webhook: owner and creator must be user ids")
	case in.Access.Visibility == "":
		return errs.Validationf("webhook: access visibility is required")
	case in.ExpiresAt.IsZero():
		return errs.Validationf("webhook: expiry is required")
	case in.RequestCap < 0:
		// The one caller-supplied field here: a typed violation (SPEC-0019
		// VE-1, VE-6). The checks above are server-derived invariants a client
		// cannot cause, so they stay bare (ADR-0025 non-goal).
		return fmt.Errorf("webhook: request cap must not be negative: %w",
			errs.Violate("request_cap", errs.LocBody, errs.ReasonNotPositive, errs.WithValue(strconv.Itoa(in.RequestCap)),
				errs.WithExpect(fmt.Sprintf("a non-negative number of requests (0 takes the default of %d)", DefaultRequestCap))))
	}
	return nil
}

// validOptionalID reports whether id is empty or a user id, so a malformed
// owner or creator is refused before it reaches the uuid columns.
func validOptionalID(id string) bool {
	return id == "" || user.ValidID(id)
}

// Endpoint is a webhook endpoint: its artifact envelope plus the ring-buffer
// cap the owner configured (or the default).
type Endpoint struct {
	PublicID   string
	Title      string
	RequestCap int
	Provenance artifact.Provenance
	Access     artifact.AccessPolicy
	ExpiresAt  time.Time
	CreatedAt  time.Time
}

// BodyRef references a captured request's oversized body stored as a
// content-addressed blob (SPEC-0005 "Body stored verbatim and
// content-addressed"). It is fetched lazily on expand.
type BodyRef struct {
	SHA256    string
	Size      int64
	Truncated bool
}

// CaptureInput is one inbound request as the open ingress presents it to
// Capture. Headers is a sanitized-on-write multi-map (SPEC-0005 "Header
// Hygiene & Ephemerality as Containment"); Status is the fixed response Cairn
// decided to return, recorded as data rather than derived from the payload
// (SPEC-0005 "Fixed Benign Response").
type CaptureInput struct {
	Method      string
	Path        string
	Query       string
	Headers     map[string][]string
	ContentType string
	Body        []byte
	Status      int
}

func (in CaptureInput) validate() error {
	if in.Method == "" {
		return errs.Validationf("webhook: captured request method is required")
	}
	if in.Status < 100 || in.Status > 599 {
		return errs.Validationf("webhook: captured response status must be a valid HTTP status")
	}
	return nil
}

// Request is one captured request record: the seq-ordered, PostgreSQL-resident
// metadata the inspector queries for the status mix and method counts without
// ever reading a body (SPEC-0005 "Metadata queryable without reading the
// body"), plus its body disposition. Seq is the request's stable identity —
// monotonic per endpoint, never reused even across ring-buffer eviction — and
// is the webhook_request anchor target (SPEC-0005).
type Request struct {
	Seq         int64
	ReceivedAt  time.Time
	Method      string
	Path        string
	Query       string
	Headers     map[string][]string
	Status      int
	ContentType string
	BodySize    int64
	// Exactly one of Inline / Ref describes the body (both zero => empty body).
	Inline []byte
	Ref    *BodyRef
	// Redaction is what the ingest scanner did to the query, headers and body
	// before they were stored (SPEC-0017 RD-4, RD-9). Every field above holds
	// the stored, masked form. Withheld names the fields (FieldQuery,
	// FieldHeaders, FieldBody) Cairn replaced with a notice because it could
	// not store them safely (see redaction.go).
	Redaction redact.Summary
	Withheld  []string
}
