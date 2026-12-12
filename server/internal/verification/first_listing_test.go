package verification

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

// 首个上架采集：模型没有基线时上架验真采集全部分词题的计数（扣附加提示词）、登记候选（不设为当前、不参与比对）、
// 判灰区转人工；人工通过时 ActivateFirstListingBaseline 启用为模型基线。
func TestFirstListingCollect(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	pr := &fakeProber{prices: f.prices, overhead: 300}
	s, _ := newTestService(t, pool, pr)
	id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	if err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r, err := getReport(ctx, pool, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateFinished || r.Verdict == nil || *r.Verdict != enum.VerdictGray || derefStr(r.ErrorCode) != ReasonFirstListing {
		t.Fatalf("state %v verdict %v code %v groups %+v", r.State, r.Verdict, r.ErrorCode, r.Items.Groups)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingPendingReview {
		t.Fatalf("listing status %d", st)
	}
	v, err := FirstListingCandidate(ctx, pool, f.model, f.listingID)
	if err != nil || !strings.HasPrefix(v, FirstListingPrefix) {
		t.Fatalf("candidate %q %v", v, err)
	}
	var tk []byte
	if err := pool.QueryRow(ctx, `SELECT tokenizer_samples FROM verification_baselines WHERE model_code = $1 AND version = $2`, f.model, v).Scan(&tk); err != nil {
		t.Fatal(err)
	}
	samples := map[string]SampleCount{}
	_ = json.Unmarshal(tk, &samples)
	if len(samples) < firstListingMinSamples {
		t.Fatalf("samples %s", tk)
	}
	// 扣掉了附加提示词：样本小于探针记录的上游原始输入
	var rawMin int64
	if err := pool.QueryRow(ctx, `SELECT min(in_tokens + cache_read_tokens + cache_write_tokens) FROM verification_probe_calls WHERE report_id = $1 AND check_code = $2`,
		id, CheckTokenizer).Scan(&rawMin); err != nil {
		t.Fatal(err)
	}
	sMin := int64(-1)
	for _, sc := range samples {
		if sMin < 0 || sc.In < sMin {
			sMin = sc.In
		}
	}
	var ovMin int64
	if err := pool.QueryRow(ctx, `SELECT overhead_min_tokens FROM verification_reports WHERE id = $1`, id).Scan(&ovMin); err != nil || ovMin <= 0 {
		t.Fatalf("V17 min %d %v", ovMin, err)
	}
	// 按 V17 最小值扣（字符估算口径，接近注入的 300）：样本 = 原始 − V17 最小值
	if sMin != rawMin-ovMin || ovMin < 250 || ovMin > 330 {
		t.Fatalf("min sample %d, raw min %d, V17 min %d (%s)", sMin, rawMin, ovMin, tk)
	}
	// 候选在设为当前之前不参与比对
	if b, err := LoadBaseline(ctx, pool, f.model); err != nil || b != nil {
		t.Fatalf("candidate must not be loaded: %+v %v", b, err)
	}
	if has, _ := ModelHasBaseline(ctx, pool, f.model); has {
		t.Fatal("model must have no baseline yet")
	}
	// 人工通过 → 启用
	got, err := ActivateFirstListingBaseline(ctx, pool, f.model, f.listingID)
	if err != nil || got != v {
		t.Fatalf("activate %q %v", got, err)
	}
	if b, err := LoadBaseline(ctx, pool, f.model); err != nil || b == nil || b.Version != v {
		t.Fatalf("after activate %+v %v", b, err)
	}
	// 已有基线：再调不动
	if got, err := ActivateFirstListingBaseline(ctx, pool, f.model, f.listingID); err != nil || got != "" {
		t.Fatalf("second activate %q %v", got, err)
	}
	var audits int64
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action IN ('verification.baseline_first_listing', 'verification.baseline_first_listing_activate')`).Scan(&audits)
	if audits != 2 {
		t.Fatalf("audits %d", audits)
	}
}

// 已有基线的模型照常比对，不进采集模式。
func TestFirstListingNotWhenBaseline(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices})
	id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	if err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r, _ := getReport(ctx, pool, id)
	if r.Verdict == nil || *r.Verdict != enum.VerdictPass {
		t.Fatalf("verdict %v %+v", r.Verdict, r.Items.Groups)
	}
	if v, _ := FirstListingCandidate(ctx, pool, f.model, f.listingID); v != "" {
		t.Fatalf("no candidate expected, got %s", v)
	}
}
