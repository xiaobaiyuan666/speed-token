package billing

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/verification"
)

// 两个入账来源的轮询：
//
//	网关用量记录 request_meters（入账的权威来源）：gateway.meter_flush 每 2 秒把 Redis 流落表；这里按「还没入账、也不在待补录」读，
//	  转成 Meter 走 SubmitMeters 同一套逻辑。网关层重试的每次尝试各一行（request_id = base.1、.2）：失败的中间尝试只计质量统计，
//	  最终那次尝试的调用日志带全部尝试的挂牌与状态码（attempts）。
//	探针调用 verification_probe_calls：按 verification.ProbeCallsAfter 读需要结算的探针，生成 billing_state = 平台承担的
//	  用量记录与 type = probe 的结算明细，以 call_id 幂等。

// MeterLookback 是轮询 request_meters 的回看范围：worker 停机不超过它时不会漏入账；更久的由回调与 SpendLogs 补录。
var MeterLookback = 6 * time.Hour

// GroupAttrGrace 是智能路由整组失败等引擎失败回调的时间：回调到了立即入账并按它归因，
// 结束后超过它仍没有回调就归到首选挂牌。实测失败回调与网关记录几乎同时到（开发库样本早于请求结束），30 秒足够覆盖回调批量推送。
var GroupAttrGrace = 30 * time.Second

const meterCols = `m.request_id, m.listing_id, m.model_code, m.in_count, m.out_count, m.count_method, m.count_skipped, m.upstream_in, m.upstream_out,
	m.upstream_cache_read, m.upstream_cache_write, m.upstream_reasoning, m.call_type, m.is_stream, m.usage_seen, m.engine_cost_raw,
	m.content_forwarded, m.client_disconnected, m.status_code, m.started_at, m.ended_at, m.ttft_ms, m.user_id, m.api_key_id,
	host(m.client_ip), m.base_request_id, m.attempt, m.pinned, m.error_code, m.created_at, m.overhead_in, m.overhead_bearer,
	m.in_uncalibrated, m.out_uncalibrated, m.group_failed, m.fallback_listing_id, m.overhead_min_in, m.out_reasoning,
	COALESCE(m.client_request_id, ''), COALESCE(m.usage_tag, ''), COALESCE(m.project_id, 0), m.safety_blocked`

type meterRow struct {
	Meter
	createdAt time.Time
}

func scanMeterRow(r pgx.CollectableRow) (meterRow, error) {
	var x meterRow
	var listing, user, key *int64
	var inC, outC, upIn, upOut, upCR, upCW, upR *int64
	var cm, callType, status *int16
	var cost, ip, base, errCode *string
	var started, ended *time.Time
	var ttft *int32
	var attempt int16
	var ohBearer *int16
	var fallback *int64
	if err := r.Scan(&x.RequestID, &listing, &x.ModelCode, &inC, &outC, &cm, &x.CountSkipped, &upIn, &upOut, &upCR, &upCW, &upR,
		&callType, &x.Stream, &x.UsageSeen, &cost, &x.ContentForwarded, &x.ClientDisconnected, &status, &started, &ended, &ttft,
		&user, &key, &ip, &base, &attempt, &x.Pinned, &errCode, &x.createdAt, &x.OverheadIn, &ohBearer,
		&x.InUncalibrated, &x.OutUncalibrated, &x.GroupFailed, &fallback, &x.OverheadMinIn, &x.MeterReasoning,
		&x.ClientRequestID, &x.UsageTag, &x.ProjectID, &x.SafetyBlocked); err != nil {
		return x, err
	}
	deref := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	if listing != nil {
		x.ListingID = *listing
	}
	if fallback != nil {
		x.FallbackListingID = *fallback
	}
	if user != nil {
		x.UserID = *user
	}
	if key != nil {
		x.APIKeyID = *key
	}
	x.MeterIn, x.MeterOut = inC, outC
	if cm != nil {
		x.CountMethod = *cm
	}
	if callType != nil {
		x.CallType = *callType
	}
	if status != nil {
		x.StatusCode = int(*status)
	}
	if x.UsageSeen {
		x.Usage = engine.Usage{InputTokens: deref(upIn), OutputTokens: deref(upOut), CacheReadTokens: deref(upCR),
			CacheWriteTokens: deref(upCW), ReasoningTokens: deref(upR)}
	}
	if cost != nil {
		x.EngineCostRaw = *cost
	}
	if ip != nil {
		x.ClientIP = *ip
	}
	if base != nil {
		x.BaseRequestID = *base
	}
	if errCode != nil {
		x.ErrorCode = *errCode
	}
	x.Attempt = int(attempt)
	if ohBearer != nil {
		x.OverheadBearer = *ohBearer
	}
	if started != nil {
		x.StartedAt = started.UTC()
	} else {
		x.StartedAt = x.createdAt.UTC()
	}
	if ended != nil {
		x.EndedAt = ended.UTC()
	}
	if ttft != nil {
		v := int(*ttft)
		x.TTFTMs = &v
	}
	// 网关拦截：Key 鉴权之后、没有路由到任何挂牌、没有内容产出（gateway 实现记录第 10 条）。
	// 智能路由整组失败不是拦截：请求发到了引擎，按失败归因。
	x.Blocked = x.ListingID == 0 && !x.UsageSeen && !x.ContentForwarded && !x.GroupFailed
	return x, nil
}

type attemptView struct {
	Attempt   int           `json:"attempt"`
	ModelCode string        `json:"model_code,omitempty"`
	Listing   *string       `json:"listing_short_code"`
	Status    *int16        `json:"status_code"`
	ErrorCode *string       `json:"error_code,omitempty"`
	Receipt   *routeReceipt `json:"route_receipt,omitempty"`
}

// 保留网关实际写下的选择；这里显式列出允许进入用量回执的字段。
type routeReceipt struct {
	RequestedModel   *string `json:"requested_model_code"`
	RequestedListing *string `json:"requested_listing_short_code"`
	FallbackAllowed  *bool   `json:"fallback_allowed"`
	FallbackReason   *string `json:"fallback_reason"`
}

// PollMeters 读一批尚未入账的 request_meters 并入账，返回处理条数。
// 只扫 billed_at 为空的行（部分索引）；对 usage_ingest_keys、usage_pending 的反连接保留作幂等兜底。
func (s *Service) PollMeters(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 1000
	}
	now := s.now()
	rows, err := s.DB.Query(ctx, `SELECT `+meterCols+` FROM request_meters m
		WHERE m.billed_at IS NULL AND m.created_at >= $1 AND m.user_id IS NOT NULL AND m.ended_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM usage_ingest_keys k WHERE k.litellm_call_id = m.request_id)
		  AND NOT EXISTS (SELECT 1 FROM usage_pending p WHERE p.call_id = m.request_id)
		  AND NOT (m.group_failed AND m.listing_id IS NULL AND m.ended_at > $3
		           AND NOT EXISTS (SELECT 1 FROM usage_events_raw e WHERE e.litellm_call_id = m.request_id AND e.payload->>'success' = 'false'))
		ORDER BY m.created_at, m.request_id LIMIT $2`, now.Add(-MeterLookback), limit, now.Add(-GroupAttrGrace))
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, scanMeterRow)
	if err != nil || len(list) == 0 {
		return 0, err
	}
	// 同一买家请求的全部尝试（网关层重试）：一次查完整批（原来逐行一次查询，入账吞吐的瓶颈之一）
	var bases []string
	seen := map[string]bool{}
	oldest := list[0].createdAt
	for _, x := range list {
		if b := x.Meter.BaseRequestID; b != "" && !seen[b] {
			seen[b] = true
			bases = append(bases, b)
		}
		if x.createdAt.Before(oldest) {
			oldest = x.createdAt
		}
	}
	type requestKey struct {
		base   string
		userID int64
	}
	attempts := map[requestKey][]attemptView{}
	if len(bases) > 0 {
		arows, err := s.DB.Query(ctx, `SELECT m.base_request_id, m.user_id, m.attempt, m.model_code, l.short_code, m.status_code, m.error_code, m.route_receipt FROM request_meters m
			LEFT JOIN listings l ON l.id = m.listing_id
			WHERE m.base_request_id = ANY($1) AND m.user_id IS NOT NULL AND m.created_at >= $2 ORDER BY m.base_request_id, m.attempt`, bases, oldest.Add(-time.Hour))
		if err != nil {
			return 0, err
		}
		type row struct {
			key requestKey
			a   attemptView
		}
		all, err := pgx.CollectRows(arows, func(r pgx.CollectableRow) (row, error) {
			var x row
			var n int16
			err := r.Scan(&x.key.base, &x.key.userID, &n, &x.a.ModelCode, &x.a.Listing, &x.a.Status, &x.a.ErrorCode, &x.a.Receipt)
			x.a.Attempt = int(n)
			return x, err
		})
		if err != nil {
			return 0, err
		}
		for _, x := range all {
			attempts[x.key] = append(attempts[x.key], x.a)
		}
	}
	byCallback, err := s.failureCallbackListings(ctx, list)
	if err != nil {
		return 0, err
	}
	meters := make([]Meter, 0, len(list))
	for _, x := range list {
		m := x.Meter
		attributeGroupFailure(&m, byCallback[m.RequestID])
		if m.BaseRequestID != "" {
			// 失败的中间尝试标 Superseded；最终那次带上全部尝试
			atts := attempts[requestKey{m.BaseRequestID, m.UserID}]
			later := false
			for _, a := range atts {
				if a.Attempt > m.Attempt {
					later = true
				}
			}
			m.Superseded = later && !m.UsageSeen && !m.ContentForwarded
			// 即使只有一次尝试也要留住指定、回退的快照。计量表清理后仍按入账时事实查账。
			if !m.Superseded && (len(atts) > 1 || len(atts) == 1 && atts[0].Receipt != nil) {
				m.Attempts, _ = json.Marshal(atts)
			}
		}
		meters = append(meters, m)
	}
	return len(meters), s.SubmitMeters(ctx, meters)
}

// failureCallbackListings 读整组失败（还没归因）的网关记录对应的引擎失败回调，返回 call id → 引擎试过的挂牌（按回调到达顺序、去重）。
func (s *Service) failureCallbackListings(ctx context.Context, list []meterRow) (map[string][]int64, error) {
	var callIDs []string
	for _, x := range list {
		if x.GroupFailed && x.ListingID == 0 {
			callIDs = append(callIDs, x.RequestID)
		}
	}
	out := map[string][]int64{}
	if len(callIDs) == 0 {
		return out, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT litellm_call_id, payload->>'listing_id' FROM usage_events_raw
		WHERE litellm_call_id = ANY($1) AND payload->>'success' = 'false' AND payload->>'listing_id' LIKE 'lst\_%'
		ORDER BY id`, callIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var call, lst string
		if err := rows.Scan(&call, &lst); err != nil {
			return nil, err
		}
		id := listingOf(engine.UsageEvent{ListingID: lst})
		if id == 0 || slices.Contains(out[call], id) {
			continue
		}
		out[call] = append(out[call], id)
	}
	return out, rows.Err()
}

// attributeGroupFailure 给智能路由整组失败的记录归因：有引擎失败回调时，回调里每个挂牌各记一次失败，
// listing_id 写第一个；没有回调（PollMeters 已经等过 GroupAttrGrace）时归到网关候选里的首选挂牌，只计质量统计、listing_id 不写。
func attributeGroupFailure(m *Meter, fromCallback []int64) {
	if !m.GroupFailed || m.ListingID != 0 {
		return
	}
	switch {
	case len(fromCallback) > 0:
		m.ListingID = fromCallback[0]
		m.Attribution, m.AttributedIDs = AttrEngineCallback, fromCallback
	case m.FallbackListingID != 0:
		m.Attribution, m.AttributedIDs = AttrPreferredFallback, []int64{m.FallbackListingID}
	}
}

// TidyMeters 给回看范围内已入账（幂等键已存在）但还没标记的 request_meters 补上 billed_at：
// 迁移前的旧行、由回调或对账补录入账的行。只影响轮询要扫的行数，不影响入账结果。
func (s *Service) TidyMeters(ctx context.Context) (int64, error) {
	now := s.now()
	tag, err := s.DB.Exec(ctx, `UPDATE request_meters m SET billed_at = $2
		WHERE m.billed_at IS NULL AND m.created_at >= $1
		  AND EXISTS (SELECT 1 FROM usage_ingest_keys k WHERE k.litellm_call_id = m.request_id)`, now.Add(-MeterLookback), now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// PollProbes 把需要结算的探针调用入账（按 created_at 游标；回看 2 天，幂等键去重）。
func (s *Service) PollProbes(ctx context.Context, limit int) (int, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	after := s.now().Add(-48 * time.Hour)
	n := 0
	var afterID int64
	for {
		calls, err := verification.ProbeCallsAfter(ctx, s.DB, after, afterID, limit)
		if err != nil {
			return n, err
		}
		if len(calls) == 0 {
			return n, nil
		}
		var ids []string
		for _, c := range calls {
			ids = append(ids, c.CallID)
		}
		done := map[string]bool{}
		rows, err := s.DB.Query(ctx, `SELECT litellm_call_id FROM usage_ingest_keys WHERE litellm_call_id = ANY($1)`, ids)
		if err != nil {
			return n, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return n, err
			}
			done[id] = true
		}
		rows.Close()
		var meters []Meter
		for _, c := range calls {
			if done[c.CallID] {
				continue
			}
			st := 200
			if !c.Success {
				st = 0
			}
			// 探针记录在调用结束后写入：created_at 视为结束时刻。
			// Tokens 是上游原始值，overhead_tokens 作为强制扣减量交给入账（F2：扣减只在这里做一次，两种承担方式都扣）
			oh := c.OverheadTokens
			m := Meter{OverheadForced: &oh, RequestID: c.CallID, ListingID: c.ListingID, CallType: enum.CallChat, Stream: c.Stream, StatusCode: st, UsageSeen: true,
				Usage:            engine.Usage{InputTokens: c.Tokens.In, OutputTokens: c.Tokens.Out, CacheReadTokens: c.Tokens.CacheRead, CacheWriteTokens: c.Tokens.CacheWrite},
				ContentForwarded: true, CountSkipped: true, StartedAt: c.CreatedAt.Add(-time.Duration(c.DurationMs) * time.Millisecond), EndedAt: c.CreatedAt, Probe: true}
			meters = append(meters, m)
		}
		if len(meters) > 0 {
			if err := s.SubmitMeters(ctx, meters); err != nil {
				return n, err
			}
			n += len(meters)
		}
		last := calls[len(calls)-1]
		after, afterID = last.CreatedAt, last.ID
		if len(calls) < limit {
			return n, nil
		}
	}
}
