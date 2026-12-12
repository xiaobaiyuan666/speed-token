package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 使用 API Key 鉴权的只读查询接口。
//
//	GET /v1/credits                 余额（现金、赠送、可用）与这把 Key 的额度（总额度、周期额度：上限、已用、剩余、重置时间）、自定义限速
//	GET /v1/usage?start=&end=       这把 Key 在 [start, end]（北京时间自然日，含两端，最多 31 天，默认近 7 天）的合计与按模型分项
//	GET /v1/generation?id=          这把 Key 的单次请求明细：id 可以是平台请求 ID（X-ST-Request-Id、含 .1 .2 的尝试 ID）或买家自带的 X-Request-Id
//
// 规则：
//   - 鉴权与推理接口同一套（哈希、IP 白名单、停用、过期、账号停用、拦截名单）；不受 Key 的模型范围限制。
//     退款结算中暂停调用的 Key 仍可查询（只读、不花钱）。
//   - 不计量、不计费、不写 request_meters；单 Key 轻量限速 keyInfoRPM 次 / 分钟，超出 429（Retry-After）。
//   - 只返回本 Key 的数据：用量与明细一律按 api_key_id 过滤，别的 Key（即使同一账号）的请求查不到。
//   -：Key 属于项目时，/v1/credits 另给项目的周期预算（上限、已用、剩余、重置时间，与网关判断、项目页同口径），
//     /v1/usage 另给 project；带 scope=project 时返回整个项目（项目里所有 Key，按 usage_records.project_id）在区间内的合计与按模型分项。
//   - 已用的口径与网关周期额度判断、Key 管理页一致（keyquota.UsedBetween：已入账的 buyer_cost）。刚结束的请求入账有几秒延迟，
//     明细查询在入账前从网关计量记录返回 status = pending、费用为 null。

const (
	keyInfoRPM     = 60
	usageMaxDays   = 31
	usageDefDays   = 7
	generationIDLn = 160
)

var (
	errKeyInfoRate   = newErr(httpx.CodeRateLimitExceeded, "查询接口请求过于频繁（每把 Key 每分钟 60 次），请稍后重试")
	errGenerationID  = newErr(httpx.CodeInvalidRequest, "缺少 id 参数：传平台请求 ID（响应头 X-ST-Request-Id）或你自带的 X-Request-Id")
	errGenerationNil = &apiErr{Status: http.StatusNotFound, Code: httpx.CodeNotFound, Message: "未找到该请求：只能查本 API Key 发起的请求"}
)

// keyInfoAuth 是查询接口的鉴权与限速；返回 nil 时已写出错误。
func (g *Gateway) keyInfoAuth(w http.ResponseWriter, r *http.Request) *caller {
	reqID := httpx.RequestID(r.Context())
	c, e, who := g.authKey(r.Context(), extractKey(r, false))
	if e != nil {
		if e == errRefundSettling && who != nil {
			c = who // 退款结算中只暂停调用，查询照常
		} else {
			countRejected(e)
			writeErr(w, styleOpenAI, e, reqID)
			return nil
		}
	}
	if !g.rateOK(r.Context(), "keyinfo:"+ids.Encode(c.KeyID), keyInfoRPM) {
		countRejected(errKeyInfoRate)
		g.retryAfterHeader(w)
		writeErr(w, styleOpenAI, errKeyInfoRate, reqID)
		return nil
	}
	g.touchKey(c.KeyID)
	return c
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// QuotaView 是一种额度的现状（微元）；Limit 为 nil 表示不限，此时 Remaining 也为 nil。
type QuotaView struct {
	Period    string     `json:"period,omitempty"` // 周期额度：day / week / month
	Limit     *int64     `json:"limit_micros"`
	Used      int64      `json:"used_micros"`
	Remaining *int64     `json:"remaining_micros"`
	StartAt   *time.Time `json:"start_at,omitempty"` // 周期额度：本周期起点（北京时间）
	ResetAt   *time.Time `json:"reset_at,omitempty"` // 周期额度：下次重置时间（北京时间）
}

func remaining(limit *int64, used int64) *int64 {
	if limit == nil {
		return nil
	}
	v := max(*limit-used, 0)
	return &v
}

// GET /v1/credits
func (g *Gateway) getCredits(w http.ResponseWriter, r *http.Request) {
	c := g.keyInfoAuth(w, r)
	if c == nil {
		return
	}
	ctx, reqID := r.Context(), httpx.RequestID(r.Context())
	var name string
	if err := g.db.QueryRow(ctx, `SELECT name FROM api_keys WHERE id = $1`, c.KeyID).Scan(&name); err != nil {
		g.log.Error("gateway: credits key read failed", "err", err)
		writeErr(w, styleOpenAI, errUnavailable, reqID)
		return
	}
	life := QuotaView{Limit: c.QuotaLimit, Used: c.QuotaUsed, Remaining: remaining(c.QuotaLimit, c.QuotaUsed)}
	var period *QuotaView
	if c.QuotaPeriod != keyquota.PeriodNone {
		now := g.now()
		start, end := keyquota.PeriodBounds(c.QuotaPeriod, now)
		used, err := keyquota.UsedBetween(ctx, g.db, c.KeyID, start, now) // 查询接口不走缓存：与 Key 管理页同一时刻同一个数
		if err != nil {
			g.log.Error("gateway: credits period usage failed", "err", err)
			writeErr(w, styleOpenAI, errUnavailable, reqID)
			return
		}
		s, e := start.In(clock.Shanghai), end.In(clock.Shanghai)
		period = &QuotaView{Period: keyquota.PeriodCode(c.QuotaPeriod), Limit: c.PeriodLimit, Used: used,
			Remaining: remaining(c.PeriodLimit, used), StartAt: &s, ResetAt: &e}
	}
	var project map[string]any // 所属项目与项目预算
	if c.Project != nil {
		var budget *QuotaView
		if c.Project.Period != keyquota.PeriodNone {
			now := g.now()
			start, end := keyquota.PeriodBounds(c.Project.Period, now)
			used, err := keyquota.ProjectUsedBetween(ctx, g.db, c.Project.ID, start, now)
			if err != nil {
				g.log.Error("gateway: credits project usage failed", "err", err)
				writeErr(w, styleOpenAI, errUnavailable, reqID)
				return
			}
			s, e := start.In(clock.Shanghai), end.In(clock.Shanghai)
			budget = &QuotaView{Period: keyquota.PeriodCode(c.Project.Period), Limit: c.Project.Limit, Used: used,
				Remaining: remaining(c.Project.Limit, used), StartAt: &s, ResetAt: &e}
		}
		project = map[string]any{"id": ids.Format(ids.Project, c.Project.ID), "name": c.Project.Name, "budget": budget,
			"official_only": c.Project.OfficialOnly, "self_only": c.Project.SelfOnly, "model_scope": c.Project.ModelScope}
	}
	avail := max(c.Cash, 0) + c.Gift
	if c.Cash < 0 {
		avail = 0 // 欠款时全部 Key 暂停调用
	}
	writeJSON(w, map[string]any{
		"object": "credits",
		"key":    map[string]any{"id": ids.Format(ids.APIKey, c.KeyID), "name": name},
		"balance": map[string]any{"currency": "CNY", "cash_micros": c.Cash, "gift_micros": c.Gift, "available_micros": avail,
			"note": "赠送余额只能用于平台自营挂牌"},
		"quota":       map[string]any{"lifetime": life, "period": period},
		"rate_limits": map[string]any{"rpm": c.RPMLimit, "tpm": c.TPMLimit, "max_concurrency": c.MaxConcurrency},
		"project":     project, // null = 未分组
	})
}

// parseDay 解析北京时间自然日 YYYY-MM-DD。
func parseDay(s string) (time.Time, bool) {
	t, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(s), clock.Shanghai)
	return t, err == nil
}

// usageRange 解析 /v1/usage 的日期范围，返回 [from, to) 的时刻与展示用的两端日期。
func usageRange(q map[string][]string, now time.Time) (from, to time.Time, startDay, endDay string, e *apiErr) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	t := now.In(clock.Shanghai)
	today := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, clock.Shanghai)
	end := today
	if s := get("end"); s != "" {
		v, ok := parseDay(s)
		if !ok {
			return from, to, "", "", newErr(httpx.CodeInvalidRequest, "end 格式应为 YYYY-MM-DD（北京时间）")
		}
		end = v
	}
	start := end.AddDate(0, 0, -(usageDefDays - 1))
	if s := get("start"); s != "" {
		v, ok := parseDay(s)
		if !ok {
			return from, to, "", "", newErr(httpx.CodeInvalidRequest, "start 格式应为 YYYY-MM-DD（北京时间）")
		}
		start = v
	}
	if start.After(end) {
		return from, to, "", "", newErr(httpx.CodeInvalidRequest, "start 不能晚于 end")
	}
	if end.Sub(start) >= usageMaxDays*24*time.Hour {
		return from, to, "", "", newErr(httpx.CodeInvalidRequest, "查询范围最多 31 天")
	}
	return start.UTC(), end.AddDate(0, 0, 1).UTC(), start.Format("2006-01-02"), end.Format("2006-01-02"), nil
}

// UsageLine 是一行用量合计（requests 按买家可见的请求 ID 计，网关重试的多次尝试算一次）。
type UsageLine struct {
	Model      string `json:"model,omitempty"`
	Requests   int64  `json:"requests"`
	Succeeded  int64  `json:"succeeded"`
	InTokens   int64  `json:"input_tokens"`
	OutTokens  int64  `json:"output_tokens"`
	CacheRead  int64  `json:"cache_read_tokens"`
	CacheWrite int64  `json:"cache_write_tokens"`
	CostMicros int64  `json:"cost_micros"`
}

// GET /v1/usage
func (g *Gateway) getUsage(w http.ResponseWriter, r *http.Request) {
	c := g.keyInfoAuth(w, r)
	if c == nil {
		return
	}
	ctx, reqID := r.Context(), httpx.RequestID(r.Context())
	from, to, sd, ed, e := usageRange(r.URL.Query(), g.now())
	if e != nil {
		writeErr(w, styleOpenAI, e, reqID)
		return
	}
	// scope=project 看整个项目；默认只看这把 Key
	scopeCol, scopeID, scope := "api_key_id", c.KeyID, "key"
	switch r.URL.Query().Get("scope") {
	case "", "key":
	case "project":
		if c.Project == nil {
			writeErr(w, styleOpenAI, newErr(httpx.CodeInvalidRequest, "这把 API Key 不属于任何项目，不能按 scope=project 查询"), reqID)
			return
		}
		scopeCol, scopeID, scope = "project_id", c.Project.ID, "project"
	default:
		writeErr(w, styleOpenAI, newErr(httpx.CodeInvalidRequest, "scope 取 key 或 project"), reqID)
		return
	}
	rows, err := g.db.Query(ctx, `SELECT model_code,
			count(DISTINCT COALESCE(base_request_id, litellm_call_id)),
			count(DISTINCT COALESCE(base_request_id, litellm_call_id)) FILTER (WHERE billing_state IN ($4, $5)),
			COALESCE(sum(in_tokens), 0)::bigint, COALESCE(sum(out_tokens), 0)::bigint,
			COALESCE(sum(cache_read_tokens), 0)::bigint, COALESCE(sum(cache_write_tokens), 0)::bigint,
			COALESCE(sum(buyer_cost) FILTER (WHERE billing_state = $4), 0)::bigint
		FROM usage_records WHERE `+scopeCol+` = $1 AND request_time >= $2 AND request_time < $3
		GROUP BY model_code ORDER BY 8 DESC, 1`, scopeID, from, to, enum.BillingCharged, enum.BillingPlatformPaid)
	if err != nil {
		g.log.Error("gateway: usage query failed", "err", err)
		writeErr(w, styleOpenAI, errUnavailable, reqID)
		return
	}
	defer rows.Close()
	models := []UsageLine{}
	var tot UsageLine
	for rows.Next() {
		var l UsageLine
		if err := rows.Scan(&l.Model, &l.Requests, &l.Succeeded, &l.InTokens, &l.OutTokens, &l.CacheRead, &l.CacheWrite, &l.CostMicros); err != nil {
			g.log.Error("gateway: usage scan failed", "err", err)
			writeErr(w, styleOpenAI, errUnavailable, reqID)
			return
		}
		models = append(models, l)
		tot.Requests += l.Requests
		tot.Succeeded += l.Succeeded
		tot.InTokens += l.InTokens
		tot.OutTokens += l.OutTokens
		tot.CacheRead += l.CacheRead
		tot.CacheWrite += l.CacheWrite
		tot.CostMicros += l.CostMicros
	}
	if err := rows.Err(); err != nil {
		writeErr(w, styleOpenAI, errUnavailable, reqID)
		return
	}
	var project map[string]any
	if c.Project != nil {
		project = map[string]any{"id": ids.Format(ids.Project, c.Project.ID), "name": c.Project.Name}
	}
	writeJSON(w, map[string]any{"object": "usage", "key_id": ids.Format(ids.APIKey, c.KeyID), "start": sd, "end": ed,
		"timezone": "Asia/Shanghai", "scope": scope, "project": project, "totals": tot, "models": models})
}

// Generation 是单次请求的明细（只给本 Key 看）。
type Generation struct {
	Object          string    `json:"object"`
	ID              string    `json:"id"`                // 平台请求 ID（买家可见，X-ST-Request-Id）
	ClientRequestID *string   `json:"client_request_id"` // 买家自带的 X-Request-Id
	Model           string    `json:"model"`
	Listing         *string   `json:"listing"` // 实际服务的挂牌短码；没打到挂牌为 null
	CallType        string    `json:"call_type"`
	Stream          bool      `json:"stream"`
	Status          string    `json:"status"` // success / failed / blocked / pending（还没入账）
	StatusCode      *int16    `json:"status_code"`
	ErrorCode       *string   `json:"error_code"`
	InTokens        int64     `json:"input_tokens"`
	OutTokens       int64     `json:"output_tokens"`
	CacheRead       int64     `json:"cache_read_tokens"`
	CacheWrite      int64     `json:"cache_write_tokens"`
	CostMicros      *int64    `json:"cost_micros"` // pending 时为 null
	LatencyMs       *int64    `json:"latency_ms"`
	TTFTMs          *int64    `json:"ttft_ms"`
	Tag             *string   `json:"tag"`
	Attempts        int       `json:"attempts"`
	CreatedAt       time.Time `json:"created_at"`
}

func callTypeName(ct int16) string {
	switch ct {
	case enum.CallChat:
		return "chat.completions"
	case enum.CallMessages:
		return "messages"
	case enum.CallResponses:
		return "responses"
	case enum.CallEmbeddings:
		return "embeddings"
	case enum.CallRerank:
		return "rerank"
	}
	return "other"
}

func billingStatus(state int16) string {
	switch state {
	case enum.BillingCharged, enum.BillingPlatformPaid:
		return "success"
	case enum.BillingBlocked:
		return "blocked"
	}
	return "failed"
}

// GET /v1/generation?id=
func (g *Gateway) getGeneration(w http.ResponseWriter, r *http.Request) {
	c := g.keyInfoAuth(w, r)
	if c == nil {
		return
	}
	ctx, reqID := r.Context(), httpx.RequestID(r.Context())
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" || len(id) > generationIDLn {
		writeErr(w, styleOpenAI, errGenerationID, reqID)
		return
	}
	gen, err := g.findGeneration(ctx, c, id)
	if err != nil {
		if errors.Is(err, errNoGeneration) {
			writeErr(w, styleOpenAI, errGenerationNil, reqID)
			return
		}
		g.log.Error("gateway: generation query failed", "err", err)
		writeErr(w, styleOpenAI, errUnavailable, reqID)
		return
	}
	writeJSON(w, gen)
}

var errNoGeneration = errors.New("generation not found")

// pendingLookback 是「还没入账」回退查询的时间窗：待入账的计量记录必然是最近的
// （入账轮询回看 6 小时，补录也在一天内），限定 created_at 后只扫最近一两个日分区，
// 按 X-Request-Id（client_request_id，无索引）查不到时不会扫遍该买家全部计量分区。
const pendingLookback = 24 * time.Hour

// findGeneration 先在已入账的 usage_records 里找（按买家可见的请求 ID 归并网关重试的多次尝试），找不到再看网关计量记录（还没入账）。
// 都按 api_key_id 过滤：只能查本 Key 的请求。
func (g *Gateway) findGeneration(ctx context.Context, c *caller, id string) (*Generation, error) {
	var base string
	err := g.db.QueryRow(ctx, `SELECT COALESCE(base_request_id, litellm_call_id) FROM usage_records
		WHERE api_key_id = $1 AND (base_request_id = $2 OR litellm_call_id = $2 OR (user_id = $3 AND client_request_id = $2))
		ORDER BY request_time DESC LIMIT 1`, c.KeyID, id, c.UserID).Scan(&base)
	if err == nil {
		gen := &Generation{Object: "generation", ID: base}
		var state, ct int16
		var dur, ttft *int32
		err = g.db.QueryRow(ctx, `SELECT u.client_request_id, u.model_code, l.short_code, u.call_type, u.is_stream, u.billing_state,
				u.status_code, u.error_code, u.duration_ms, u.ttft_ms, u.usage_tag, u.request_time,
				t.in_tokens, t.out_tokens, t.cache_read, t.cache_write, t.cost, t.n
			FROM usage_records u
			LEFT JOIN listings l ON l.id = u.listing_id
			CROSS JOIN (SELECT COALESCE(sum(in_tokens), 0)::bigint AS in_tokens, COALESCE(sum(out_tokens), 0)::bigint AS out_tokens,
					COALESCE(sum(cache_read_tokens), 0)::bigint AS cache_read, COALESCE(sum(cache_write_tokens), 0)::bigint AS cache_write,
					COALESCE(sum(buyer_cost) FILTER (WHERE billing_state = $3), 0)::bigint AS cost, count(*)::int AS n
				FROM usage_records WHERE api_key_id = $1 AND COALESCE(base_request_id, litellm_call_id) = $2) t
			WHERE u.api_key_id = $1 AND COALESCE(u.base_request_id, u.litellm_call_id) = $2
			ORDER BY (u.billing_state IN ($3, $4)) DESC, u.request_time DESC, u.litellm_call_id DESC LIMIT 1`,
			c.KeyID, base, enum.BillingCharged, enum.BillingPlatformPaid).
			Scan(&gen.ClientRequestID, &gen.Model, &gen.Listing, &ct, &gen.Stream, &state, &gen.StatusCode, &gen.ErrorCode, &dur, &ttft,
				&gen.Tag, &gen.CreatedAt, &gen.InTokens, &gen.OutTokens, &gen.CacheRead, &gen.CacheWrite, &gen.CostMicros, &gen.Attempts)
		if err != nil {
			return nil, err
		}
		// 网关层重试里失败、未计费的中间尝试入账时不写 usage_records（只计质量统计），
		// 尝试次数以网关计量记录（request_meters，同一买家可见请求 ID 的每次尝试一行）为准，取两者更大值；
		// 按请求时间前后限定分区（计量记录保留期外查不到时退回 usage_records 的条数）。
		var meters int
		if err := g.db.QueryRow(ctx, `SELECT count(*)::int FROM request_meters
			WHERE api_key_id = $1 AND (base_request_id = $2 OR request_id = $2) AND created_at >= $3 AND created_at < $4`,
			c.KeyID, base, gen.CreatedAt.Add(-time.Hour), gen.CreatedAt.Add(24*time.Hour)).Scan(&meters); err != nil {
			return nil, err
		}
		gen.Attempts = max(gen.Attempts, meters)
		gen.CallType, gen.Status = callTypeName(ct), billingStatus(state)
		gen.LatencyMs, gen.TTFTMs = i64p(dur), i64p(ttft)
		gen.CreatedAt = gen.CreatedAt.In(clock.Shanghai)
		return gen, nil
	}
	if !db.IsNoRows(err) {
		return nil, err
	}
	// 还没入账：网关计量记录（request_meters）
	gen := &Generation{Object: "generation", Status: "pending"}
	var ct int16
	var started, ended *time.Time
	var ttft *int32
	var inTok, outTok *int64
	err = g.db.QueryRow(ctx, `SELECT COALESCE(m.base_request_id, m.request_id), m.client_request_id, m.model_code, l.short_code,
			COALESCE(m.call_type, 1), m.is_stream, m.status_code, m.error_code, m.started_at, m.ended_at, m.ttft_ms, m.usage_tag, m.created_at,
			COALESCE(m.upstream_in, m.in_count), COALESCE(m.upstream_out, m.out_count),
			(SELECT count(*)::int FROM request_meters x WHERE x.api_key_id = $1 AND x.created_at >= $4
				AND COALESCE(x.base_request_id, x.request_id) = COALESCE(m.base_request_id, m.request_id))
		FROM request_meters m LEFT JOIN listings l ON l.id = m.listing_id
		WHERE m.api_key_id = $1 AND m.created_at >= $4
		  AND (m.base_request_id = $2 OR m.request_id = $2 OR (m.user_id = $3 AND m.client_request_id = $2))
		ORDER BY m.created_at DESC, m.attempt DESC LIMIT 1`, c.KeyID, id, c.UserID, g.now().Add(-pendingLookback)).
		Scan(&gen.ID, &gen.ClientRequestID, &gen.Model, &gen.Listing, &ct, &gen.Stream, &gen.StatusCode, &gen.ErrorCode, &started, &ended, &ttft,
			&gen.Tag, &gen.CreatedAt, &inTok, &outTok, &gen.Attempts)
	if db.IsNoRows(err) {
		return nil, errNoGeneration
	}
	if err != nil {
		return nil, err
	}
	gen.CallType = callTypeName(ct)
	if gen.ErrorCode != nil && *gen.ErrorCode != "" {
		gen.Status = "failed" // 网关已拒绝或失败：不会产生费用
		zero := int64(0)
		gen.CostMicros = &zero
	}
	if inTok != nil {
		gen.InTokens = *inTok
	}
	if outTok != nil {
		gen.OutTokens = *outTok
	}
	if started != nil && ended != nil {
		v := ended.Sub(*started).Milliseconds()
		gen.LatencyMs = &v
	}
	gen.TTFTMs = i64p(ttft)
	gen.CreatedAt = gen.CreatedAt.In(clock.Shanghai)
	return gen, nil
}

func i64p(v *int32) *int64 {
	if v == nil {
		return nil
	}
	x := int64(*v)
	return &x
}
