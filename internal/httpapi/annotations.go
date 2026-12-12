package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/cairn/internal/annotation"
	"github.com/stump-wtf/cairn/internal/errs"
	"github.com/stump-wtf/cairn/internal/event"
	"github.com/stump-wtf/cairn/internal/sharetype"
)

// maxAnnotationRequestBytes bounds an annotation request body before it is
// buffered, so an oversize comment or reaction payload is rejected with 413
// rather than read into memory (SPEC-0006 REQ "Request Body Size Limits"). It
// sits comfortably above the service-level 16 KiB comment-body invariant so the
// service's own validation, not the transport cap, explains a merely-too-long
// body.
const maxAnnotationRequestBytes = 32 << 10

// reactionRequest is the POST/DELETE reactions body: the anchor to attach to
// and the emoji. anchor_ref is the raw locator object, validated per anchor_type
// by the registry (an absent ref is the whole-artifact `{}`). on_behalf_of
// records an agent acting for the human, exactly as on a comment (SPEC-0016
// EV-6); it is ignored on DELETE, which matches by actor and kind alone.
type reactionRequest struct {
	AnchorType string          `json:"anchor_type"`
	AnchorRef  json.RawMessage `json:"anchor_ref,omitempty"`
	Emoji      string          `json:"emoji"`
	OnBehalfOf string          `json:"on_behalf_of,omitempty"`
}

// reactionResponse is the JSON view of a stored reaction. ID is the handle the
// DELETE /reactions/{rid} shape removes. actor_kind is the server-derived kind
// of the credential that reacted ("" for a row older than kinds), so a viewer
// can show an agent's reaction the way it shows an agent's comment.
type reactionResponse struct {
	ID         int64           `json:"id"`
	AnchorType string          `json:"anchor_type"`
	AnchorRef  json.RawMessage `json:"anchor_ref"`
	Emoji      string          `json:"emoji"`
	ActorID    string          `json:"actor_id"`
	ActorKind  string          `json:"actor_kind"`
	OnBehalfOf string          `json:"on_behalf_of,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

// tallyResponse is the GET reactions view: per-anchor emoji tallies plus the
// requesting actor's "did I react" flag (empty actor ⇒ all false).
type tallyResponse struct {
	Reactions []tallyView `json:"reactions"`
}

// tallyView is one per-anchor emoji tally. human_count and agent_count split
// count by the stored actor kind; rows older than kinds are in neither.
// reactors is present only on an ?include=reactors read: the rows behind the
// tally, oldest first, with the provenance a comment carries.
type tallyView struct {
	AnchorType string        `json:"anchor_type"`
	AnchorKey  string        `json:"anchor_key"`
	Emoji      string        `json:"emoji"`
	Count      int           `json:"count"`
	HumanCount int           `json:"human_count"`
	AgentCount int           `json:"agent_count"`
	Reacted    bool          `json:"reacted"`
	Reactors   []reactorView `json:"reactors,omitempty"`
}

// reactorView is one reaction row behind a tally: who reacted, the
// server-derived kind they reacted as ("" for a row older than kinds), and the
// self-reported harness they acted through — the same provenance fields a
// commentResponse carries (SPEC-0016 EV-6, SPEC-0009). id is the handle
// DELETE /reactions/{rid} takes.
type reactorView struct {
	ID         int64     `json:"id"`
	ActorID    string    `json:"actor_id"`
	ActorKind  string    `json:"actor_kind"`
	OnBehalfOf string    `json:"on_behalf_of,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// includeReactors is the only value GET /reactions accepts for ?include.
const includeReactors = "reactors"

// commentRequest is the POST comments body. A nil parent_id is a thread root; a
// reply may omit the anchor to inherit its root's (SPEC-0006 "Threaded
// Comments"). on_behalf_of records an agent acting for the human.
type commentRequest struct {
	AnchorType string          `json:"anchor_type"`
	AnchorRef  json.RawMessage `json:"anchor_ref,omitempty"`
	ParentID   *int64          `json:"parent_id,omitempty"`
	OnBehalfOf string          `json:"on_behalf_of,omitempty"`
	Body       string          `json:"body"`
}

// commentResponse is the JSON view of a comment. A soft-deleted comment renders
// as a tombstone: deleted=true, empty body, structure intact.
type commentResponse struct {
	ID         int64           `json:"id"`
	AnchorType string          `json:"anchor_type"`
	AnchorRef  json.RawMessage `json:"anchor_ref"`
	AnchorKey  string          `json:"anchor_key"`
	ParentID   *int64          `json:"parent_id,omitempty"`
	ActorID    string          `json:"actor_id"`
	ActorKind  string          `json:"actor_kind"`
	OnBehalfOf string          `json:"on_behalf_of,omitempty"`
	Body       string          `json:"body"`
	CreatedAt  time.Time       `json:"created_at"`
	EditedAt   *time.Time      `json:"edited_at,omitempty"`
	Deleted    bool            `json:"deleted"`
	// OwnerRedaction is what the ingest scan did to the body, set only on the
	// create response to the comment's author (SPEC-0017 RD-9) and omitted
	// from every listing.
	OwnerRedaction
}

type commentsResponse struct {
	Comments []commentResponse `json:"comments"`
}

// handleReact records an idempotent reaction (SPEC-0006 REQ "Idempotent
// Reactions"). A first react returns 201; reacting again with the same
// (anchor, emoji, actor) is a no-op that returns 200 with the existing row, so
// a double-tap never duplicates or double-counts.
func (s *Server) handleReact(w http.ResponseWriter, r *http.Request) {
	p, ok := principalFrom(r.Context())
	if !ok {
		s.writeError(w, r, errs.ErrUnauthorized, nil)
		return
	}
	id := chi.URLParam(r, "id")
	var req reactionRequest
	if err := s.decodeAnnotationBody(w, r, &req); err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	reaction, created, err := s.annot.React(
		r.Context(), id, sharetype.Anchor(req.AnchorType), req.AnchorRef, req.Emoji, bodyActor(p, req.OnBehalfOf))
	if err != nil {
		s.writeError(w, r, err, map[string]string{"id": id, "anchor_type": req.AnchorType})
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, toReactionResponse(reaction))
}

// handleUnreact is the toggle-off half: it removes the caller's (anchor, emoji)
// reaction addressed by value rather than id, so a client that reacted can
// un-react without tracking the row id. Removing a reaction that is not there
// is a no-op — the toggle is idempotent — so both cases return 204.
func (s *Server) handleUnreact(w http.ResponseWriter, r *http.Request) {
	p, ok := principalFrom(r.Context())
	if !ok {
		s.writeError(w, r, errs.ErrUnauthorized, nil)
		return
	}
	id := chi.URLParam(r, "id")
	var req reactionRequest
	if err := s.decodeAnnotationBody(w, r, &req); err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	if _, err := s.annot.Unreact(
		r.Context(), id, sharetype.Anchor(req.AnchorType), req.AnchorRef, req.Emoji, p.EventActor()); err != nil {
		s.writeError(w, r, err, map[string]string{"id": id, "anchor_type": req.AnchorType})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleUnreactByID is the ADR-0012 DELETE /reactions/{rid} shape: it removes
// one reaction row by id, author-only (a foreign row is 403, a missing one is a
// uniform 404, both scoped to this artifact so nothing leaks).
func (s *Server) handleUnreactByID(w http.ResponseWriter, r *http.Request) {
	p, ok := principalFrom(r.Context())
	if !ok {
		s.writeError(w, r, errs.ErrUnauthorized, nil)
		return
	}
	id := chi.URLParam(r, "id")
	rid, err := parseReactionID(chi.URLParam(r, "rid"))
	if err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	if err := s.annot.UnreactByID(r.Context(), id, rid, p.EventActor()); err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// parseReactionID parses the {rid} path segment (SPEC-0019 VE-1, VE-6).
func parseReactionID(raw string) (int64, error) {
	rid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("reaction id %q: %w", raw, errs.Violate("rid", errs.LocPath, errs.ReasonInvalidFormat,
			errs.WithValue(raw), errs.WithExpect("an integer reaction id")))
	}
	return rid, nil
}

// handleListReactions returns the per-anchor emoji tallies for one artifact
// (SPEC-0006 REQ "Count Aggregation", per-anchor tier). The read follows the
// artifact's link capability: a valid id reads, an unknown/expired id is a
// uniform 404. When the reader is authenticated, each tally carries their "did
// I react" flag; an anonymous link read gets all-false.
//
// ?include=reactors also returns the rows behind each tally with their actor,
// kind and on_behalf_of, so a viewer can show an agent's reaction the way it
// shows an agent's comment. It is opt-in so the default read stays the one
// GROUP BY the per-anchor tier specifies. The rows are a second read: under a
// concurrent react a tally's count and its reactors can differ by that row.
//
// Governing: SPEC-0006 REQ "Count Aggregation", SPEC-0016 EV-6, SPEC-0009 REQ
// "Actor Captures Human and On-Behalf-Of Model".
func (s *Server) handleListReactions(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	withReactors := false
	switch r.URL.Query().Get("include") {
	case "":
	case includeReactors:
		withReactors = true
	default:
		s.writeError(w, r, errs.Validationf("include must be %q", includeReactors), map[string]string{"id": id})
		return
	}
	tallies, err := s.annot.ReactionTallies(r.Context(), id, s.optionalActor(r))
	if err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	var byTally map[tallyKey][]reactorView
	if withReactors {
		rows, err := s.annot.ListReactions(r.Context(), id)
		if err != nil {
			s.writeError(w, r, err, map[string]string{"id": id})
			return
		}
		byTally = make(map[tallyKey][]reactorView, len(tallies))
		for _, row := range rows {
			k := tallyKey{string(row.Anchor.Type), row.Anchor.Key, row.Emoji}
			byTally[k] = append(byTally[k], reactorView{
				ID:         row.ID,
				ActorID:    row.ActorID,
				ActorKind:  string(row.ActorKind),
				OnBehalfOf: row.OnBehalfOf,
				CreatedAt:  row.CreatedAt,
			})
		}
	}
	out := tallyResponse{Reactions: make([]tallyView, 0, len(tallies))}
	for _, t := range tallies {
		out.Reactions = append(out.Reactions, tallyView{
			AnchorType: string(t.AnchorType),
			AnchorKey:  t.AnchorKey,
			Emoji:      t.Emoji,
			Count:      t.Count,
			HumanCount: t.HumanCount,
			AgentCount: t.AgentCount,
			Reacted:    t.Reacted,
			Reactors:   byTally[tallyKey{string(t.AnchorType), t.AnchorKey, t.Emoji}],
		})
	}
	s.writeJSON(w, http.StatusOK, out)
}

// tallyKey is the (anchor_type, anchor_key, emoji) grouping a tally and its
// reactor rows share.
type tallyKey struct{ anchorType, anchorKey, emoji string }

// handleComment posts a comment or a one-level reply (SPEC-0006 REQ "Threaded
// Comments"). Registry validation gates the anchor — a comment on a
// non-commentable anchor (e.g. any webhook anchor) is validation_failed and
// persists nothing.
func (s *Server) handleComment(w http.ResponseWriter, r *http.Request) {
	p, ok := principalFrom(r.Context())
	if !ok {
		s.writeError(w, r, errs.ErrUnauthorized, nil)
		return
	}
	id := chi.URLParam(r, "id")
	var req commentRequest
	if err := s.decodeAnnotationBody(w, r, &req); err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	comment, err := s.annot.AddComment(r.Context(), id, annotation.CommentInput{
		AnchorType: sharetype.Anchor(req.AnchorType),
		AnchorRef:  req.AnchorRef,
		ParentID:   req.ParentID,
		Actor:      bodyActor(p, req.OnBehalfOf),
		Body:       req.Body,
	})
	if err != nil {
		s.writeError(w, r, err, map[string]string{"id": id, "anchor_type": req.AnchorType})
		return
	}
	resp := toCommentResponse(comment)
	resp.OwnerRedaction = ownerRedactionOf(comment.Redaction)
	s.writeJSON(w, http.StatusCreated, resp)
}

// bodyActor is the author of a REST comment or reaction. The actor — and so
// its kind and auth — comes from the principal alone. on_behalf_of is the one
// asserted field the body may set: it names a harness for display and never
// changes the derived kind, and neither commentRequest nor reactionRequest has
// a field a client could use to assert one (SPEC-0016 EV-4 "Client cannot
// assert the kind", EV-6 on_behalf_of "populated exactly as for comments").
func bodyActor(p *Principal, onBehalfOf string) event.Actor {
	a := p.EventActor()
	a.OnBehalfOf = onBehalfOf
	return a
}

// handleListComments returns one artifact's comments in thread order with
// tombstones preserved (SPEC-0006 "Threaded Comments"). Link-capability read:
// valid id reads, unknown/expired id is a uniform 404.
func (s *Server) handleListComments(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	comments, err := s.annot.ListComments(r.Context(), id)
	if err != nil {
		s.writeError(w, r, err, map[string]string{"id": id})
		return
	}
	out := commentsResponse{Comments: make([]commentResponse, 0, len(comments))}
	actors := make([]string, 0, len(comments))
	for _, c := range comments {
		out.Comments = append(out.Comments, toCommentResponse(c))
		actors = append(actors, c.ActorID)
	}
	// This read is link-capability, so anonymous readers reach it too: every
	// commenter but the viewer is shown by display handle, exactly as the web
	// shell's thread is (SPEC-0023 REQ "Users and Identities", audit A18).
	viewer, _ := s.optionalPrincipal(r)
	shown := s.displayActors(r.Context(), viewer, actors...)
	for i := range out.Comments {
		out.Comments[i].ActorID = shown[out.Comments[i].ActorID]
	}
	s.writeJSON(w, http.StatusOK, out)
}

// decodeAnnotationBody caps the request body at maxAnnotationRequestBytes and
// decodes it as JSON. An oversize body is 413 (before the whole payload is
// buffered); malformed JSON is validation_failed. Bounding here, not in the
// service, keeps the 413 a transport concern (SPEC-0006 REQ "Request Body Size
// Limits").
func (s *Server) decodeAnnotationBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxAnnotationRequestBytes)
	raw, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		return fmt.Errorf("decode annotation body: %w", jsonBodyViolation(readErr, raw))
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(dst); err != nil {
		return fmt.Errorf("decode annotation body: %w", jsonBodyViolation(err, raw))
	}
	return nil
}

// jsonBodyViolation maps a JSON body decode failure to the violation that names
// it: body too_large at the MaxBytesReader cap (413); a type mismatch on a
// named field, carrying that field's path and the type it needed; or malformed
// JSON, carrying the byte offset. The decoder's own message is kept for the log
// line only, because it quotes the offending character and so can carry part of
// whatever the caller sent.
//
// raw is the request body as read, kept so the field path can recover the
// array indices encoding/json's error path omits (see jsonFieldFromDoc).
//
// The field path is structure, not value, so it is always safe to echo: a
// spans[0].output failure says so instead of being indistinguishable from a
// malformed envelope.
//
// Governing: ADR-0025, SPEC-0019 VE-1, VE-3, VE-6
func jsonBodyViolation(err error, raw []byte) error {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return errs.Violate("body", errs.LocBody, errs.ReasonTooLarge, errs.WithLimit(maxErr.Limit, errs.UnitBytes)).Because(err)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := jsonFieldPath(typeErr.Field)
		var doc any
		if json.NewDecoder(bytes.NewReader(raw)).Decode(&doc) == nil {
			field = jsonFieldFromDoc(doc, typeErr.Field, typeErr.Type)
		}
		return errs.Violate(field, errs.LocBody, errs.ReasonInvalidFormat,
			errs.WithValue(typeErr.Value), errs.WithExpect(jsonTypeName(typeErr.Type))).Because(err)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return errs.Violate("body", errs.LocBody, errs.ReasonInvalidFormat,
			errs.WithExpect("a JSON object"), errs.WithExtra("offset", syntaxErr.Offset)).Because(err)
	}
	return errs.Violate("body", errs.LocBody, errs.ReasonInvalidFormat, errs.WithExpect("a JSON object")).Because(err)
}

// jsonFieldFromDoc recovers the array indices encoding/json's error path
// omits. Go 1.26's UnmarshalTypeError.Field names a field inside an array
// element without the index (spans.duration_ms); Go 1.27 includes it
// (spans.0.duration_ms). Walking the decoded body alongside the dotted path
// finds the element whose value actually failed the type check, so the
// rendered path is the same on either toolchain.
func jsonFieldFromDoc(doc any, field string, want reflect.Type) string {
	if field == "" {
		return "body"
	}
	segs := strings.Split(field, ".")
	var b strings.Builder
	cur := doc
	for i := 0; i < len(segs); i++ {
		seg := segs[i]
		switch node := cur.(type) {
		case map[string]any:
			child, ok := node[seg]
			if !ok {
				return jsonFieldPath(field)
			}
			if b.Len() > 0 {
				b.WriteString(".")
			}
			b.WriteString(seg)
			cur = child
		case []any:
			if n, convErr := strconv.Atoi(seg); convErr == nil {
				if n < 0 || n >= len(node) {
					return jsonFieldPath(field)
				}
				b.WriteString("[" + strconv.Itoa(n) + "]")
				cur = node[n]
				continue
			}
			idx, ok := findFailingIndex(node, segs[i:], want)
			if !ok {
				return jsonFieldPath(field)
			}
			b.WriteString("[" + strconv.Itoa(idx) + "]")
			cur = node[idx]
			i-- // re-process the same segment against the element below
		default:
			return jsonFieldPath(field)
		}
	}
	if b.Len() == 0 {
		return "body"
	}
	return b.String()
}

// findFailingIndex finds the array element whose value fails the remaining
// path's type check: the element encoding/json actually rejected. Each
// element is walked along segs (starting at the current segment); the first
// one whose final value does not match want wins.
func findFailingIndex(node []any, segs []string, want reflect.Type) (int, bool) {
	for idx, el := range node {
		cur := el
		resolved := true
		for _, seg := range segs {
			switch n := cur.(type) {
			case map[string]any:
				child, found := n[seg]
				if !found {
					resolved = false
					break
				}
				cur = child
			case []any:
				m, convErr := strconv.Atoi(seg)
				if convErr != nil || m < 0 || m >= len(n) {
					resolved = false
					break
				}
				cur = n[m]
			default:
				resolved = false
				break
			}
		}
		if resolved && matchesType(cur, want) {
			continue
		}
		return idx, true
	}
	return 0, false
}

// matchesType reports whether a JSON value decoded into any satisfies want
// the way encoding/json checks it: numbers arrive as float64, and a JSON null
// leaves any Go type untouched.
func matchesType(v any, want reflect.Type) bool {
	if want == nil {
		return true
	}
	switch want.Kind() {
	case reflect.String:
		_, ok := v.(string)
		return ok
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		_, ok := v.(float64)
		return ok
	case reflect.Bool:
		_, ok := v.(bool)
		return ok
	case reflect.Slice:
		_, ok := v.([]any)
		return ok
	case reflect.Map:
		_, ok := v.(map[string]any)
		return ok
	case reflect.Pointer, reflect.Interface:
		return matchesType(v, want.Elem())
	default:
		return true
	}
}

// jsonFieldPath renders encoding/json's dotted error path as the JSON path a
// caller wrote: spans.0.output becomes spans[0].output, and an empty path (the
// body's own top-level type was wrong) becomes "body".
func jsonFieldPath(path string) string {
	if path == "" {
		return "body"
	}
	var b strings.Builder
	for _, seg := range strings.Split(path, ".") {
		if seg == "" {
			continue
		}
		if n, err := strconv.Atoi(seg); err == nil {
			b.WriteString("[" + strconv.Itoa(n) + "]")
			continue
		}
		if b.Len() > 0 {
			b.WriteString(".")
		}
		b.WriteString(seg)
	}
	if b.Len() == 0 {
		return "body"
	}
	return b.String()
}

// jsonTypeName describes the Go type a field needed, in the words a JSON caller
// uses for it, so the violation can say what to send instead.
func jsonTypeName(t reflect.Type) string {
	if t == nil {
		return "a JSON value"
	}
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "a number"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Bool:
		return "a boolean"
	case reflect.Slice:
		return "an array"
	case reflect.Map:
		return "an object"
	case reflect.Pointer, reflect.Interface:
		return jsonTypeName(t.Elem())
	default:
		return "a JSON value"
	}
}

// optionalActor resolves the caller's user id and derived kind when the read
// carries valid credentials, or the zero Viewer for an anonymous link read. It
// never rejects: annotation reads are gated by the artifact's link capability,
// not by authentication, so an absent or invalid credential simply yields the
// anonymous "did I react" view (all false). The kind matters: a human's
// browser must not see their agent's reaction as their own toggle.
func (s *Server) optionalActor(r *http.Request) annotation.Viewer {
	if s.auth == nil {
		return annotation.Viewer{}
	}
	p, err := s.auth.Authenticate(r)
	if err != nil || p == nil {
		return annotation.Viewer{}
	}
	a := p.EventActor()
	return annotation.Viewer{UserID: a.UserID, Kind: a.Kind}
}

func toReactionResponse(r annotation.Reaction) reactionResponse {
	return reactionResponse{
		ID:         r.ID,
		AnchorType: string(r.Anchor.Type),
		AnchorRef:  r.Anchor.Ref,
		Emoji:      r.Emoji,
		ActorID:    r.ActorID,
		ActorKind:  string(r.ActorKind),
		OnBehalfOf: r.OnBehalfOf,
		CreatedAt:  r.CreatedAt,
	}
}

func toCommentResponse(c annotation.Comment) commentResponse {
	return commentResponse{
		ID:         c.ID,
		AnchorType: string(c.Anchor.Type),
		AnchorRef:  c.Anchor.Ref,
		AnchorKey:  c.Anchor.Key,
		ParentID:   c.ParentID,
		ActorID:    c.ActorID,
		ActorKind:  string(c.ActorKind),
		OnBehalfOf: c.OnBehalfOf,
		Body:       c.Body,
		CreatedAt:  c.CreatedAt,
		EditedAt:   c.EditedAt,
		Deleted:    c.Deleted,
	}
}
