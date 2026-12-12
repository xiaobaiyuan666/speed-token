package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 回调与 SpendLogs 的核对与补录。
//
//	已入账（usage_records 有同一 call id）：比对 token 数（不一致 → mismatch 暂挂 + 差异，不自动重记）；补写缺失的 engine_cost 并累加 drift；
//	                                        金额差超容差只记差异告警，不阻断。
//	在待补录里（网关没读到 usage）：用回调的 usage 补录（source = callback）；其次 SpendLogs（source = reconcile）；
//	                                过了 deadline 都没有就按平台计数估算（usage_source = platform_estimated）。
//	两边都没有（网关记录丢失）：等对账窗口过后，用回调或 SpendLogs 补录，count_skipped = true（无法校验）。

// unbilledMeter 判断该 call id 是否有一条会被 PollMeters 入账、但还没入账的网关记录（与 PollMeters 同一筛选条件）。
// 回调与对账的「孤儿补录」在补录前先查它：有就让网关记录先入账（入账以网关记录为准）。
func (s *Service) unbilledMeter(ctx context.Context, callID string) (bool, error) {
	var has bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM request_meters
		WHERE request_id = $1 AND created_at >= $2 AND billed_at IS NULL AND user_id IS NOT NULL AND ended_at IS NOT NULL)`,
		callID, s.now().Add(-MeterLookback)).Scan(&has)
	return has, err
}

// OrphanGrace 是只有回调或 SpendLogs、没有网关记录时，补录前等待网关记录到达的时间（网关 meter_flush 有秒级延迟）。
var OrphanGrace = 2 * time.Minute

func eventFromInput(in billInput) engine.UsageEvent {
	ev := engine.UsageEvent{Source: "response", CallID: in.m.RequestID, Usage: in.usage, HasUsage: in.hasUsage, Success: true}
	if in.engineCost != nil {
		ev.EngineCost = fmt.Sprintf("%d.%06d", *in.engineCost/1_000_000, *in.engineCost%1_000_000)
	}
	return ev
}

type existing struct {
	ID          int64
	RequestTime time.Time
	UserID      int64
	ListingID   *int64
	UsageSource int16
	Source      int16
	Billing     int16
	UpIn, UpOut *int64
	In, Out     int64
	CR, CW      int64
	BuyerCost   int64
	EngineCost  *int64
	PriceID     *int64
	Overhead    int64  // usage_records.overhead_tokens
	OhBearer    *int16 // usage_records.overhead_bearer
}

// overheadDeducted 报告这条记录的计费 token 是否已扣除附加量（seller 方式或探针，且 adj > 0）。
func (e *existing) overheadDeducted() bool {
	return e.Overhead > 0 && (e.OhBearer == nil || *e.OhBearer != enum.OverheadBuyer)
}

func loadExisting(ctx context.Context, q db.Querier, callID string) (*existing, error) {
	var e existing
	err := q.QueryRow(ctx, `SELECT id, request_time, user_id, listing_id, usage_source, source, billing_state, upstream_in_tokens, upstream_out_tokens,
		in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, buyer_cost, engine_cost, price_id, overhead_tokens, overhead_bearer
		FROM usage_records WHERE litellm_call_id = $1 ORDER BY request_time LIMIT 1`, callID).
		Scan(&e.ID, &e.RequestTime, &e.UserID, &e.ListingID, &e.UsageSource, &e.Source, &e.Billing, &e.UpIn, &e.UpOut,
			&e.In, &e.Out, &e.CR, &e.CW, &e.BuyerCost, &e.EngineCost, &e.PriceID, &e.Overhead, &e.OhBearer)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// compareExisting 比对已入账的记录与回调 / SpendLogs 的同一 call id（runID 为对账批次，可为 nil）。
// 返回是否发现 token 不一致。
func (s *Service) compareExisting(ctx context.Context, runID *int64, ev engine.UsageEvent) error {
	_, err := s.compare(ctx, runID, ev)
	return err
}

func (s *Service) compare(ctx context.Context, runID *int64, ev engine.UsageEvent) (bool, error) {
	e, err := loadExisting(ctx, s.DB, ev.CallID)
	if err != nil || e == nil {
		return false, err
	}
	mismatch := false
	// token 数比对：只对计了费的、两边都有 usage 的记录；平台估算的记录用上游报数没有可比对象，迟到的记录同样按不一致处理（「对账窗口」）
	if ev.HasUsage && e.Billing == enum.BillingCharged && ev.Source != "response" {
		var up engine.Usage
		switch {
		case e.UsageSource == enum.UsagePlatformEstimated:
			up = engine.Usage{InputTokens: -1}
		case e.UpIn != nil && e.UpOut != nil:
			up = engine.Usage{InputTokens: *e.UpIn, OutputTokens: *e.UpOut, CacheReadTokens: e.CR, CacheWriteTokens: e.CW}
		}
		other := ev.Usage
		cmp := up
		switch {
		case e.UsageSource != enum.UsageUpstream && e.UsageSource != enum.UsageEstimated && e.UsageSource != enum.UsagePlatformEstimated:
			// 改判过的记录缓存列已按比例缩小，只比非缓存输入与输出
			other.CacheReadTokens, other.CacheWriteTokens = cmp.CacheReadTokens, cmp.CacheWriteTokens
		case e.overheadDeducted() && e.UpIn != nil:
			// 已扣除附加量的记录（seller）：缓存列是扣减后的值，比原始值（TokensEqual 比较原始上游值，不扣减）。
			// 原始缓存读写之和 = 计费输入总量 + adj − 原始非缓存输入；扣减在缓存读写之间的分配不可逆，只比两者之和
			cmp.CacheReadTokens, cmp.CacheWriteTokens = e.In+e.CR+e.CW+e.Overhead-*e.UpIn, 0
			other.CacheReadTokens, other.CacheWriteTokens = other.CacheReadTokens+other.CacheWriteTokens, 0
		}
		if !TokensEqual(cmp, other) {
			mismatch = true
			if err := s.markMismatch(ctx, runID, e, ev); err != nil {
				return true, err
			}
		}
	}
	// 补写 engine_cost（回调的 response_cost 或 SpendLogs 的 spend），累加 drift
	if e.EngineCost == nil {
		if c := parseEngineCost(ev.EngineCost); c != nil {
			if err := s.fillEngineCost(ctx, e, *c); err != nil {
				return mismatch, err
			}
			e.EngineCost = c
		}
	}
	// 金额比对容差：max(1 微元, 相对 1e-6)；改判、估算、调价窗口内的不比；
	// 已扣除附加量的（seller）引擎按原始 usage 计价，本来就高于买家金额，差额由 drift D 吸收（F4），不比
	if e.EngineCost != nil && e.Billing == enum.BillingCharged && e.UsageSource == enum.UsageUpstream && e.BuyerCost > 0 && !e.overheadDeducted() {
		diff := *e.EngineCost - e.BuyerCost
		if diff < 0 {
			diff = -diff
		}
		tol := max(int64(1), e.BuyerCost/1_000_000)
		if diff > tol {
			inWindow, err := s.priceChangedNear(ctx, e)
			if err != nil {
				return mismatch, err
			}
			if !inWindow {
				detail, _ := json.Marshal(map[string]any{"buyer_cost_micros": e.BuyerCost, "engine_cost_micros": *e.EngineCost, "source": ev.Source})
				if err := s.addDiff(ctx, s.DB, runID, 2, ev.CallID, &e.ID, e.ListingID, detail); err != nil {
					return mismatch, err
				}
				s.log().Warn("billing: 引擎成本与业务金额差超过容差", "call_id", ev.CallID, "buyer_cost", e.BuyerCost, "engine_cost", *e.EngineCost)
			}
		}
	}
	return mismatch, nil
}

// priceChangedNear 判断请求开始时刻前后 2 分钟内该挂牌是否换过价格版本（改价传播窗口）。
func (s *Service) priceChangedNear(ctx context.Context, e *existing) (bool, error) {
	if e.ListingID == nil {
		return false, nil
	}
	var v bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listing_prices WHERE listing_id = $1
		AND effective_from BETWEEN $2::timestamptz - interval '2 minutes' AND $2::timestamptz + interval '2 minutes')`, *e.ListingID, e.RequestTime).Scan(&v)
	return v, err
}

func (s *Service) addDiff(ctx context.Context, q db.Querier, runID *int64, kind int16, callID string, recID *int64, listingID *int64, detail []byte) error {
	_, err := q.Exec(ctx, `INSERT INTO reconcile_diffs (id, run_id, kind, litellm_call_id, usage_record_id, listing_id, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (litellm_call_id, kind) DO NOTHING`, ids.New(), runID, kind, callID, recID, listingID, detail)
	return err
}

// markMismatch 两路 token 数不一致：以已入账的网关记录为准，结算明细打 mismatch 暂挂，记差异等人工处理（不自动重记）。
func (s *Service) markMismatch(ctx context.Context, runID *int64, e *existing, ev engine.UsageEvent) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET hold_flags = hold_flags | $2 WHERE usage_record_id = $1 AND type IN (1, 2)`,
			e.ID, enum.HoldMismatch); err != nil {
			return err
		}
		detail, _ := json.Marshal(map[string]any{
			"booked": map[string]any{"source": enum.UsageRecordSource(e.Source), "usage_source": enum.UsageSource(e.UsageSource),
				"upstream_in_tokens": e.UpIn, "upstream_out_tokens": e.UpOut, "cache_read_tokens": e.CR, "cache_write_tokens": e.CW},
			"other": map[string]any{"source": ev.Source, "input_tokens": ev.Usage.InputTokens, "output_tokens": ev.Usage.OutputTokens,
				"cache_read_tokens": ev.Usage.CacheReadTokens, "cache_write_tokens": ev.Usage.CacheWriteTokens},
		})
		return s.addDiff(ctx, tx, runID, 1, ev.CallID, &e.ID, e.ListingID, detail)
	})
}

// fillEngineCost 补写 engine_cost 并累加该买家的 drift。
func (s *Service) fillEngineCost(ctx context.Context, e *existing, cost int64) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE usage_records SET engine_cost = $3 WHERE id = $1 AND request_time = $2 AND engine_cost IS NULL`, e.ID, e.RequestTime, cost)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if e.UserID == 0 || e.Billing == enum.BillingPlatformPaid {
			return nil
		}
		b, err := wallet.Open(ctx, tx, e.UserID)
		if err != nil {
			return err
		}
		b.SetSyncThreshold(s.SyncThreshold)
		b.AddDrift(cost - e.BuyerCost)
		_, err = b.Commit(ctx)
		return err
	})
}

// ---- 用量回调 → usage_events_raw ----

// StoreCallback 把回调白名单字段写进 usage_events_raw（一批一个事务；落库失败由调用方返回 5xx）。
func (s *Service) StoreCallback(ctx context.Context, events []engine.UsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		for _, ev := range events {
			b, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			batch.Queue(`INSERT INTO usage_events_raw (id, source, litellm_call_id, payload) VALUES ($1, $2, $3, $4)`,
				ids.New(), enum.EventCallback, ev.CallID, b)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
}

// ---- billing.ingest：处理回调事件与待补录 ----

type rawEvent struct {
	ID int64
	Ev engine.UsageEvent
}

func listingOf(ev engine.UsageEvent) int64 {
	id, err := ids.Parse(ids.Listing, ev.ListingID)
	if err != nil {
		return 0
	}
	return id
}

// resolveUser 把引擎侧的 user_id（usr_…）或 Key 哈希对应到买家。
func (s *Service) resolveUser(ctx context.Context, ev engine.UsageEvent) (int64, error) {
	if ev.EngineUserID != "" {
		if id, err := ids.Parse(ids.User, ev.EngineUserID); err == nil {
			// 集成修复：引擎里还有不是买家的 user（内部验真账号、别的环境 / 测试留下的 user），
			// 只认业务库里存在的用户，否则补录会撞 wallets 外键、整轮对账失败
			var ok bool
			if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&ok); err != nil {
				return 0, err
			}
			if ok {
				return id, nil
			}
		}
	}
	if ev.EngineKeyHash != "" {
		var id int64
		err := s.DB.QueryRow(ctx, `SELECT user_id FROM engine_user_keys WHERE engine_key_hash = $1`, ev.EngineKeyHash).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !db.IsNoRows(err) {
			return 0, err
		}
	}
	return 0, nil
}

// meterFromEvent 在网关记录丢失时由回调或 SpendLogs 合成一条记录（没有平台计数：count_skipped = true）。
// 也没有网关的附加量快照：入账时按 listing_id 读挂牌当前生效值兜底（F1，OverheadFallback），adj = min(该值, 上游输入总量)。
func meterFromEvent(ev engine.UsageEvent, userID int64) Meter {
	m := Meter{RequestID: ev.CallID, UserID: userID, ListingID: listingOf(ev), ModelCode: ev.ModelGroup, CallType: ev.CallType,
		Stream: ev.Stream, CountSkipped: true, ContentForwarded: ev.Success && ev.HasUsage, UsageSeen: false,
		EngineRequestID: ev.ResponseID, StatusCode: 200, OverheadFallback: true}
	if !ev.Success {
		m.StatusCode = 500
	}
	if ev.StartTime != nil {
		m.StartedAt = *ev.StartTime
	}
	if ev.EndTime != nil {
		m.EndedAt = *ev.EndTime
	}
	if ev.FirstTokenAt != nil && ev.StartTime != nil {
		v := int(ev.FirstTokenAt.Sub(*ev.StartTime) / time.Millisecond)
		m.TTFTMs = &v
	}
	return m
}

// syntheticInput 标记没有网关计量的合成补录（项目归属回退到 Key 当前所属项目）。
func syntheticInput(in billInput) billInput {
	in.noMeter = true
	return in
}

func inputFromEvent(m Meter, ev engine.UsageEvent, source int16) billInput {
	if m.EngineRequestID == "" {
		m.EngineRequestID = ev.ResponseID
	}
	cost := parseEngineCost(ev.EngineCost)
	if cost == nil {
		cost = parseEngineCost(m.EngineCostRaw)
	}
	return billInput{m: m, source: source, usage: ev.Usage, hasUsage: ev.HasUsage, engineCost: cost}
}

func loadPending(ctx context.Context, q db.Querier, callID string) (*Meter, error) {
	var b []byte
	err := q.QueryRow(ctx, `SELECT meter FROM usage_pending WHERE call_id = $1`, callID).Scan(&b)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Meter
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ProcessEvents 处理一批未处理的回调事件，返回处理条数。
func (s *Service) ProcessEvents(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.DB.Query(ctx, `SELECT id, payload FROM usage_events_raw
		WHERE processed_at IS NULL AND (next_check_at IS NULL OR next_check_at <= $1) ORDER BY id LIMIT $2`, s.now(), limit)
	if err != nil {
		return 0, err
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rawEvent, error) {
		var x rawEvent
		var b []byte
		if err := r.Scan(&x.ID, &b); err != nil {
			return x, err
		}
		return x, json.Unmarshal(b, &x.Ev)
	})
	if err != nil {
		return 0, err
	}
	now := s.now()
	type todo struct {
		raw rawEvent
		in  billInput
	}
	var bills []todo
	done := func(id int64, msg string) error {
		var m any
		if msg != "" {
			m = msg
		}
		_, err := s.DB.Exec(ctx, `UPDATE usage_events_raw SET processed_at = now(), error = $2 WHERE id = $1`, id, m)
		return err
	}
	later := func(id int64, at time.Time) error {
		_, err := s.DB.Exec(ctx, `UPDATE usage_events_raw SET next_check_at = $2 WHERE id = $1`, id, at)
		return err
	}
	for _, x := range evs {
		ev := x.Ev
		if listingOf(ev) == 0 {
			// 验真 deployment（v_lst_…）或未路由的请求：不按买家入账
			if err := done(x.ID, "not_listing"); err != nil {
				return 0, err
			}
			continue
		}
		e, err := loadExisting(ctx, s.DB, ev.CallID)
		if err != nil {
			return 0, err
		}
		if e != nil {
			if err := s.compareExisting(ctx, nil, ev); err != nil {
				return 0, err
			}
			if err := done(x.ID, ""); err != nil {
				return 0, err
			}
			continue
		}
		if p, err := loadPending(ctx, s.DB, ev.CallID); err != nil {
			return 0, err
		} else if p != nil {
			if !ev.HasUsage {
				// 回调也没有 usage：留给 SpendLogs 与平台估算
				if err := done(x.ID, "no_usage"); err != nil {
					return 0, err
				}
				continue
			}
			bills = append(bills, todo{x, inputFromEvent(*p, ev, enum.RecordFromCallback)})
			continue
		}
		if !ev.HasUsage {
			if err := done(x.ID, "no_usage"); err != nil {
				return 0, err
			}
			continue
		}
		// 探针调用（verification_probe_calls 里有同一 call id）不按买家入账，由 PollProbes 结算
		if probe, err := s.isProbeCall(ctx, ev.CallID); err != nil {
			return 0, err
		} else if probe {
			if err := done(x.ID, "probe"); err != nil {
				return 0, err
			}
			continue
		}
		// 没有网关记录：等网关记录到达（OrphanGrace）；仍没有则用回调补录
		end := now
		if ev.EndTime != nil {
			end = *ev.EndTime
		} else if ev.StartTime != nil {
			end = *ev.StartTime
		}
		if now.Before(end.Add(OrphanGrace)) {
			if err := later(x.ID, end.Add(OrphanGrace)); err != nil {
				return 0, err
			}
			continue
		}
		// 网关记录已落表但入账还没轮到（积压）：推迟，让网关记录（权威来源）先入账，不按回调合成记录抢先入账
		if has, err := s.unbilledMeter(ctx, ev.CallID); err != nil {
			return 0, err
		} else if has {
			if err := later(x.ID, now.Add(30*time.Second)); err != nil {
				return 0, err
			}
			continue
		}
		uid, err := s.resolveUser(ctx, ev)
		if err != nil {
			return 0, err
		}
		if uid == 0 {
			if err := done(x.ID, "unknown_user"); err != nil {
				return 0, err
			}
			continue
		}
		bills = append(bills, todo{x, syntheticInput(inputFromEvent(meterFromEvent(ev, uid), ev, enum.RecordFromCallback))})
	}
	if len(bills) > 0 {
		ins := make([]billInput, len(bills))
		for i, b := range bills {
			ins[i] = b.in
		}
		if _, err := s.ingest(ctx, ins); err != nil {
			return 0, err
		}
		for _, b := range bills {
			if err := done(b.raw.ID, ""); err != nil {
				return 0, err
			}
		}
	}
	return len(evs), nil
}

// ProcessPending 处理待补录：先看回调（尚未处理的回调事件由 ProcessEvents 负责），再查 SpendLogs，过了 deadline 按平台计数估算。
func (s *Service) ProcessPending(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}
	now := s.now()
	rows, err := s.DB.Query(ctx, `SELECT call_id, meter, deadline, last_error FROM usage_pending ORDER BY deadline LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	type pend struct {
		m        Meter
		deadline time.Time
		lastErr  *string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pend, error) {
		var p pend
		var callID string
		var b []byte
		if err := r.Scan(&callID, &b, &p.deadline, &p.lastErr); err != nil {
			return p, err
		}
		return p, json.Unmarshal(b, &p.m)
	})
	if err != nil || len(list) == 0 {
		return 0, err
	}
	var inputs []billInput
	var spendIDs []string
	byID := map[string]pend{}
	for _, p := range list {
		byID[p.m.RequestID] = p
		// 回调已到但还没处理的，交给 ProcessEvents（回调优先于 SpendLogs）
		var cb bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM usage_events_raw WHERE litellm_call_id = $1 AND processed_at IS NULL AND source = $2)`,
			p.m.RequestID, enum.EventCallback).Scan(&cb); err != nil {
			return 0, err
		}
		if cb {
			continue
		}
		if p.lastErr != nil && *p.lastErr == "unpriced" {
			// 找不到价格的：原样重试（网关读到了 usage 的按网关记录）
			if !needsPending(p.m) {
				inputs = append(inputs, fromGateway(p.m))
				continue
			}
		}
		if s.Spend != nil && !p.m.EndedAt.IsZero() && now.After(p.m.EndedAt.Add(30*time.Second)) {
			spendIDs = append(spendIDs, p.m.RequestID)
			continue
		}
		if !now.Before(p.deadline) {
			inputs = append(inputs, billInput{m: p.m, source: enum.RecordFromGateway, hasUsage: true, platformEst: true,
				engineCost: parseEngineCost(p.m.EngineCostRaw)})
		}
	}
	if len(spendIDs) > 0 {
		logs, err := s.Spend.ByCallIDs(ctx, spendIDs)
		if err != nil {
			return 0, err
		}
		found := map[string]bool{}
		for _, l := range logs {
			ev := l.Event()
			if !ev.HasUsage || found[ev.CallID] {
				continue
			}
			p, ok := byID[ev.CallID]
			if !ok {
				continue
			}
			found[ev.CallID] = true
			inputs = append(inputs, inputFromEvent(p.m, ev, enum.RecordFromReconcile))
			if err := s.storeReconcileEvent(ctx, ev, enum.EventReconcile); err != nil {
				return 0, err
			}
		}
		for _, id := range spendIDs {
			if found[id] {
				continue
			}
			p := byID[id]
			if !now.Before(p.deadline) {
				inputs = append(inputs, billInput{m: p.m, source: enum.RecordFromGateway, hasUsage: true, platformEst: true,
					engineCost: parseEngineCost(p.m.EngineCostRaw)})
			}
		}
	}
	if len(inputs) == 0 {
		return 0, nil
	}
	res, err := s.ingest(ctx, inputs)
	if res != nil {
		return len(res.Ingested), err
	}
	return 0, err
}

// storeReconcileEvent 把对账补录用到的 SpendLogs 行留痕到 usage_events_raw（已处理）。
func (s *Service) storeReconcileEvent(ctx context.Context, ev engine.UsageEvent, source int16) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO usage_events_raw (id, source, litellm_call_id, payload, processed_at) VALUES ($1, $2, $3, $4, now())`,
		ids.New(), source, ev.CallID, b)
	return err
}

// isProbeCall 判断 call id 是否是验真探针（verification_probe_calls，只读）。
func (s *Service) isProbeCall(ctx context.Context, callID string) (bool, error) {
	var v bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM verification_probe_calls WHERE call_id = $1)`, callID).Scan(&v)
	return v, err
}
