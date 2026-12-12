package accountverify

import (
	"context"
	"testing"
)

func TestFakeAndCheck(t *testing.T) {
	ctx := context.Background()
	for no, want := range map[string]Outcome{"6222000011112222": OutcomeMatched, "6222000011110000": OutcomeMismatched,
		"6222000011114444": OutcomeBounced, "6222000011115555": OutcomeUnavailable} {
		if got := Check(ctx, Fake{}, Query{Kind: KindPersonal, AccountNo: no}); got.Outcome != want || got.Provider != "fake" {
			t.Fatalf("%s: %+v want %d", no, got, want)
		}
	}
	if got := Check(ctx, nil, Query{AccountNo: "6222000011112222"}); got.Outcome != OutcomeUnavailable || got.Provider != "unconfigured" {
		t.Fatalf("nil verifier must be unavailable: %+v", got)
	}
	if got := Check(ctx, Unconfigured{}, Query{AccountNo: "6222000011112222"}); got.Outcome != OutcomeUnavailable {
		t.Fatalf("unconfigured %+v", got)
	}
}
