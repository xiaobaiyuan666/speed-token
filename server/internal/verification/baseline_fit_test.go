package verification

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokencount"
)

// 内置题里的每个分词样本、计量样本都能按 ref 找到原文（基线拟合要用）。
func TestBuiltinSampleTextsResolvable(t *testing.T) {
	for _, kind := range []int16{enum.QuestionTokenizer, enum.QuestionMeter} {
		for _, q := range builtin[kind] {
			if texts, ok := sampleTexts(nil, q.Ref); !ok || texts[len(texts)-1] != q.Prompt {
				t.Errorf("%s not resolvable", q.Ref)
			}
		}
	}
	// 每类内容至少两条校准样本（中日文、代码、其他文字、数字、特殊符号）
	need := map[string]int{tokencount.CompCJK: 0, tokencount.CompOther: 0, tokencount.CompDigit: 0, tokencount.CompUSymbol: 0, tokencount.CompSymbol: 0}
	for _, q := range builtin[enum.QuestionTokenizer] {
		c := tokencount.CountMessages(tokencount.Coef{}, q.Prompt)
		contrib := c.Contrib()
		tot := float64(c.Tokens())
		for i, name := range tokencount.Comps {
			if _, ok := need[name]; ok && contrib[i]/tot >= 0.15 {
				need[name]++
			}
		}
	}
	for k, n := range need {
		if n < 2 {
			t.Errorf("component %s has only %d calibration samples", k, n)
		}
	}
}

func TestFitBaselineCoefKeepsOtherKeys(t *testing.T) {
	old := []byte(`{"tolerance_in_ppm": 80000, "tool_base": 140, "per_tool": 30, "cjk": 9, "fit": {"status": "pending"}}`)
	samples := map[string]SampleCount{"no-such-ref": {In: 10}}
	for _, q := range builtin[enum.QuestionMeter] {
		c := tokencount.CountMessages(tokencount.Coef{}, q.Prompt)
		samples[q.Ref] = SampleCount{In: c.Tokens()}
	}
	raw, err := fitBaselineCoef(old, samples, nil, tokencount.FitOptions{}, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	if string(m["tolerance_in_ppm"]) != "80000" || string(m["tool_base"]) != "140" || string(m["per_tool"]) != "30" {
		t.Fatalf("non-counter keys lost: %s", raw)
	}
	if _, ok := m["cjk"]; ok {
		t.Fatalf("stale cjk kept although cjk was not fitted: %s", raw)
	}
	var c tokencount.Coef
	_ = json.Unmarshal(raw, &c)
	// 样本是按字符估算造的：字符估算自己拟合进容差（estimate_status = ok），但没有真实分词器合格 → 整体 degraded，不判罚
	if c.Fit == nil || c.Fit.Status != tokencount.FitDegraded || c.Fit.EstimateStatus != tokencount.FitOK || c.Fit.Counter != "estimate" ||
		c.Fit.FittedAt == nil || len(c.Fit.MissingRefs) != 1 || c.Fit.MissingRefs[0] != "no-such-ref" ||
		!c.Fit.Has(tokencount.CompWord) || c.Fit.TolerancePPM != 50_000 {
		t.Fatalf("fit %s", raw)
	}
	if c.Tokenizer == nil || c.Tokenizer.Active() || len(c.Tokenizer.Candidates) != 3 || c.Tokenizer.Samples != 5 {
		t.Fatalf("tokenizer %s", raw)
	}
	if tokencount.CountMessages(c, "hello world").Calibrated(0) {
		t.Fatal("estimate fallback must be record-only")
	}
	var mc MeterCoef
	_ = json.Unmarshal(raw, &mc)
	if mc.TolInPPM == nil || *mc.TolInPPM != 80000 {
		t.Fatal("meter coef decode")
	}
}

// 登记基线 → 等拟合 → probe 任务拟合 → 列表能看到系数与误差；重新拟合把它改回等拟合；网关快照读模型当前启用的基线。
func TestBaselineFitJobAndRefit(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	a := &API{S: s}
	staff := ids.New()
	post := func(body any) []byte {
		w := serve(t, "POST /b", a.baselinesPost, "POST", "/b", body, asStaff(staff))
		if w.Code >= 300 {
			t.Fatalf("post %v: %d %s", body, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	// 真实样本：gpt-6-luna 的 relay-provisional 基线
	luna := map[string]any{"mt-1": map[string]int{"in": 68}, "mt-2": map[string]int{"in": 116}, "mt-3": map[string]int{"in": 145}, "mt-4": map[string]int{"in": 88},
		"mt-5": map[string]int{"in": 141}, "tk-rare-1": map[string]int{"in": 45}, "tk-multi-1": map[string]int{"in": 23}, "tk-digits-1": map[string]int{"in": 25}}
	var v BaselineView
	_ = json.Unmarshal(post(map[string]any{"type": "baseline", "model_code": f.model, "version": "relay-1", "tokenizer_samples": luna,
		"meter_coef": map[string]any{"tolerance_in_ppm": 50000}}), &v)
	if v.Counter.Fit == nil || v.Counter.Fit.Status != tokencount.FitPending {
		t.Fatalf("new baseline should wait for fit: %+v", v.Counter)
	}
	// 另一份（不启用）更晚登记：网关仍读启用的那份
	post(map[string]any{"type": "baseline", "model_code": f.model, "version": "later-inactive", "activate": false,
		"tokenizer_samples": map[string]any{"mt-1": map[string]int{"in": 500}}})
	if n, err := s.FitBaselines(ctx); err != nil || n != 2 {
		t.Fatalf("fit %d %v", n, err)
	}
	if n, _ := s.FitBaselines(ctx); n != 0 {
		t.Fatal("already fitted baselines must not be refitted")
	}
	gw := serve(t, "GET /b", a.baselinesGet, "GET", "/b?model_code="+f.model, nil, asStaff(staff))
	var bl httpx.List[BaselineView]
	if err := json.Unmarshal(gw.Body.Bytes(), &bl); err != nil {
		t.Fatal(err)
	}
	var act, inact *BaselineView
	for i := range bl.Items {
		if bl.Items[i].Version == "relay-1" {
			act = &bl.Items[i]
		} else {
			inact = &bl.Items[i]
		}
	}
	if act == nil || act.Counter.Fit == nil || act.Counter.Fit.Status != tokencount.FitOK || act.Counter.Word == nil || act.Counter.CJK != nil ||
		len(act.Counter.Fit.Residuals) != 8 || act.MeterCoef.TolInPPM == nil || strings.Contains(gw.Body.String(), "committee") {
		t.Fatalf("active baseline view %s", gw.Body)
	}
	if inact == nil || inact.Counter.Fit == nil || inact.Counter.Fit.Status != tokencount.FitInsufficient {
		t.Fatalf("inactive baseline %+v", inact)
	}
	// 网关快照（与 gateway/snapshot.go 同一条排序）读启用的那份
	var status string
	if err := pool.QueryRow(ctx, `SELECT b.meter_coef->'fit'->>'status' FROM verification_baselines b JOIN models_catalog m ON m.model_code = b.model_code
		WHERE b.model_code = $1 ORDER BY (b.version = m.baseline_version) DESC NULLS LAST, b.collected_at DESC, b.id DESC LIMIT 1`, f.model).Scan(&status); err != nil || status != tokencount.FitOK {
		t.Fatalf("snapshot baseline status %q %v", status, err)
	}
	// 重新拟合
	_ = json.Unmarshal(post(map[string]any{"type": "baseline_refit", "model_code": f.model, "version": "relay-1"}), &v)
	if v.Counter.Fit == nil || v.Counter.Fit.Status != tokencount.FitPending || v.MeterCoef.TolInPPM == nil {
		t.Fatalf("refit view %+v", v)
	}
	if n, err := s.FitBaselines(ctx); err != nil || n != 1 {
		t.Fatalf("refit %d %v", n, err)
	}
	if w := serve(t, "POST /b", a.baselinesPost, "POST", "/b", map[string]any{"type": "baseline_refit", "model_code": f.model, "version": "nope"}, asStaff(staff)); w.Code != 404 {
		t.Fatalf("refit unknown %d", w.Code)
	}
	if w := serve(t, "POST /b", a.baselinesPost, "POST", "/b", map[string]any{"type": "baseline_refit", "model_code": f.model}, asStaff(staff)); w.Code != 400 {
		t.Fatalf("refit without version %d", w.Code)
	}
	var audits int64
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'verification.baseline_refit'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("audit %d", audits)
	}
}

// 单条基线出错不卡住整批（审查）：最早那条 tokenizer_samples 格式坏，记 fit = error 后继续拟合后面的；出错的按没有拟合信息处理。
func TestBaselineFitErrorDoesNotBlockBatch(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	if _, err := pool.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef, collected_at)
		VALUES ($1, $2, 'broken', '[1,2]', '{"cjk":0.9,"fit":{"status":"pending"}}', now() - interval '1 day'),
		       ($3, $2, 'good', '{"mt-1":{"in":68},"mt-2":{"in":116},"mt-3":{"in":145},"mt-4":{"in":88},"mt-5":{"in":141}}', '{"fit":{"status":"pending"}}', now())`,
		ids.New(), f.model, ids.New()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FitBaselines(ctx); err != nil || n != 2 {
		t.Fatalf("fit %d %v", n, err)
	}
	var bad, good, cjk string
	_ = pool.QueryRow(ctx, `SELECT meter_coef->'fit'->>'status', meter_coef->>'cjk' FROM verification_baselines WHERE model_code = $1 AND version = 'broken'`, f.model).Scan(&bad, &cjk)
	_ = pool.QueryRow(ctx, `SELECT meter_coef->'fit'->>'status' FROM verification_baselines WHERE model_code = $1 AND version = 'good'`, f.model).Scan(&good)
	if bad != tokencount.FitError || cjk != "0.9" || good == tokencount.FitPending || good == "" {
		t.Fatalf("bad=%q cjk=%q good=%q", bad, cjk, good)
	}
	if n, _ := s.FitBaselines(ctx); n != 0 {
		t.Fatal("errored baseline must not be retried automatically")
	}
	c := tokencount.NewCounter(tokencount.Coef{Fit: &tokencount.Fit{Status: tokencount.FitError}})
	c.Add("中文")
	if c.Calibrated(0) {
		t.Fatal("error fit without tokenizer must be record-only (D28)")
	}
}

// 迁移重拟合出错（审查发现）：原来 degraded、只记录的旧基线，重拟合出错后原 fit 保留（加 refit_error），
// 写一个没选中的 tokenizer 块退出自动重拟合；按它计数仍只记录，不会改拿字符估算判卖家虚报。
func TestPreD28RefitErrorKeepsFit(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	if _, err := pool.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef, collected_at)
		VALUES ($1, $2, 'old', '[1,2]', '{"word":1.05,"fit":{"status":"degraded","err_ppm":624354}}', now())`, ids.New(), f.model); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FitBaselines(ctx); err != nil || n != 1 {
		t.Fatalf("fit %d %v", n, err)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT meter_coef FROM verification_baselines WHERE model_code = $1 AND version = 'old'`, f.model).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var mc tokencount.Coef
	if err := json.Unmarshal(raw, &mc); err != nil {
		t.Fatal(err)
	}
	if mc.Fit == nil || mc.Fit.Status != tokencount.FitDegraded || mc.Fit.ErrPPM != 624354 || mc.Fit.RefitError == "" ||
		mc.Tokenizer == nil || mc.Tokenizer.Active() || mc.Word != 1.05 {
		t.Fatalf("meter_coef %s", raw)
	}
	if n, _ := s.FitBaselines(ctx); n != 0 {
		t.Fatal("refit error must not be retried every tick")
	}
	c := tokencount.NewCounter(mc)
	c.AddBase()
	c.Message()
	c.Add("中文 english")
	if c.Calibrated(0) {
		t.Fatal("degraded model must stay record-only after a refit error")
	}
	// 管理端点重新拟合（pendingFit）后照常拟合；样本仍坏 → error，同样只记录
	nm, _ := pendingFit(raw)
	if _, err := pool.Exec(ctx, `UPDATE verification_baselines SET meter_coef = $2 WHERE model_code = $1`, f.model, nm); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.FitBaselines(ctx); n != 1 {
		t.Fatal("manual refit runs")
	}
}

// 部署前拟合过的基线（有结论、没有 tokenizer 键）自动重拟合一次，不经过 pending；拟合出错的不重试。
func TestPreD28BaselinesRefitAutomatically(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{})
	tk, _ := json.Marshal(func() map[string]SampleCount {
		m := map[string]SampleCount{}
		for k, v := range retestDeepSeek {
			m[k] = SampleCount{In: v}
		}
		return m
	}())
	if _, err := pool.Exec(ctx, `INSERT INTO verification_baselines (id, model_code, version, tokenizer_samples, meter_coef, collected_at)
		VALUES ($1, $2, 'old', $3, '{"word":1.05,"fit":{"status":"degraded","err_ppm":624354}}', now()),
		       ($4, $2, 'err', $3, '{"fit":{"status":"error","note":"x"}}', now())`, ids.New(), f.model, tk, ids.New()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FitBaselines(ctx); err != nil || n != 1 {
		t.Fatalf("fit %d %v", n, err)
	}
	var name, status, errSt string
	_ = pool.QueryRow(ctx, `SELECT meter_coef->'tokenizer'->>'name', meter_coef->'fit'->>'status' FROM verification_baselines WHERE model_code = $1 AND version = 'old'`, f.model).Scan(&name, &status)
	_ = pool.QueryRow(ctx, `SELECT meter_coef->'fit'->>'status' FROM verification_baselines WHERE model_code = $1 AND version = 'err'`, f.model).Scan(&errSt)
	if name != "deepseek_v3" || status != tokencount.FitOK || errSt != tokencount.FitError {
		t.Fatalf("name=%q status=%q err=%q", name, status, errSt)
	}
	if n, _ := s.FitBaselines(ctx); n != 0 {
		t.Fatal("refit only once")
	}
}
