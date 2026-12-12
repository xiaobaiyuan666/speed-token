package verification

import (
	"context"
	"encoding/json"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokencount"
	"speedtoken/server/internal/platform/tokenizer"
)

// 验真测附加量（V17）、V4 的平台参照、探活观测与网关用同一个计数器、同一份系数。
// 基线选中真实分词器时，V17 的「上游 − 平台计数」就是真实附加量：Retest 里 luna 最短请求上报 4393，官方 14，附加 4379。
func TestPlatformInUsesBaselineTokenizer(t *testing.T) {
	c := retestFit(t, retestLuna)
	r := &run{p: defaultParams(), l: &listingCtx{}, base: &Baseline{Count: c}}
	if got := r.platformIn(r.minimal(false)); got != 14 {
		t.Fatalf("okPrompt platform count %d, want 14 (o200k 7 + template 7)", got)
	}
	if o := int64(4393) - r.platformIn(r.minimal(false)); o != 4379 {
		t.Fatalf("overhead %d", o)
	}
	if r.counterMode() != "tokenizer:"+tokenizer.O200kBase {
		t.Fatal(r.counterMode())
	}
	// system 也算一条消息
	two := countProbeIn(c, ProbeRequest{System: "You are helpful.", Messages: []Message{{Role: "user", Content: "hi"}}})
	tk, _ := tokenizer.Get(tokenizer.O200kBase)
	a, _ := tk.Count("You are helpful.")
	b, _ := tk.Count("hi")
	if two != int64(a+b)+2*4+3 {
		t.Fatalf("two messages %d", two)
	}
	// 输出不含格式开销
	if countOut(c, "Hello world") != 2 {
		t.Fatal("output count")
	}
	// 没有基线：默认系数（字符估算），与网关没有基线时相同
	r0 := &run{p: defaultParams(), l: &listingCtx{}}
	if r0.counterMode() != "estimate" || r0.platformIn(r0.minimal(false)) != tokencount.CountMessages(tokencount.Coef{}, okPrompt).Tokens() {
		t.Fatal("no baseline")
	}
}

// V4 与网关同一口径（审查发现）：平台参照（基线缺这道题）与输出计数只有真实分词器数的才判；
// 字符估算（基线有拟合信息但没选中分词器，或完全没有拟合信息）只记录。上游报 3 倍：选中分词器 → usage_inflated；没选中 → V4 不判。
func TestV4JudgesOnlyWithTokenizer(t *testing.T) {
	for _, tc := range []struct {
		name, coef string
		fail       bool
	}{
		{"estimate", `{"fit":{"status":"degraded"},"tokenizer":{"name":"","candidates":[]}}`, false},
		{"no-fit", `{}`, false}, // 基线没有任何拟合信息（默认系数字符估算）也只记录
		{"tokenizer", `{"fit":{"status":"ok"},"tokenizer":{"name":"o200k_base","per_message":4,"base":3,"candidates":[]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := dbtest.New(t)
			ctx := context.Background()
			f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
			// 基线只有分词样本题，没有计量样本题：V4 输入侧用平台参照
			tk := map[string]SampleCount{}
			for _, q := range builtin[enum.QuestionTokenizer] {
				tk[q.Ref] = SampleCount{In: countProbeIn(tokencount.Coef{}, ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}})}
			}
			b, _ := json.Marshal(tk)
			mustExec(t, pool, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef) VALUES ($1, $2, 'b1', $3, $4)`,
				ids.New(), f.model, b, tc.coef)
			s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, inflate: true})
			if _, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID); err != nil {
				t.Fatal(err)
			}
			runAll(t, s)
			r := latestReport(t, pool, f.listingID)
			v4 := checkOf(r, CheckMeter)
			if v4 == nil {
				t.Fatalf("no V4: %+v", r.Items.Groups[GroupMetering])
			}
			failed := v4.Status == StFail && v4.Reason == ReasonUsageInflated
			if failed != tc.fail {
				t.Fatalf("V4 %s/%s metrics %v", v4.Status, v4.Reason, v4.Metrics)
			}
			if !tc.fail && (num(v4.Metrics["in_judged_samples"]) != 0 || num(v4.Metrics["out_judged_samples"]) != 0) {
				t.Fatalf("estimate must not be judged: %v", v4.Metrics)
			}
		})
	}
}
