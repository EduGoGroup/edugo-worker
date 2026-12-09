package flow_test

import (
	"context"
	"errors"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

func TestOutcome_ZeroIsInvalid(t *testing.T) {
	var zero flow.Outcome
	valid := []flow.Outcome{
		flow.Passed,
		flow.Retryable,
		flow.Fatal,
		flow.Degraded,
		flow.Waiting,
	}
	seen := make(map[flow.Outcome]bool, len(valid))
	for _, o := range valid {
		if o == zero {
			t.Fatalf("valid outcome %v must not equal zero value", o)
		}
		if seen[o] {
			t.Fatalf("duplicate outcome value %v", o)
		}
		seen[o] = true
	}

	var zeroRes flow.Result[int]
	if zeroRes.Outcome != zero {
		t.Fatalf("zero Result.Outcome = %v, want 0", zeroRes.Outcome)
	}
}

func TestResultConstructors(t *testing.T) {
	boom := errors.New("boom")

	p := flow.Pass("ok")
	if p.Outcome != flow.Passed || p.Value != "ok" || p.Cause != "" || p.Reason != "" || p.Err != nil {
		t.Fatalf("Pass mismatch: %+v", p)
	}

	r := flow.Retry[string](flow.CauseTime, boom)
	if r.Outcome != flow.Retryable || r.Cause != flow.CauseTime || !errors.Is(r.Err, boom) || r.Reason != "" {
		t.Fatalf("Retry mismatch: %+v", r)
	}

	f := flow.Fail[string](flow.CauseData, boom)
	if f.Outcome != flow.Fatal || f.Cause != flow.CauseData || !errors.Is(f.Err, boom) || f.Reason != "" {
		t.Fatalf("Fail mismatch: %+v", f)
	}

	d := flow.Degrade(flow.Reason("partial_text"), "half")
	if d.Outcome != flow.Degraded || d.Reason != "partial_text" || d.Value != "half" || d.Cause != "" {
		t.Fatalf("Degrade mismatch: %+v", d)
	}

	w := flow.Await[string](flow.Reason("needs_teacher"))
	if w.Outcome != flow.Waiting || w.Reason != "needs_teacher" || w.Cause != "" {
		t.Fatalf("Await mismatch: %+v", w)
	}
}

func TestFromError(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")

	pass := flow.FromError(ctx, nil, 42, nil)
	if pass.Outcome != flow.Passed || pass.Value != 42 {
		t.Fatalf("nil err: got %+v, want Passed(42)", pass)
	}

	unk := flow.FromError(ctx, nil, 0, boom)
	if unk.Outcome != flow.Retryable || unk.Cause != flow.CauseUnknown || !errors.Is(unk.Err, boom) {
		t.Fatalf("nil translator: got %+v, want Retryable(unknown)", unk)
	}

	dataTr := funcTranslator(func(context.Context, error) flow.Cause { return flow.CauseData })
	fatal := flow.FromError(ctx, dataTr, 0, boom)
	if fatal.Outcome != flow.Fatal || fatal.Cause != flow.CauseData || !errors.Is(fatal.Err, boom) {
		t.Fatalf("data cause: got %+v, want Fatal(data)", fatal)
	}

	svcTr := funcTranslator(func(context.Context, error) flow.Cause { return flow.CauseService })
	svc := flow.FromError(ctx, svcTr, 0, boom)
	if svc.Outcome != flow.Retryable || svc.Cause != flow.CauseService || !errors.Is(svc.Err, boom) {
		t.Fatalf("service cause: got %+v, want Retryable(service)", svc)
	}
}
