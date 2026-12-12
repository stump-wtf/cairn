package trajectory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stump-wtf/cairn/internal/errs"
	"github.com/stump-wtf/cairn/internal/redact"
)

// Governing: ADR-0025, SPEC-0019 VE-1, VE-4, VE-6

type wantViolation struct {
	field  string
	reason errs.Reason
}

func prepareFresh(spans ...SpanInput) error {
	_, err := prepareSpans(map[string]int{}, map[string]int{}, map[string]bool{}, spans)
	return err
}

func assertViolations(t *testing.T, err error, want ...wantViolation) []errs.Violation {
	t.Helper()
	if errs.CodeOf(err) != errs.CodeValidation {
		t.Fatalf("err = %v, want validation_failed", err)
	}
	vs := errs.ViolationsOf(err)
	if len(vs) != len(want) {
		t.Fatalf("violations = %+v, want %d", vs, len(want))
	}
	for i, w := range want {
		if vs[i].Field != w.field || vs[i].Reason != w.reason || vs[i].Location != errs.LocBody {
			t.Fatalf("violation %d = %+v, want %s on %s", i, vs[i], w.reason, w.field)
		}
	}
	return vs
}

// VE-4: every structural problem in one batch is reported, in payload order,
// and the error still matches each sentinel it stands for.
func TestPrepareSpansReportsEveryProblem(t *testing.T) {
	err := prepareFresh(
		SpanInput{SpanID: "ok", Category: CategoryReason},
		SpanInput{SpanID: "blank", Category: "  "},
		SpanInput{SpanID: "orphan", ParentSpanID: "ghost", Category: CategoryExec},
		SpanInput{SpanID: "busy", Category: CategoryReason, Tool: "bash", DurationMS: -1},
	)
	vs := assertViolations(t, err,
		wantViolation{"spans[1].category", errs.ReasonRequired},
		wantViolation{"spans[2].parent_span_id", errs.ReasonNotAllowed},
		wantViolation{"spans[3].tool", errs.ReasonNotAllowed},
		wantViolation{"spans[3].duration_ms", errs.ReasonNotPositive},
	)
	if !errors.Is(err, ErrEmptyCategory) || !errors.Is(err, ErrUnknownParent) {
		t.Fatalf("err = %v, want both ErrEmptyCategory and ErrUnknownParent in the chain", err)
	}
	if vs[1].Value == nil || *vs[1].Value != "ghost" {
		t.Fatalf("parent violation = %+v, want the unknown parent echoed", vs[1])
	}
	if !strings.HasPrefix(errs.Summary(vs), "4 problems: spans[1].category: ") {
		t.Fatalf("summary = %q", errs.Summary(vs))
	}
}

// A cycle names each member, not the spans that merely descend from it; a
// self-parent is named as such.
func TestPrepareSpansCycleNamesItsMembers(t *testing.T) {
	err := prepareFresh(
		SpanInput{SpanID: "a", ParentSpanID: "b", Category: CategoryReason},
		SpanInput{SpanID: "b", ParentSpanID: "a", Category: CategoryReason},
		SpanInput{SpanID: "c", ParentSpanID: "a", Category: CategoryReason},
		SpanInput{SpanID: "d", ParentSpanID: "d", Category: CategoryReason},
	)
	vs := assertViolations(t, err,
		wantViolation{"spans[0].parent_span_id", errs.ReasonNotAllowed},
		wantViolation{"spans[1].parent_span_id", errs.ReasonNotAllowed},
		wantViolation{"spans[3].parent_span_id", errs.ReasonNotAllowed},
	)
	if !strings.Contains(vs[0].Message, "cycle") || !strings.Contains(vs[2].Message, "its own parent") {
		t.Fatalf("messages = %q / %q", vs[0].Message, vs[2].Message)
	}
	if !errors.Is(err, ErrUnknownParent) || errors.Is(err, ErrEmptyCategory) {
		t.Fatalf("err = %v, want only ErrUnknownParent", err)
	}
}

// Missing and duplicate span_ids are reported per span, and duplicates do not
// stall the depth fixpoint.
func TestPrepareSpansSpanIDViolations(t *testing.T) {
	_, err := prepareSpans(map[string]int{"old": 0}, map[string]int{"": 1}, map[string]bool{"old": true}, []SpanInput{
		{SpanID: "", Category: CategoryReason},
		{SpanID: "old", Category: CategoryReason},
		{SpanID: "x", Category: CategoryReason},
		{SpanID: "x", ParentSpanID: "x", Category: CategoryReason},
	})
	assertViolations(t, err,
		wantViolation{"spans[0].span_id", errs.ReasonRequired},
		wantViolation{"spans[1].span_id", errs.ReasonDuplicate},
		wantViolation{"spans[3].span_id", errs.ReasonDuplicate},
		wantViolation{"spans[3].parent_span_id", errs.ReasonNotAllowed},
	)
}

func TestPrepareSpansFieldViolations(t *testing.T) {
	long := strings.Repeat("x", MaxCategoryLen+1)
	err := prepareFresh(
		SpanInput{SpanID: "s0", Category: Category(long)},
		SpanInput{SpanID: "s1", Category: CategoryRead, ProducedArtifactID: "abc", StartOffsetMS: -5},
	)
	vs := assertViolations(t, err,
		wantViolation{"spans[0].category", errs.ReasonTooLong},
		wantViolation{"spans[1].produced_artifact_id", errs.ReasonNotAllowed},
		wantViolation{"spans[1].start_offset_ms", errs.ReasonNotPositive},
	)
	if vs[0].Limit != MaxCategoryLen || vs[0].Unit != errs.UnitChars || vs[0].Value == nil || len(*vs[0].Value) != errs.MaxValueBytes {
		t.Fatalf("category violation = %+v, want a 64-char limit and a capped echo", vs[0])
	}
	if vs[2].Value == nil || *vs[2].Value != "-5" {
		t.Fatalf("timing violation = %+v, want -5 echoed", vs[2])
	}
}

// A batch far larger than the violation cap is bounded, not echoed whole.
func TestPrepareSpansViolationsBounded(t *testing.T) {
	spans := make([]SpanInput, errs.MaxViolations*3)
	for i := range spans {
		spans[i] = SpanInput{SpanID: "s" + strings.Repeat("x", i), Category: ""}
	}
	if vs := errs.ViolationsOf(prepareFresh(spans...)); len(vs) != errs.MaxViolations {
		t.Fatalf("violations = %d, want the cap of %d", len(vs), errs.MaxViolations)
	}
}

// VE-4: every oversize output in a batch is named, and the cap is checked
// before any output is staged. The service has no object store, so staging
// the first span's (spillable, in-cap) output would panic.
func TestSpanOutputCapNamesEveryOversizeSpan(t *testing.T) {
	svc := NewService(nil, nil, Options{InlineThresholdBytes: 2, MaxOutputBytes: 4})
	_, err := svc.AppendSpans(context.Background(), "x", "alice", []SpanInput{
		{SpanID: "s0", Category: CategoryExec, Output: []byte("abc")},
		{SpanID: "s1", Category: CategoryExec, Output: []byte("12345")},
		{SpanID: "s2", Category: CategoryExec, Output: []byte("123456")},
	})
	if errs.CodeOf(err) != errs.CodePayloadTooLarge || !errors.Is(err, errs.ErrTooLarge) {
		t.Fatalf("err = %v, want payload_too_large", err)
	}
	vs := errs.ViolationsOf(err)
	if len(vs) != 2 {
		t.Fatalf("violations = %+v, want spans 1 and 2", vs)
	}
	for i, v := range vs {
		if v.Field != spanField(i+1, "output") || v.Reason != errs.ReasonTooLarge || v.Limit != int64(4) || v.Unit != errs.UnitBytes || v.Value != nil {
			t.Fatalf("violation %d = %+v, want spans[%d].output too_large at 4 bytes, no echo", i, v, i+1)
		}
	}
}

// seq is arrival order per parent, not start_offset_ms order (cairn#514): the
// schema, the run_capture prompt and the agent guide all say to send spans in the
// order they started, and this is the rule that makes that statement true. A
// batch posted out of timeline order keeps its posted order among siblings, and a
// later append continues the sequence its parent already has.
func TestPrepareSpansSeqIsArrivalOrder(t *testing.T) {
	prepared, err := prepareSpans(map[string]int{}, map[string]int{}, map[string]bool{}, []SpanInput{
		{SpanID: "late", ParentSpanID: "", Category: CategoryExec, StartOffsetMS: 9000, DurationMS: 100},
		{SpanID: "early", ParentSpanID: "", Category: CategoryExec, StartOffsetMS: 0, DurationMS: 100},
		{SpanID: "mid", ParentSpanID: "", Category: CategoryExec, StartOffsetMS: 4000, DurationMS: 100},
		{SpanID: "child-b", ParentSpanID: "early", Category: CategoryRead, StartOffsetMS: 10, DurationMS: 10},
		{SpanID: "child-a", ParentSpanID: "early", Category: CategoryRead, StartOffsetMS: 5, DurationMS: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, p := range prepared {
		got[p.in.SpanID] = p.seq
	}
	for id, want := range map[string]int{"late": 0, "early": 1, "mid": 2, "child-b": 0, "child-a": 1} {
		if got[id] != want {
			t.Errorf("%s seq = %d, want %d", id, got[id], want)
		}
	}

	// A later append continues the parent's sequence rather than restarting it.
	existingChildCount := map[string]int{"early": 2}
	appended, err := prepareSpans(map[string]int{"early": 1}, existingChildCount, map[string]bool{"early": true}, []SpanInput{
		{SpanID: "child-c", ParentSpanID: "early", Category: CategoryRead, StartOffsetMS: 20, DurationMS: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if appended[0].seq != 2 {
		t.Errorf("appended child seq = %d, want 2 (continuing the parent's existing 2 children)", appended[0].seq)
	}
}

// A scanner refusal on a run field carries SPEC-0019 violations naming that
// field, instead of collapsing into the generic violation (SPEC-0019 VE-6).
// Three refusals, three reasons: a secret the scanner masked-and-still-found,
// one it could not mask at all, and a field too large to scan.
//
// Governing: ADR-0023, SPEC-0017 RD-11; ADR-0025, SPEC-0019 VE-1, VE-2, VE-6
func TestScanErrNamesTheRefusedField(t *testing.T) {
	sc := testScanner(t)
	tok := plantedToken(31)

	// A too-large field is refused with its own reason and the cap. A scanner
	// built with a small cap is the only way to reach it on a short field.
	small, err := redact.New(redact.Config{MaxScanBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := small.Text(context.Background(), "ignored", strings.Repeat("a", 2048), redact.ModeMask); err == nil {
		t.Fatal("a 2 KiB field under a 1 KiB cap was not refused")
	}

	// A refusal built directly, the shape Scanner.Text returns in mask mode
	// when masking left the value detectable.
	unmaskable := scanErr("spans[2].output", &redact.Rejection{
		Field: "spans[2].output", Reason: redact.ReasonSecretDetected,
		Findings:   []redact.Finding{{Rule: "github-pat", Line: 3, Column: 8}},
		Unmaskable: true,
	})
	vs := errs.ViolationsOf(unmaskable)
	if len(vs) != 1 {
		t.Fatalf("violations = %+v, want one", vs)
	}
	if vs[0].Field != "spans[2].output" || vs[0].Reason != errs.ReasonSecretDetected {
		t.Fatalf("violation = %+v, want spans[2].output secret_detected", vs[0])
	}
	if vs[0].Extra["rule"] != "github-pat" || vs[0].Extra["line"] != 3 || vs[0].Extra["column"] != 8 {
		t.Errorf("violation extras = %+v, want the finding's rule, line and column", vs[0].Extra)
	}
	if !strings.Contains(vs[0].Message, "could not be masked") {
		t.Errorf("message = %q, want it to say the value could not be masked", vs[0].Message)
	}
	if strings.Contains(unmaskable.Error(), tok) {
		t.Error("the error carries part of the token")
	}
	var rej *redact.Rejection
	if !errors.As(unmaskable, &rej) || !errors.Is(unmaskable, redact.ErrSecretDetected) {
		t.Errorf("the rejection is not in the chain: %v", unmaskable)
	}

	// An ordinary mask-mode rejection keeps the "--redact=mask" advice, from a
	// real scan rather than a hand-built rejection.
	_, _, realErr := sc.Text(context.Background(), "ignored", "key="+tok+"\n", redact.ModeReject)
	plain := scanErr("title", realErr)
	if pv := errs.ViolationsOf(plain); len(pv) != 1 || !strings.Contains(pv[0].Message, "--redact=mask") {
		t.Errorf("plain rejection = %+v, want the masked-resend advice", errs.ViolationsOf(plain))
	}
	if pv := errs.ViolationsOf(plain); len(pv) == 1 && pv[0].Field != "title" {
		t.Errorf("plain rejection field = %q, want the title", pv[0].Field)
	}

	// Too large to scan names the cap in bytes, from a real over-cap scan.
	_, _, bigErr := small.Text(context.Background(), "ignored", strings.Repeat("a", 2048), redact.ModeMask)
	big := scanErr("spans[0].args", bigErr)
	if bv := errs.ViolationsOf(big); len(bv) != 1 || bv[0].Reason != errs.ReasonTooLargeToScan ||
		bv[0].Field != "spans[0].args" || bv[0].Limit != int64(1024) || bv[0].Unit != errs.UnitBytes {
		t.Fatalf("too-large violation = %+v", errs.ViolationsOf(big))
	}
	if errs.CodeOf(big) != errs.CodeValidation {
		t.Errorf("code = %s, want validation_failed", errs.CodeOf(big))
	}

	// A failed scan stays internal and names no violation.
	failed := scanErr("prompt", fmt.Errorf("boom: %w", redact.ErrScanFailed))
	if errs.ViolationsOf(failed) != nil || errs.CodeOf(failed) != errs.CodeInternal {
		t.Errorf("a failed scan became %v (%s), want internal", failed, errs.CodeOf(failed))
	}
}
