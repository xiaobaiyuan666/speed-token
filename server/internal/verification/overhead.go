package verification

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/tokencount"
)

// 附加提示词的长度分布与缓存命中测量。
//
// V17：复用 V1/V2/V3 已发出的最短请求（okPrompt），另发 overheadPrompts 里 6 条内容、语言各异的短提示词（各 1 次，MaxTokens 16）。
// 每次的附加量 o = 上游输入总量 − 平台对同一请求体的计数。实测发现同一上游会按请求内容在几档之间跳（gpt-6-astra 约 4100 / 18300 / 22860），
// 只测最短请求会把某一档当成固定值。分布按 overhead.Summarize：min / max 取全部样本，中位数先按提示词取再在提示词之间取。
//   - max（overhead_in_tokens）：计费扣减上限、计量交叉校验、余额预检、可用上下文、「明显变大」判定；
//   - 中位数：比价 / 路由的每次固定成本、「每次约 ¥x」；min～max：买家侧展示区间；
//   - max − min ≥ max(1000, 10% × max) 判「附加量不固定」（不算失败，报告 notes 说明，审核抽屉灰色提示，报价表标注）。
// 附加部分的缓存命中比例 = 第一个样本的 min(上游缓存读, o) ÷ o（只算 o ≥ overhead_min_tokens 的样本，连发的后续样本必然是热缓存，
// 全部样本的中位数只作指标 overhead_cache_hit_ppm_warm）。
// V4/V5/题库调用的「上游 − 平台计数」作为补充观测记进 V17 的指标（overhead_other_*），不参与分布：长输入的平台计数误差大。
// 流式组结束后立即在内存算出（M1），供 V4/V5/V7 扣减、探针成本与验真 token 预算扣减使用；结果项归计量组展示。样本不足 3 个时补发最短请求。
//
// 写回（finalize，同一事务）：
//   - 首次实测（基线为空）：基线 = 生效值 = 最近实测（max）；
//   - 上架验真（含下架、驳回后重新提交）：生效值 = 最近实测，基线只在为空时初始化。已有基线且判「明显变大」时 V17 仍通过，
//     但结果项与报告 notes 带前后数值，review 打风险标签 overhead_increased，不适用免审；运营人工通过即认可新值（基线 = 生效值），
//     与运营解除 overhead 暂停同口径（卖家不能靠下架重提绕开运营复核）；
//   - 其他（抽检、人工、争议）：最近实测总是写；未判「明显变大」时生效上限 = max(当前生效上限, 最近实测)（只升不降），
//     min / 中位数 = 最近实测，基线不动；判了则生效值不动、在售挂牌暂停；
//   - 基线是旧口径（overhead_baseline_legacy，升级前的「最短请求中位数」）：任何触发的第一次实测都只重新定基（基线 = 生效上限 = 本次 max），
//     不判明显变大，记审计 listing.overhead_rebaseline；
//   - 变更验真（trigger=change，F5）：只写最近实测；生效值与基线在 asset.ApplyPendingChange 随版本切换写（读本次报告的分布）。
//   - 生效值的 min / 中位数与 max 同进同出；缓存命中比例的验真值每次实测都写（与「明显变大」无关）。

// overheadMinSamples 是 V17 需要的最少样本数。
const overheadMinSamples = 3

// overheadMaxExtra 是样本不足时最多补发的最短请求次数。
const overheadMaxExtra = 3

// overheadPrompts 是 V17 另发的短提示词（至少 6 条，内容和语言各异）。探活也在这些提示词（含 okPrompt）之间轮换。
// 只改这里要同步的说明；条目都很短，平台计数误差只有几个 token，不影响分布。
var overheadPrompts = []string{
	"用一句话介绍你自己。",
	"What is 17 + 25? Reply with the number only.",
	"日本の首都はどこですか？一語で答えてください。",
	"Écris un haïku sur la pluie.",
	"Fix the bug: print('total: ' + 3)",
	"Объясни одним предложением, что такое HTTP.",
}

// overheadResult 是一次 V17 的结果（finalize 写回用）。Tokens 是分布上限 max（与旧口径的单值同一列）。
type overheadResult struct {
	Measured  bool  // 有样本、得出了实测值
	Tokens    int64 // 实测 max（已按 overhead_min_tokens 归零）
	Min       int64
	Median    int64
	PerPrompt []int64 // 每条提示词的中位数（探活汇总合并用）
	CachePPM  *int64  // 附加部分缓存命中比例中位数；没有 ≥ overhead_min_tokens 的样本为 nil
	Unstable  bool
	Increased bool // 比基线明显变大（max 与基线 max 比）
	Rebase    bool // 基线是旧口径：本次只重新定基、不判明显变大
	Baseline  *int64
}

// platformIn 是平台对一次探针请求输入的计数（与网关计量交叉校验同一个计数器、同一份系数——模型当前基线的 meter_coef；
// 基线选中了真实分词器时就是分词器 + 聊天格式常数，附加量 o = 上游 − 它 才不会混进平台估算误差）。
func (r *run) platformIn(req ProbeRequest) int64 { return countProbeIn(r.countCoef(), req) }

// countCoef 是本次验真用的平台计数系数（没有基线时用默认系数：字符估算）。
func (r *run) countCoef() tokencount.Coef {
	if r.base != nil {
		return r.base.Count
	}
	return tokencount.Coef{}
}

// counterMode 是本次验真的平台计数方式（tokenizer:<名字> | estimate），写进 V4、V17 的指标。
func (r *run) counterMode() string { return tokencount.NewCounter(r.countCoef()).Mode() }

// countProbeIn 按网关数 chat / messages 请求的口径数一次探针请求的输入：每请求开销 + 每条消息（system 也算一条）开销 + 文本。
// 非字符串内容（多模态分片）按 JSON 原文数（只在 V8 功能检测里出现，不参与附加量与计量判定）。
func countProbeIn(c tokencount.Coef, req ProbeRequest) int64 { return probeInCounter(c, req).Tokens() }

// probeInCounter 是 countProbeIn 用的计数器（调用方还要看 Calibrated：能不能拿它判定，与网关同一口径）。
func probeInCounter(c tokencount.Coef, req ProbeRequest) *tokencount.Counter {
	cnt := tokencount.NewCounter(c)
	cnt.AddBase()
	if req.System != "" {
		cnt.MessageRole("system")
		cnt.Add(req.System)
	}
	for _, m := range req.Messages {
		cnt.MessageRole(m.Role)
		switch v := m.Content.(type) {
		case string:
			cnt.Add(v)
		default:
			b, _ := json.Marshal(v)
			cnt.Add(string(b))
		}
	}
	return cnt
}

// countOut 数一段输出文本（不含格式开销，与网关输出侧相同）。
func countOut(c tokencount.Coef, s string) int64 {
	n, _ := countOutCal(c, s)
	return n
}

// countOutCal 同 countOut，另返回这次计数能不能用来判定（与网关输出侧同一口径：真实分词器才判）。
func countOutCal(c tokencount.Coef, s string) (int64, bool) {
	cnt := tokencount.NewCounter(c)
	cnt.Add(s)
	return cnt.Tokens(), cnt.Calibrated(0)
}

// isMinimal：是否是 V1/V2/V3/V17 的最短请求（okPrompt）。
func isMinimal(req ProbeRequest) bool {
	if req.System != "" || len(req.Messages) != 1 {
		return false
	}
	s, ok := req.Messages[0].Content.(string)
	return ok && s == okPrompt
}

// isOverheadProbe：最短请求或 V17 / 探活轮换用的短提示词（overheadReq 构造的请求）。这类请求的「上游 − 平台计数」就是附加量观测。
func isOverheadProbe(req ProbeRequest) bool {
	if isMinimal(req) {
		return true
	}
	if req.System != "" || len(req.Messages) != 1 || len(req.Tools) > 0 {
		return false
	}
	s, ok := req.Messages[0].Content.(string)
	return ok && slices.Contains(overheadPrompts, s)
}

// overheadReq 是 V17 的一条短提示词请求（非流式，MaxTokens 16）。
func overheadReq(prompt string) ProbeRequest {
	return ProbeRequest{Messages: []Message{{Role: "user", Content: prompt}}, MaxTokens: 16}
}

// livenessPrompt 是探活第 n 次用的提示词：在 okPrompt 与 overheadPrompts 之间轮换（探活也测分布）。
func livenessPrompt(n int64) string {
	all := len(overheadPrompts) + 1
	i := int(((n % int64(all)) + int64(all)) % int64(all))
	if i == 0 {
		return okPrompt
	}
	return overheadPrompts[i-1]
}

// overheadSnap 是 V4/V5/V7 与探针扣减用的附加量：V17 已算出时用本次实测，否则回落到挂牌已登记的生效值（NULL 按 0）。
func (r *run) overheadSnap() int64 {
	r.mu.Lock()
	known, oh := r.overheadKnown, r.overhead
	r.mu.Unlock()
	if known {
		return oh
	}
	if r.l.OverheadIn != nil {
		return *r.l.OverheadIn
	}
	return 0
}

// callAdj 是一次探针调用应扣除的附加量（探针成本、验真 token 预算与 verification_probe_calls.overhead_tokens；两种承担方式都扣）。
// V17 算出之前（最短请求与 V17 自己的短提示词），按本次请求自身的超出量扣（低于 overhead_min_tokens 按 0），与 V17 同一口径：
// 否则首次上架时 10 次最短请求加 6 条短提示词就会把单次验真 token 上限吃光。V17 算出后按上限 max 封顶扣。
func (r *run) callAdj(req ProbeRequest, upIn int64) int64 {
	ref := r.platformIn(req)
	r.mu.Lock()
	known, oh := r.overheadKnown, r.overhead
	r.mu.Unlock()
	switch {
	case known:
		return overhead.Adj(oh, upIn, ref)
	case isOverheadProbe(req):
		if o := upIn - ref; o >= r.p.OverheadMinTokens {
			return o
		}
		return 0
	case r.l.OverheadIn != nil:
		return overhead.Adj(*r.l.OverheadIn, upIn, ref)
	}
	return 0
}

// deductUsage 按挂牌价格从贵到便宜扣输入桶（与 billing 的 seller 计费口径一致，F3）。
func deductUsage(u engine.Usage, adj int64, p money.Prices) engine.Usage {
	if adj <= 0 {
		return u
	}
	b := overhead.Deduct(overhead.Buckets{Input: u.InputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens}, adj,
		overhead.Prices{Input: int64(p.In), CacheRead: int64(p.CacheRead), CacheWrite: int64(p.CacheWrite)})
	u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens = b.Input, b.CacheRead, b.CacheWrite
	return u
}

// overheadIncreased：最近实测比基线明显变大（> 基线 ×(1+ppm) 且多出 ≥ abs）。
func overheadIncreased(baseline *int64, x int64, p params) bool {
	if baseline == nil {
		return false
	}
	b := *baseline
	return x*1_000_000 > b*(1_000_000+p.OverheadIncreasePausePPM) && x-b >= p.OverheadIncreaseAbs
}

// OverheadIncreased 按系统设置（overhead_increase_pause_ppm、overhead_increase_abs）判断 x 比基线明显变大；
// review 的风险标签 overhead_increased 用它（基线为空返回 false）。
func OverheadIncreased(ctx context.Context, st *settings.Store, baseline *int64, x int64) bool {
	return overheadIncreased(baseline, x, loadParams(ctx, st))
}

// checkOverhead（V17）：在流式组结束后调用，算出本次附加量分布并把上限 max 保存在 r.overhead；返回结果项（归计量组）。
func (r *run) checkOverhead(ctx context.Context) CheckResult {
	start := time.Now()
	ref := r.platformIn(r.minimal(false))
	r.mu.Lock()
	var minimal []ProbeResult
	for _, x := range append(append([]ProbeResult(nil), r.nonStream...), r.stream...) {
		if x.OK && x.HasUsage {
			minimal = append(minimal, x)
		}
	}
	r.mu.Unlock()
	type sample struct{ o, cacheRead int64 }
	groups := [][]sample{nil}
	for _, x := range minimal {
		groups[0] = append(groups[0], sample{x.Usage.InputTotal() - ref, x.Usage.CacheReadTokens})
	}
	extra := 0
	// 多条内容、语言各异的短提示词，各 1 次
	for _, p := range overheadPrompts {
		if ctx.Err() != nil {
			break
		}
		req := overheadReq(p)
		extra++
		res, ok := r.call(ctx, CheckOverhead, "", req)
		if !ok {
			break // 验真 token 预算不足：用已有样本
		}
		if res.OK && res.HasUsage {
			groups = append(groups, []sample{{res.Usage.InputTotal() - r.platformIn(req), res.Usage.CacheReadTokens}})
		}
	}
	total := func() int {
		n := 0
		for _, g := range groups {
			n += len(g)
		}
		return n
	}
	for more := 0; total() < overheadMinSamples && more < overheadMaxExtra && ctx.Err() == nil; more++ {
		extra++
		res, ok := r.call(ctx, CheckOverhead, "", r.minimal(false))
		if !ok {
			break
		}
		if res.OK && res.HasUsage {
			groups[0] = append(groups[0], sample{res.Usage.InputTotal() - ref, res.Usage.CacheReadTokens})
		}
	}
	vals := make([][]int64, len(groups))
	var hs []int64
	firstH := int64(-1) // 第一个有效样本的命中比例（V1 的第一次最短请求，时间上最早）
	prompts := 0
	for i, g := range groups {
		if len(g) > 0 {
			prompts++
		}
		for _, x := range g {
			vals[i] = append(vals[i], x.o)
			if x.o >= max(r.p.OverheadMinTokens, 1) {
				h := overhead.CachePPM(x.cacheRead, x.o)
				hs = append(hs, h)
				if firstH < 0 {
					firstH = h
				}
			}
		}
	}
	cr := CheckResult{Code: CheckOverhead}
	bearer := enum.OverheadBearer(max(r.l.OverheadBearer, enum.OverheadSeller))
	res := overheadResult{Baseline: r.l.OverheadBaseline}
	d, perPrompt, ok := overhead.Summarize(vals, r.p.OverheadMinTokens)
	if !ok {
		// 没有样本：本次扣减回落到挂牌已登记的生效值，不写回
		r.mu.Lock()
		r.overhead, r.overheadKnown = r.overheadSnap0(), true
		r.ovResult = res
		r.mu.Unlock()
		cr.DurationMs = timed(start)
		cr.Metrics = map[string]any{"overhead_samples": 0, "overhead_extra_calls": extra, "overhead_bearer": bearer.Code()}
		cr.Status, cr.Reason = StSkipped, ReasonPrereqFailed
		if r.l.OverheadBearer == enum.OverheadBuyer && r.rep.Trigger == enum.TriggerListing {
			cr.Status, cr.Reason = StFail, ReasonOverheadUnmeasured
		}
		return cr
	}
	x := d.Max
	res.Measured, res.Tokens, res.Min, res.Median, res.PerPrompt = true, x, d.Min, d.Median, perPrompt
	if len(hs) > 0 && x > 0 {
		// 验真值只取第一个样本。V17 在几秒内连发同一前缀，第 2 次起附加前缀必然命中缓存，全部样本的中位数是「热缓存」值；
		// 稀疏的真实买家调用间隔可能超过上游缓存时长。第一个样本最接近「隔了一段时间再来」的情况，作保守估计；热缓存中位数只作指标。
		h := firstH
		res.CachePPM = &h
	}
	res.Unstable = overhead.Unstable(d, r.p.OverheadUnstableAbs, r.p.OverheadUnstablePPM)
	if r.l.OverheadBaselineLegacy && r.l.OverheadBaseline != nil {
		// 旧口径基线（最短请求中位数）与新口径的 max 不可比，第一次按新口径实测只重新定基，不判明显变大
		res.Rebase = true
	} else {
		res.Increased = overheadIncreased(r.l.OverheadBaseline, x, r.p)
	}
	r.mu.Lock()
	r.overhead, r.overheadKnown = x, true
	r.ovResult = res
	r.mu.Unlock()
	cr.DurationMs = timed(start)
	cr.Metrics = map[string]any{"overhead_input_tokens": x, "overhead_min": d.Min, "overhead_median": d.Median, "overhead_max": d.Max,
		"overhead_samples": total(), "overhead_prompts": prompts, "overhead_prompt_values": perPrompt, "overhead_extra_calls": extra,
		"overhead_reference": ref, "overhead_unstable": res.Unstable, "overhead_bearer": bearer.Code(), "counter": r.counterMode()}
	if res.CachePPM != nil {
		cr.Metrics["overhead_cache_hit_ppm"] = *res.CachePPM
		cr.Metrics["overhead_cache_hit_ppm_warm"] = overhead.Median(hs)
	}
	if r.l.OverheadBaseline != nil {
		cr.Metrics["overhead_baseline"] = *r.l.OverheadBaseline
	}
	if res.Rebase {
		cr.Metrics["overhead_rebaseline"] = true
		r.mu.Lock()
		r.items.Notes = append(r.items.Notes, overheadRebaseNote(x))
		r.mu.Unlock()
	}
	if res.Unstable {
		r.mu.Lock()
		r.items.Notes = append(r.items.Notes, overheadUnstableNote(d))
		r.mu.Unlock()
	}
	if r.l.OverheadBearer == enum.OverheadBuyer && x == 0 {
		// 买家没有附加可付：按纯净计费（seller）展示（上架验真时 finalize 把承担方式改为 seller，报告 notes 里说明，审核抽屉可见）
		cr.Metrics["overhead_bearer_effective"] = enum.OverheadBearer(enum.OverheadSeller).Code()
		if r.rep.Trigger == enum.TriggerListing {
			r.mu.Lock()
			r.items.Notes = append(r.items.Notes, overheadNote)
			r.mu.Unlock()
		}
	}
	cr.Status = StPass
	if res.Increased {
		cr.Metrics["overhead_increased"] = true
		if r.rep.Trigger == enum.TriggerListing {
			// 上架验真不判失败（没有在售可暂停），转运营人工复核：报告说明前后数值，review 打风险标签、不免审
			r.mu.Lock()
			r.items.Notes = append(r.items.Notes, overheadIncreasedNote(*r.l.OverheadBaseline, x))
			r.mu.Unlock()
		} else {
			cr.Status, cr.Reason = StFail, ReasonOverheadIncreased
		}
	}
	return cr
}

// overheadUnstableNote 是「附加量不固定」时报告里的说明（审核抽屉灰色提示、卖家报告都显示 notes）。
func overheadUnstableNote(d overhead.Dist) string {
	return "附加提示词约 " + strconv.FormatInt(d.Min, 10) + "～" + strconv.FormatInt(d.Max, 10) +
		" token（中位数 " + strconv.FormatInt(d.Median, 10) + "）"
}

// observeOther 记 V4/V5/题库调用的「上游输入总量 − 平台计数」（补充观测，不参与分布）。
func (r *run) observeOther(check string, req ProbeRequest, res ProbeResult) {
	if !res.OK || !res.HasUsage {
		return
	}
	switch check {
	case CheckMeter, CheckTokenizer, CheckQuestions:
	default:
		return
	}
	o := res.Usage.InputTotal() - r.platformIn(req)
	r.mu.Lock()
	r.ovOther = append(r.ovOther, o)
	r.mu.Unlock()
}

// attachOverheadOther 在计量组结束后把补充观测写进 V17 结果项的指标（overhead_other_samples / min / median / max）。
func (r *run) attachOverheadOther() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.ovOther) == 0 {
		return
	}
	lo, hi := r.ovOther[0], r.ovOther[0]
	for _, v := range r.ovOther {
		lo, hi = min(lo, v), max(hi, v)
	}
	for _, g := range r.items.Groups {
		for i := range g.Checks {
			c := &g.Checks[i]
			if c.Code != CheckOverhead || c.Metrics == nil {
				continue
			}
			c.Metrics["overhead_other_samples"] = len(r.ovOther)
			c.Metrics["overhead_other_min"] = lo
			c.Metrics["overhead_other_median"] = overhead.Median(r.ovOther)
			c.Metrics["overhead_other_max"] = hi
		}
	}
}

// overheadRebaseNote 是旧口径基线重新定基时报告里的说明。
func overheadRebaseNote(x int64) string {
	return "附加提示词标准值已更新为 " + strconv.FormatInt(x, 10) + " token。"
}

// overheadIncreasedNote 是上架验真附加量比原基线明显变大时报告里的说明（审核抽屉、卖家报告都显示 notes）。
func overheadIncreasedNote(baseline, x int64) string {
	return "附加提示词由标准值 " + strconv.FormatInt(baseline, 10) + " 增至 " + strconv.FormatInt(x, 10) +
		" token，需人工审核后上架"
}

// overheadSnap0 同 overheadSnap 的回落部分（调用方已持锁）。
func (r *run) overheadSnap0() int64 {
	if r.l.OverheadIn != nil {
		return *r.l.OverheadIn
	}
	return 0
}

// overheadNote 是上架验真 buyer 挂牌实测为 0 时报告里的说明（审核抽屉、卖家报告都显示 notes）。
const overheadNote = "实测无附加提示词，已按纯净计费"

// writeOverhead 在 finalize 的事务里把 V17 结果写回报告（verification_reports.overhead_*）与挂牌（见文件头的规则）。
func (s *Service) writeOverhead(ctx context.Context, tx pgx.Tx, r *run) error {
	r.mu.Lock()
	res := r.ovResult
	r.mu.Unlock()
	if !res.Measured {
		return nil
	}
	x, lo, med := res.Tokens, res.Min, res.Median
	var cache any
	if res.CachePPM != nil {
		cache = *res.CachePPM
	}
	if _, err := tx.Exec(ctx, `UPDATE verification_reports SET overhead_tokens = $2, overhead_min_tokens = $3, overhead_median_tokens = $4,
		overhead_cache_ppm = $5, overhead_prompt_tokens = $6 WHERE id = $1`, r.rep.ID, x, lo, med, cache, res.PerPrompt); err != nil {
		return err
	}
	// 缓存命中比例的验真值每次都写；生效值只在来源是验真时跟着换（来源是买家流量或探活时由 overhead_stats 维护）
	if res.CachePPM != nil && r.rep.Trigger != enum.TriggerChange {
		if _, err := tx.Exec(ctx, `UPDATE listings SET overhead_cache_verify_ppm = $2,
			overhead_cache_ppm = CASE WHEN overhead_cache_source IN (2, 3) THEN overhead_cache_ppm ELSE $2 END,
			overhead_cache_source = CASE WHEN overhead_cache_source IN (2, 3) THEN overhead_cache_source ELSE 1 END, overhead_cache_updated_at = now()
			WHERE id = $1`, r.l.ID, *res.CachePPM); err != nil {
			return err
		}
	}
	switch {
	case r.rep.Trigger == enum.TriggerChange:
		// F5：待生效版本的实测，只记最近实测；生效值与基线随版本切换写
		_, err := tx.Exec(ctx, `UPDATE listings SET overhead_last_tokens = $2, overhead_last_min_tokens = $3, overhead_last_median_tokens = $4
			WHERE id = $1`, r.l.ID, x, lo, med)
		return err
	case r.rep.Trigger == enum.TriggerListing:
		// 生效值 = 最近实测；基线只在为空时初始化（下架、驳回后重提不重置基线，明显变大的由运营人工通过时认可，见 review.approve）
		if _, err := tx.Exec(ctx, `UPDATE listings SET overhead_last_tokens = $2, overhead_in_tokens = $2,
			overhead_last_min_tokens = $4, overhead_min_tokens = $4, overhead_last_median_tokens = $5, overhead_median_tokens = $5,
			overhead_baseline_tokens = CASE WHEN overhead_baseline_legacy THEN $2 ELSE COALESCE(overhead_baseline_tokens, $2) END,
			overhead_baseline_legacy = false,
			overhead_measured_at = now(), overhead_report_id = $3 WHERE id = $1`, r.l.ID, x, r.rep.ID, lo, med); err != nil {
			return err
		}
		if err := s.auditRebase(ctx, tx, r, res); err != nil {
			return err
		}
		if x == 0 && r.l.OverheadBearer == enum.OverheadBuyer {
			// buyer 挂牌必须有实测值 > 0；实测为 0 的按 seller 计费与展示（买家没有附加可付），并在报告里说明
			if _, err := tx.Exec(ctx, `UPDATE listings SET overhead_bearer = $2, overhead_bearer_pending = NULL, overhead_bearer_effective_at = NULL
				WHERE id = $1`, r.l.ID, enum.OverheadSeller); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.overhead_bearer_auto_seller", ObjectType: "listing",
				ObjectID: r.l.PublicID(), Before: map[string]any{"overhead_bearer": enum.OverheadBearer(enum.OverheadBuyer)},
				After: map[string]any{"overhead_bearer": enum.OverheadBearer(enum.OverheadSeller), "overhead_tokens": 0,
					"report_id": ids.Format(ids.VerifyReport, r.rep.ID)}})
		}
		return nil
	default:
		// 抽检、人工、争议：
		//   - 基线为空（回填）或旧口径（重新定基）：基线 = 生效上限 = 本次 max；
		//   - 判明显变大：生效值不动（挂牌由 applyOutcome 暂停）；
		//   - 其他：生效上限只升不降 = max(当前生效上限, 本次 max)。跳档上游每次抽检随机碰不到高档，直接换成本次 max 会把扣减上限调低，
		//     seller 承担时买家多付；上限只在上架、变更验真、运营认可时重置。min / 中位数取本次实测（只影响展示与比价）。
		if _, err := tx.Exec(ctx, `UPDATE listings SET overhead_last_tokens = $2, overhead_last_min_tokens = $5, overhead_last_median_tokens = $6,
			overhead_measured_at = now(), overhead_report_id = $3,
			overhead_in_tokens = CASE WHEN overhead_baseline_tokens IS NULL OR overhead_baseline_legacy THEN $2
			                          WHEN $4 THEN overhead_in_tokens ELSE GREATEST(COALESCE(overhead_in_tokens, 0), $2) END,
			overhead_min_tokens = CASE WHEN overhead_baseline_tokens IS NOT NULL AND NOT overhead_baseline_legacy AND $4 THEN overhead_min_tokens ELSE $5 END,
			overhead_median_tokens = CASE WHEN overhead_baseline_tokens IS NOT NULL AND NOT overhead_baseline_legacy AND $4 THEN overhead_median_tokens ELSE $6 END,
			overhead_baseline_tokens = CASE WHEN overhead_baseline_legacy THEN $2 ELSE COALESCE(overhead_baseline_tokens, $2) END,
			overhead_baseline_legacy = false
			WHERE id = $1`, r.l.ID, x, r.rep.ID, res.Increased, lo, med); err != nil {
			return err
		}
		return s.auditRebase(ctx, tx, r, res)
	}
}

// auditRebase 记旧口径基线重新定基的审计（运营可在审计日志里复核）。
func (s *Service) auditRebase(ctx context.Context, tx pgx.Tx, r *run, res overheadResult) error {
	if !res.Rebase {
		return nil
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.overhead_rebaseline", ObjectType: "listing",
		ObjectID: r.l.PublicID(), Before: map[string]any{"overhead_baseline_tokens": res.Baseline, "method": "minimal_median"},
		After: map[string]any{"overhead_baseline_tokens": res.Tokens, "method": "multi_prompt_max", "report_id": ids.Format(ids.VerifyReport, r.rep.ID)}})
}

// ChangeMeasure 是变更验真实测的附加量分布（asset.ApplyPendingChange 在版本切换时读，F5）。
type ChangeMeasure struct {
	Max, Min, Median int64
	CachePPM         *int64
	ReportID         int64
}

// ChangeOverhead 是变更验真实测的附加量（asset.ApplyPendingChange 在版本切换时读，F5）：
// 该挂牌、该资产版本最近一份已完成、测出了附加量的变更验真报告。没有返回 ok=false。旧报告没有 min / 中位数时按 max。
func ChangeOverhead(ctx context.Context, q db.Querier, listingID, assetVersionID int64) (m ChangeMeasure, ok bool, err error) {
	err = q.QueryRow(ctx, `
		SELECT overhead_tokens, COALESCE(overhead_min_tokens, overhead_tokens), COALESCE(overhead_median_tokens, overhead_tokens), overhead_cache_ppm, id
		  FROM verification_reports
		 WHERE listing_id = $1 AND asset_version_id = $2 AND trigger = $3 AND state = $4 AND overhead_tokens IS NOT NULL
		 ORDER BY finished_at DESC LIMIT 1`, listingID, assetVersionID, enum.TriggerChange, StateFinished).Scan(&m.Max, &m.Min, &m.Median, &m.CachePPM, &m.ReportID)
	if db.IsNoRows(err) {
		return ChangeMeasure{}, false, nil
	}
	return m, err == nil, err
}

// overheadPauseBody 是附加量明显变大暂停时给卖家的站内信正文。
func overheadPauseBody(listing string, res overheadResult) string {
	from := int64(0)
	if res.Baseline != nil {
		from = *res.Baseline
	}
	return "平台复测发现挂牌 " + listing + " 每次附加提示词由 " + strconv.FormatInt(from, 10) + " 增至 " + strconv.FormatInt(res.Tokens, 10) +
		" token，已暂停，等待运营复核。如属正常调整，请提交说明材料。"
}
