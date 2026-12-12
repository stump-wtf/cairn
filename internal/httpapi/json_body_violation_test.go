package httpapi

// JSON body decode violations name the offending field (cairn#511).
//
// Before this, every decode failure rendered as body / invalid_format / "a JSON
// object", so a spans[0].duration_ms sent as a string was indistinguishable from
// a malformed envelope. Now a type mismatch names its field path and the type it
// needed, and malformed JSON names its byte offset. The path is structure, so
// echoing it is safe; the decoder's own message is not, because it quotes the
// offending character.
//
// Governing: ADR-0025, SPEC-0019 VE-1, VE-3, VE-6

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/stump-wtf/cairn/internal/errs"
)

func TestJSONFieldPath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"spans.0.duration_ms", "spans[0].duration_ms"},
		{"spans.0.children.2.name", "spans[0].children[2].name"},
		{"title", "title"},
		{"", "body"},
		{".", "body"},
		{"members.1.content", "members[1].content"},
	} {
		if got := jsonFieldPath(tc.in); got != tc.want {
			t.Errorf("jsonFieldPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestJSONTypeName(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want string
	}{
		{"", "a string"},
		{0, "a number"},
		{int64(0), "a number"},
		{0.0, "a number"},
		{true, "a boolean"},
		{[]int{}, "an array"},
		{map[string]int{}, "an object"},
		{(*int)(nil), "a number"},
	} {
		got := jsonTypeName(reflect.TypeOf(tc.v))
		if got != tc.want {
			t.Errorf("jsonTypeName(%T) = %q, want %q", tc.v, got, tc.want)
		}
	}
	if got := jsonTypeName(nil); got != "a JSON value" {
		t.Errorf("jsonTypeName(nil) = %q, want a JSON value", got)
	}
}

func TestJSONBodyViolationNamesTheField(t *testing.T) {
	// A type mismatch on a nested field: the path and both types.
	var req runRequest
	raw := []byte(`{"spans":[{"duration_ms":"12","output":"x"}]}`)
	typeErr := json.Unmarshal(raw, &req)
	var ute *json.UnmarshalTypeError
	if !errors.As(typeErr, &ute) {
		t.Fatalf("err = %v, want an UnmarshalTypeError", typeErr)
	}
	inv := jsonBodyViolation(typeErr, raw)
	vs := errs.ViolationsOf(inv)
	if len(vs) != 1 {
		t.Fatalf("violations = %+v, want one", vs)
	}
	v := vs[0]
	if v.Field != "spans[0].duration_ms" {
		t.Errorf("field = %q, want spans[0].duration_ms", v.Field)
	}
	if v.Reason != errs.ReasonInvalidFormat {
		t.Errorf("reason = %q, want invalid_format", v.Reason)
	}
	if v.Value == nil || *v.Value != "string" {
		t.Errorf("value = %v, want the sent JSON type echoed", v.Value)
	}
	if !strings.Contains(v.Message, "a number") {
		t.Errorf("message = %q, want it to name the type the field needed", v.Message)
	}
	if errs.CodeOf(inv) != errs.CodeValidation {
		t.Errorf("code = %s, want validation_failed", errs.CodeOf(inv))
	}

	// A deeper path, through a nested array. The index is recovered from the
	// body, not the error path: Go 1.26 omits array indices from
	// UnmarshalTypeError.Field, Go 1.27 includes them, and both must render
	// members[1].content.
	var deeper struct {
		Members []struct {
			Content string `json:"content"`
		} `json:"members"`
	}
	deepRaw := []byte(`{"members":[{"content":"ok"},{"content":7}]}`)
	deepErr := json.Unmarshal(deepRaw, &deeper)
	if dv := errs.ViolationsOf(jsonBodyViolation(deepErr, deepRaw)); len(dv) != 1 || dv[0].Field != "members[1].content" {
		t.Fatalf("nested violations = %+v, want members[1].content", errs.ViolationsOf(jsonBodyViolation(deepErr, deepRaw)))
	}

	// Malformed JSON: the byte offset, and no echo of the offending character.
	synRaw := []byte(`{"spans":[{"duration_ms":12,}]}`)
	synErr := json.Unmarshal(synRaw, &req)
	var se *json.SyntaxError
	if !errors.As(synErr, &se) {
		t.Fatalf("err = %v, want a SyntaxError", synErr)
	}
	sv := errs.ViolationsOf(jsonBodyViolation(synErr, synRaw))
	if len(sv) != 1 || sv[0].Field != "body" {
		t.Fatalf("violations = %+v, want one on body", sv)
	}
	if sv[0].Extra["offset"] != se.Offset {
		t.Errorf("offset = %v, want the decoder's %d", sv[0].Extra["offset"], se.Offset)
	}

	// The body's own top-level type was wrong: the field is the body.
	var top runRequest
	topRaw := []byte(`[1,2,3]`)
	topErr := json.Unmarshal(topRaw, &top)
	if tv := errs.ViolationsOf(jsonBodyViolation(topErr, topRaw)); len(tv) != 1 || tv[0].Field != "body" {
		t.Fatalf("top-level violations = %+v, want one on body", errs.ViolationsOf(jsonBodyViolation(topErr, topRaw)))
	}

	// Over the cap stays too_large with the cap in bytes.
	maxInv := jsonBodyViolation(&http.MaxBytesError{Limit: 512}, nil)
	if mv := errs.ViolationsOf(maxInv); len(mv) != 1 || mv[0].Reason != errs.ReasonTooLarge ||
		mv[0].Limit != int64(512) || mv[0].Unit != errs.UnitBytes {
		t.Fatalf("oversize violation = %+v", errs.ViolationsOf(maxInv))
	}
}

// TestJSONBodyViolationOverREST is the acceptance: a run POST whose
// spans[0].duration_ms is a string comes back naming that field, not the body.
func TestJSONBodyViolationOverREST(t *testing.T) {
	srv := testServer(t, noRateLimit(), storeOpts())

	resp := doRaw(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		`{"mode":"batch","title":"t","spans":[{"span_id":"s1","category":"reason","duration_ms":"12","start_offset_ms":0}]}`,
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
	if got := env.Error.Violations[0].Field; got != "spans[0].duration_ms" {
		t.Errorf("field = %q, want spans[0].duration_ms", got)
	}
	if !strings.Contains(env.Error.Message, "spans[0].duration_ms") {
		t.Errorf("message = %q, want it to name the field", env.Error.Message)
	}

	// Malformed JSON on the same route names the body and its offset. The
	// offset rides in the violation's flattened Extra, which does not survive a
	// decode back into errs.Violation (Extra is json:"-"), so it is checked on
	// the raw envelope.
	resp = doRaw(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		`{"mode":"batch","title":"t",}`, "application/json")
	raw := readBody(t, resp)
	env = decodeError(t, doRaw(t, http.MethodPost, srv.URL+"/v1/runs", "joe",
		`{"mode":"batch","title":"t",}`, "application/json"))
	if len(env.Error.Violations) != 1 || env.Error.Violations[0].Field != "body" {
		t.Fatalf("violations = %+v, want one on body", env.Error.Violations)
	}
	if !strings.Contains(raw, `"offset":`) {
		t.Errorf("envelope = %s, want an offset on the violation", raw)
	}
}

// doRaw posts a hand-written body, so a test can send JSON a typed client would
// never produce.
func doRaw(t *testing.T, method, url, actor, body, contentType string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if actor != "" {
		req.Header.Set("Authorization", "Bearer "+actor)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}
