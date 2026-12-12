package review

import (
	"reflect"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/verification"
)

// 上架审核只把例外转人工。
func TestDecideRoute(t *testing.T) {
	pass := func(tags []string, f facts) AutoRoute {
		return decideRoute(judgeIn{Verdict: enum.VerdictPass, Tags: tags, Facts: f})
	}
	// 只有低价：系统上架并进低价观察期；新卖家照样先上架（上架后 100% 抽查）
	r := pass([]string{TagLowPrice, TagFirstListing, TagIndividual, TagSameHost}, facts{NewSeller: true})
	if !r.Approved || !r.LowWatch || !r.NewSeller || r.Outcome != OutcomeApproved {
		t.Fatalf("plain low price must auto-approve with watch: %+v", r)
	}
	// 平台自营：低于市场一半也放行（观察期），不算新卖家
	r = pass([]string{TagBelowMarket}, facts{PlatformSelf: true, NewSeller: true})
	if !r.Approved || !r.LowWatch || r.NewSeller {
		t.Fatalf("platform self below market: %+v", r)
	}
	// 附加量变大：卖家承担且稳定 → 放行；否则转人工
	if r = pass([]string{TagOverheadIncreased}, facts{OverheadAuto: true}); !r.Approved {
		t.Fatalf("overhead auto accept: %+v", r)
	}
	for _, c := range []struct {
		name string
		in   judgeIn
		want []string
	}{
		{"impersonation", judgeIn{Verdict: enum.VerdictPass, Tags: []string{TagImpersonation}}, []string{RouteImpersonation}},
		{"violation tag", judgeIn{Verdict: enum.VerdictPass, Tags: []string{TagViolationHistory}}, []string{RouteViolation}},
		{"violation seller", judgeIn{Verdict: enum.VerdictPass, Facts: facts{Violations: 1}}, []string{RouteViolation}},
		{"below market third party", judgeIn{Verdict: enum.VerdictPass, Tags: []string{TagBelowMarket, TagLowPrice}}, []string{RouteBelowMarket}},
		{"host paused", judgeIn{Verdict: enum.VerdictPass, Facts: facts{HostPaused: true}}, []string{RouteHostPaused}},
		{"overhead buyer", judgeIn{Verdict: enum.VerdictPass, Tags: []string{TagOverheadIncreased}}, []string{RouteOverhead}},
		{"platform self identity gray", judgeIn{Verdict: enum.VerdictGray, Gray: true, Reason: verification.ReasonIdentity, Tags: []string{TagGray},
			Facts: facts{PlatformSelf: true}}, []string{RouteIdentityGray}},
		{"first listing no tokenizer", judgeIn{Verdict: enum.VerdictGray, Gray: true, Reason: verification.ReasonFirstListing,
			First: verification.FirstListingAuto{Version: "v", FitStatus: "degraded"}}, []string{RouteFirstListing}},
		{"first listing no candidate", judgeIn{Verdict: enum.VerdictGray, Gray: true, Reason: verification.ReasonFirstListing}, []string{RouteFirstListing}},
		{"first listing fit pending", judgeIn{Verdict: enum.VerdictGray, Gray: true, Reason: verification.ReasonFirstListing,
			First: verification.FirstListingAuto{Version: "v", Pending: true}}, []string{RouteFirstListingFit}},
		// 兜底：验真结论不是通过（也不是灰区）→ 转人工
		{"verdict fail", judgeIn{Verdict: enum.VerdictFail}, []string{RouteVerdict}},
		// 多个例外同时出现：都记上（待办按原因分项显示）
		{"impersonation + host paused", judgeIn{Verdict: enum.VerdictPass, Tags: []string{TagImpersonation}, Facts: facts{HostPaused: true}},
			[]string{RouteImpersonation, RouteHostPaused}},
		// 首个上架采集可自动启用，但另有仿冒例外：仍转人工
		{"first listing ok but impersonation", judgeIn{Verdict: enum.VerdictGray, Gray: true, Reason: verification.ReasonFirstListing,
			Tags: []string{TagImpersonation}, First: verification.FirstListingAuto{Version: "v", OK: true}}, []string{RouteImpersonation}},
		// 附加量由卖家承担且稳定、但卖家有违规记录：附加量放行、违规仍转人工
		{"overhead auto but violation", judgeIn{Verdict: enum.VerdictPass, Tags: []string{TagOverheadIncreased}, Facts: facts{OverheadAuto: true, Violations: 1}},
			[]string{RouteViolation}},
	} {
		r := decideRoute(c.in)
		if r.Approved || r.Outcome != OutcomeManual || !reflect.DeepEqual(r.Reasons, c.want) {
			t.Fatalf("%s: %+v want %v", c.name, r, c.want)
		}
	}
	// 首个上架采集：候选对得上分词器（或官方直连）→ 放行
	r = decideRoute(judgeIn{Verdict: enum.VerdictGray, Gray: true, Reason: verification.ReasonFirstListing,
		First: verification.FirstListingAuto{Version: "v", OK: true, FitStatus: "ok", Tokenizer: "o200k_base"}})
	if !r.Approved {
		t.Fatalf("first listing ok: %+v", r)
	}
}
