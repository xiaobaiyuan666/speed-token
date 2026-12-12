package gateway

import (
	"encoding/json"
	"testing"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokencount"
)

// 网关按模型「当前启用」基线的计数系数计数，并按拟合结果逐请求标记该侧计数是否校准（request_meters.in_uncalibrated / out_uncalibrated）。
func TestMeterCalibrationFlags(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-cal", "ok")
	// 启用的基线：只拟合了 word 与截距（英文段落样本），标点在样本里已有约 12%
	ok := tokencount.Coef{Word: 1.01, Base: -3, Fit: &tokencount.Fit{Status: tokencount.FitOK, Fitted: []string{"base", "word"},
		Unfitted: []string{"cjk", "other", "digit", "symbol", "usymbol"}, ShareLimitPPM: 100_000, Covered: map[string]int64{"symbol": 117_000}}}
	// 更晚登记、没启用的基线：拟合误差超容差。网关不能读它
	bad := tokencount.Coef{Fit: &tokencount.Fit{Status: tokencount.FitDegraded}}
	okb, _ := json.Marshal(ok)
	badb, _ := json.Marshal(bad)
	w.exec(`INSERT INTO verification_baselines (id, model_code, version, meter_coef, collected_at) VALUES ($1, 'm-cal', 'v-ok', $2, now() - interval '1 day')`, ids.New(), okb)
	w.exec(`INSERT INTO verification_baselines (id, model_code, version, meter_coef, collected_at) VALUES ($1, 'm-cal', 'v-later', $2, now())`, ids.New(), badb)
	w.exec(`UPDATE models_catalog SET baseline_version = 'v-ok' WHERE model_code = 'm-cal'`)
	w.g.snaps.Invalidate()
	_, secret, _ := w.buyerKey(rich, keySpec{})
	send := func(content string) map[string]any {
		t.Helper()
		r := w.do("POST", "/v1/chat/completions", map[string]any{"model": "m-cal", "messages": []map[string]any{{"role": "user", "content": content}}}, bearer(secret))
		if r.Status != 200 {
			t.Fatalf("status %d %s", r.Status, r.Body)
		}
		ms := w.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 {
			t.Fatalf("meters %d", len(ms))
		}
		return ms[0]
	}
	// （审查修复）：字符估算即使拟合 ok（升级前的结论）也只记录，两侧都标没校准
	en := send("Please summarize the following meeting notes in three short bullet points, focusing on decisions and owners.")
	if en["in_uncalibrated"] != true || en["out_uncalibrated"] != true {
		t.Fatalf("estimate counter must be record-only: %+v", en)
	}
	// 改为启用 degraded 的那份：两侧都只记录
	w.exec(`UPDATE models_catalog SET baseline_version = 'v-later' WHERE model_code = 'm-cal'`)
	w.g.snaps.Invalidate()
	en = send("Please summarize the following meeting notes in three short bullet points, focusing on decisions and owners.")
	if en["in_uncalibrated"] != true || en["out_uncalibrated"] != true {
		t.Fatalf("degraded fit: %+v", en)
	}
	// 新登记、等拟合的基线（还没有 tokenizer 键）：拟合完成前也只记录（审查发现：以前 pending 按旧口径照常判）
	pend, _ := json.Marshal(tokencount.Coef{Fit: &tokencount.Fit{Status: tokencount.FitPending}})
	w.exec(`INSERT INTO verification_baselines (id, model_code, version, meter_coef, collected_at) VALUES ($1, 'm-cal', 'v-pending', $2, now())`, ids.New(), pend)
	w.exec(`UPDATE models_catalog SET baseline_version = 'v-pending' WHERE model_code = 'm-cal'`)
	w.g.snaps.Invalidate()
	if p := send("Please summarize the notes."); p["in_uncalibrated"] != true || p["out_uncalibrated"] != true {
		t.Fatalf("pending fit: %+v", p)
	}
	// 选中真实分词器的基线：两侧都判（流式在流结束时按已转发内容判定）
	tkc, _ := json.Marshal(tokencount.Coef{Fit: &tokencount.Fit{Status: tokencount.FitOK}, Tokenizer: &tokencount.TokenizerFit{Name: "o200k_base", PerMessage: 4, Base: 3}})
	w.exec(`INSERT INTO verification_baselines (id, model_code, version, meter_coef, collected_at) VALUES ($1, 'm-cal', 'v-tk', $2, now())`, ids.New(), tkc)
	w.exec(`UPDATE models_catalog SET baseline_version = 'v-tk' WHERE model_code = 'm-cal'`)
	w.g.snaps.Invalidate()
	zh := send("请把下面的会议纪要整理成三条要点，重点写清楚决定和负责人。")
	if zh["in_uncalibrated"] != false || zh["out_uncalibrated"] != false {
		t.Fatalf("tokenizer counter: %+v", zh)
	}
	r := w.do("POST", "/v1/chat/completions", map[string]any{"model": "m-cal", "stream": true,
		"messages": []map[string]any{{"role": "user", "content": "Say something short."}}}, bearer(secret))
	if ms := w.meters(r.Header.Get("X-ST-Request-Id")); r.Status != 200 || len(ms) != 1 || ms[0]["in_uncalibrated"] != false || ms[0]["out_uncalibrated"] != false {
		t.Fatalf("stream flags: %d %+v", r.Status, ms)
	}
}

// 完全没有基线的模型（meter_coef 为空，按默认系数字符估算）两侧都只记录，不再按旧口径判罚。
// 上游虚报 3 倍也只落 in_uncalibrated / out_uncalibrated，入账时 meter_state = 无法校验（billing CrossCheckCal）。
func TestMeterNoBaselineRecordOnly(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-nobase", "ok")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	for _, stream := range []bool{false, true} {
		r := w.do("POST", "/v1/chat/completions", map[string]any{"model": "m-nobase", "stream": stream,
			"messages": []map[string]any{{"role": "user", "content": "Please summarize the notes in three bullet points."}}}, bearer(secret))
		if r.Status != 200 {
			t.Fatalf("stream=%v status %d %s", stream, r.Status, r.Body)
		}
		ms := w.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["in_uncalibrated"] != true || ms[0]["out_uncalibrated"] != true {
			t.Fatalf("stream=%v no-baseline model must be record-only: %+v", stream, ms)
		}
	}
}
