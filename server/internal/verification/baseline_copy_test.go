package verification

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokencount"
)

// 沿用同族基线：来源的分词样本、计量容差、协议形态复制给目标；得分与速度区间不复制；目标设为当前基线、等拟合。
func TestBaselineCopy(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	src := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	dst1 := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	dst2 := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	a := &API{S: s}
	staff := ids.New()
	post := func(body any) (int, []byte) {
		w := serve(t, "POST /b", a.baselinesPost, "POST", "/b", body, asStaff(staff))
		return w.Code, w.Body.Bytes()
	}
	// 来源还没有基线
	if c, _ := post(map[string]any{"type": "baseline_copy", "from_model_code": src.model, "model_codes": []string{dst1.model}}); c != 400 {
		t.Fatalf("no source baseline: %d", c)
	}
	samples := map[string]any{"mt-1": map[string]int{"in": 68}, "tk-rare-1": map[string]int{"in": 45}}
	if c, b := post(map[string]any{"type": "baseline", "model_code": src.model, "version": "relay-1", "tokenizer_samples": samples,
		"meter_coef":     map[string]any{"tolerance_in_ppm": 50000},
		"answer_profile": map[string]any{"score_min_ppm": 600000, "object": "chat.completion"},
		"perf_range":     map[string]any{"tps_max": 300}}); c != 201 {
		t.Fatalf("create %d %s", c, b)
	}
	for _, bad := range []map[string]any{
		{"type": "baseline_copy", "from_model_code": src.model},
		{"type": "baseline_copy", "from_model_code": src.model, "model_codes": []string{src.model}},
		{"type": "baseline_copy", "from_model_code": src.model, "model_codes": []string{"no-such-model"}},
		{"type": "baseline_copy", "from_model_code": src.model, "model_codes": []string{dst1.model}, "version": "x"},
	} {
		if c, b := post(bad); c != 400 {
			t.Fatalf("%v → %d %s", bad, c, b)
		}
	}
	c, b := post(map[string]any{"type": "baseline_copy", "from_model_code": src.model, "model_codes": []string{dst1.model, dst2.model, dst1.model}})
	if c != 201 {
		t.Fatalf("copy %d %s", c, b)
	}
	var out struct {
		Version string         `json:"version"`
		Items   []BaselineView `json:"items"`
	}
	_ = json.Unmarshal(b, &out)
	want := "family-" + src.model + "-" + time.Now().UTC().Format("20060102")
	if out.Version != want || len(out.Items) != 2 {
		t.Fatalf("copy result %s", b)
	}
	for _, it := range out.Items {
		if !it.Active || it.TokenizerSampleRefs != 2 || it.AnswerProfile.ScoreMinPPM != nil || it.AnswerProfile.ObjectType != "chat.completion" ||
			it.PerfRange.TPSMax != nil || it.MeterCoef.TolInPPM == nil || it.Counter.Fit == nil || it.Counter.Fit.Status != tokencount.FitPending {
			t.Fatalf("copied view %+v", it)
		}
	}
	for _, m := range []string{dst1.model, dst2.model} {
		var bv string
		_ = pool.QueryRow(ctx, `SELECT baseline_version FROM models_catalog WHERE model_code = $1`, m).Scan(&bv)
		if bv != want {
			t.Fatalf("%s baseline_version %q", m, bv)
		}
	}
	// 同一天再沿用一次：冲突，且整批回滚
	if c, b := post(map[string]any{"type": "baseline_copy", "from_model_code": src.model, "model_codes": []string{dst1.model}}); c != 409 || !strings.Contains(string(b), dst1.model) {
		t.Fatalf("repeat %d %s", c, b)
	}
	var audits int64
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'verification.baseline_copy'`).Scan(&audits)
	if audits != 2 {
		t.Fatalf("audits %d", audits)
	}
}
