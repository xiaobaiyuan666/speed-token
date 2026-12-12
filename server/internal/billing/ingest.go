package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/risk"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

// 入账事务。
//
// 同一买家一个事务（钱包行是唯一的锁），步骤：
//  1. INSERT usage_ingest_keys ON CONFLICT DO NOTHING；没插进去说明已入账，转去比对。
//  2. 按挂牌 ID 找 listing，按请求开始时刻取价格版本与服务费率（卖家特殊费率 > 平台默认；自营与探针为 0）。
//  3. 取 token 数（网关 → 回调 → SpendLogs → 平台估算），与平台计数交叉校验。
//  4. money.Cost 先求和再舍入；money.Split 服务费四舍五入、卖家应结用减法。
//  5. 扣钱包（顺序，可扣成负数 = 欠款），消费流水按「批次 × 买家 × 子余额」合并一条。
//  6. 写 usage_records、settlement_entries（deal / probe，release_at = ended_at + hold_days）、platform_ledgers；
//     自买兜底（买家 = 卖家）随即全额冲正并按原来源退回；指定挂牌调用把买家扣成欠款的，明细打 overdraft 暂挂。
//  7. engine_cost 换成微元，累加 drift D；D 偏离已同步的 max_budget 超过阈值时入队 user.budget。
//  8. 累加 listing_stats_5m（只统计真实流量）。

// SpendSource 是 SpendLogs 的只读能力（*engine.SpendLogs 实现；测试可替换）。
type SpendSource interface {
	ByCallIDs(ctx context.Context, callIDs []string) ([]engine.SpendLog, error)
	PullUsage(ctx context.Context, from, to time.Time, cursor string, limit int) ([]engine.UsageEvent, string, error)
}

// Service 是计费服务。
type Service struct {
	DB            *pgxpool.Pool
	Redis         *redis.Client
	Settings      *settings.Store
	Clock         clock.Clock
	Log           *slog.Logger
	Spend         SpendSource   // 只有 worker 有；nil 时跳过 SpendLogs 核对与补录
	Window        time.Duration // 增量对账窗口（T_MAX + 落库退避 + 余量 ≈ 15 分钟）
	SyncThreshold int64
	Settle        *settlement.Service // 自买兜底的全额冲正走 settlement.CreateReversal（同一事务）
	// Parallel 是同时入账的买家组数（每个买家一个事务，钱包行互不相干）；0 取默认 4，1 为逐组串行。
	Parallel int

	diffScan diffCursor // 差异自动关闭的续扫位置
}

func (s *Service) settle() *settlement.Service {
	if s.Settle != nil {
		return s.Settle
	}
	return &settlement.Service{DB: s.DB, Settings: s.Settings, Clock: s.clock(), Log: s.log()}
}

func (s *Service) clock() clock.Clock {
	if s.Clock == nil {
		return clock.Real{}
	}
	return s.Clock
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now().UTC()
	}
	return s.Clock.Now()
}

func (s *Service) window() time.Duration {
	if s.Window <= 0 {
		return 15 * time.Minute
	}
	return s.Window
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// billInput 是一次入账的输入：网关记录（或由回调、SpendLogs 合成）加采用的 usage 来源。
type billInput struct {
	m           Meter
	source      int16 // enum.RecordFrom*
	usage       engine.Usage
	hasUsage    bool
	estimated   bool // 引擎估算
	platformEst bool // 平台估算（三处都没有 usage）
	engineCost  *int64
	// noMeter：没有网关计量、由回调或 SpendLogs 合成（meterFromEvent）。只有这种记录才按 Key 当前所属项目归属；
	// 有网关计量的（含用网关计量补 usage 的回调、对账记录）一律以计量里的项目为准，计量上无项目即记无项目，历史不跟 Key 走。
	noMeter bool
}

func parseEngineCost(raw string) *int64 {
	if raw == "" {
		return nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil
	}
	m, err := money.FromEngine(f)
	if err != nil {
		return nil
	}
	v := int64(m)
	return &v
}

func fromGateway(m Meter) billInput {
	return billInput{m: m, source: enum.RecordFromGateway, usage: m.Usage, hasUsage: m.UsageSeen, estimated: m.UsageEstimated,
		engineCost: parseEngineCost(m.EngineCostRaw)}
}

// ---- 价格与费率快照 ----

type listingInfo struct {
	ID           int64
	SellerID     int64
	AssetID      int64
	ModelCode    string
	SourceTag    int16
	SelfOperated bool
	HoldDays     int
	MeterRebill  bool
	CountMethod  int16
	// 挂牌当前的附加量（只在回调 / SpendLogs 补录、没有网关快照时作兜底快照，F1）；NULL 按 0
	OverheadBearer int16
	OverheadIn     int64
	OverheadMin    int64
	// 平台采购挂牌的采购行：非空时入账另算采购成本，与买家扣费同一事务记进预付台账
	POItemID *int64
}

type priceSnap struct {
	ID     int64
	Prices money.Prices
}

// ErrUnpriced 表示找不到挂牌或价格版本，无法入账（进待补录并记差异，人工处理）。
var ErrUnpriced = errors.New("billing: 找不到挂牌或价格版本")

type lookup struct {
	q        db.Querier
	holdDef  int
	listings map[int64]*listingInfo
	prices   map[int64]pricing.PriceHistory // 按挂牌缓存全部价格版本，逐条在内存里按请求开始时刻挑选
	platform pricing.FeeRules               // 平台默认服务费规则（nil = 尚未读取）
	sellers  map[int64]pricing.FeeRules     // 卖家特殊费率规则
	poItems  map[int64]procurement.ItemCost // 采购行的采购价
	tol      Tolerance
}

// params 是入账要用的系统设置（在开事务前读：settings 走连接池，事务里再取连接会在高并发下耗尽连接池）。
type params struct {
	holdDef   int
	tol       Tolerance
	overspend int64 // overspend_alert：单个买家欠款超过它记风控告警，0 关闭
}

// DefaultOverspendAlert 是 overspend_alert 的默认值（5 元）。
const DefaultOverspendAlert int64 = 5_000_000

// RuleBuyerOverspend 是买家超支告警的风控规则码（risk_events.rule_code，「单个买家累计超支超过 overspend_alert 触发风控告警」）。
const RuleBuyerOverspend = "buyer_overspend"

func (s *Service) loadParams(ctx context.Context) params {
	p := params{holdDef: 8, tol: DefaultTolerance, overspend: DefaultOverspendAlert}
	if s.Settings == nil {
		return p
	}
	if v, err := s.Settings.Int64(ctx, settings.HoldDaysDefault); err == nil && v > 0 {
		p.holdDef = int(v)
	}
	get := func(k string, dst *int64) {
		if v, err := s.Settings.Int64(ctx, k); err == nil {
			*dst = v
		}
	}
	get("usage_tolerance_in_ppm", &p.tol.InPPM)
	get("usage_tolerance_out_ppm", &p.tol.OutPPM)
	get("usage_tolerance_ratio_extra_ppm", &p.tol.RatioExtra)
	get("usage_abs_floor", &p.tol.AbsFloor)
	get("overspend_alert", &p.overspend)
	return p
}

func newLookup(q db.Querier, p params) *lookup {
	return &lookup{q: q, listings: map[int64]*listingInfo{}, prices: map[int64]pricing.PriceHistory{}, sellers: map[int64]pricing.FeeRules{},
		poItems: map[int64]procurement.ItemCost{}, tol: p.tol, holdDef: p.holdDef}
}

func (l *lookup) listing(ctx context.Context, id int64) (*listingInfo, error) {
	if v, ok := l.listings[id]; ok {
		return v, nil
	}
	var li listingInfo
	var hold *int16
	var self *bool
	err := l.q.QueryRow(ctx, `SELECT l.id, l.seller_id, l.asset_id, l.model_code, l.source_tag, sp.is_self_operated, sp.hold_days,
			m.meter_rebill, m.count_method, l.overhead_bearer, COALESCE(l.overhead_in_tokens, 0),
			COALESCE(l.overhead_min_tokens, l.overhead_in_tokens, 0), l.po_item_id
		FROM listings l JOIN models_catalog m ON m.model_code = l.model_code
		LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		WHERE l.id = $1`, id).Scan(&li.ID, &li.SellerID, &li.AssetID, &li.ModelCode, &li.SourceTag, &self, &hold, &li.MeterRebill, &li.CountMethod,
		&li.OverheadBearer, &li.OverheadIn, &li.OverheadMin, &li.POItemID)
	if db.IsNoRows(err) {
		return nil, ErrUnpriced
	}
	if err != nil {
		return nil, err
	}
	li.SelfOperated = self != nil && *self
	li.HoldDays = l.holdDef
	if hold != nil && int(*hold) > 0 {
		li.HoldDays = int(*hold)
	}
	l.listings[id] = &li
	return &li, nil
}

// poItem 取采购行的采购价（按批缓存）。
func (l *lookup) poItem(ctx context.Context, id int64) (procurement.ItemCost, error) {
	if v, ok := l.poItems[id]; ok {
		return v, nil
	}
	v, err := procurement.ItemCostOf(ctx, l.q, id)
	if err != nil {
		return v, err
	}
	l.poItems[id] = v
	return v, nil
}

// priceAt 取请求开始时刻生效的价格版本：effective_from ≤ t < effective_to、作废版本不算（计价口径）。
// 集成修复：改用 pricing.PriceAt（原来的查询没排除 canceled_at，被撤销的涨价到点后会被误用来计价）。
func (l *lookup) priceAt(ctx context.Context, listingID int64, t time.Time) (priceSnap, error) {
	var p priceSnap
	h, ok := l.prices[listingID]
	if !ok {
		var err error
		if h, err = pricing.LoadPriceHistory(ctx, l.q, listingID); err != nil {
			return p, err
		}
		l.prices[listingID] = h
	}
	v, err := h.At(t)
	if errors.Is(err, pricing.ErrNoPrice) {
		return p, ErrUnpriced
	}
	if err != nil {
		return p, err
	}
	p.ID, p.Prices = v.ID, v.Prices
	return p, nil
}

// feeAt 取请求开始时刻的服务费率：卖家特殊费率 > 平台默认，且不低于平台默认行的 min_rate_ppm（只有已生效的规则参与计费）。
// 与 pricing.FeeRateAt 同口径（pricing.FeeRateFrom）；没有平台规则时仍按 0 计（与原行为一致，避免入账卡住）。
// 规则按批读一次后在内存里挑选（压测优化：原来逐条 2 次查库）。
func (l *lookup) feeAt(ctx context.Context, sellerID int64, t time.Time) (int64, error) {
	if l.platform == nil {
		rs, err := pricing.LoadPlatformFeeRules(ctx, l.q)
		if err != nil {
			return 0, err
		}
		if rs == nil {
			rs = pricing.FeeRules{}
		}
		l.platform = rs
	}
	var seller pricing.FeeRules
	if sellerID != 0 {
		var ok bool
		if seller, ok = l.sellers[sellerID]; !ok {
			var err error
			if seller, err = pricing.LoadSellerFeeRules(ctx, l.q, sellerID); err != nil {
				return 0, err
			}
			l.sellers[sellerID] = seller
		}
	}
	fr, err := pricing.FeeRateFrom(l.platform, seller, t)
	if errors.Is(err, pricing.ErrNoPlatformRule) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return int64(fr.RatePPM), nil
}

// ---- 计算一条用量记录 ----

type record struct {
	ID           int64
	CallID       string
	UserID       int64
	APIKeyID     *int64
	Listing      *listingInfo
	ModelCode    string
	PriceID      *int64
	Prices       money.Prices
	FeePPM       int64
	Billed       engine.Usage
	UsageSource  int16
	UpstreamIn   *int64
	UpstreamOut  *int64
	UpstreamCR   *int64 // 上游缓存读写原值（Billed 里的是计费值：seller 扣过附加量、改判时缩放过）
	UpstreamCW   *int64
	MeterIn      *int64
	MeterOut     *int64
	CmpIn        *int64 // 交叉校验的上游可比量（见 CheckResult.CmpIn）
	CmpOut       *int64
	CountMethod  *int16
	CountSkipped bool
	MeterState   *int16
	Deviation    bool
	BuyerCost    int64
	Gross        int64 // 成交额（探针按挂牌价，buyer_cost 为 0）
	Paid         wallet.Paid
	Fee          int64
	Income       int64
	EngineCost   *int64
	BillingState int16
	Source       int16
	Input        billInput
	ReleaseAt    time.Time
	EntryID      int64
	Overdraft    bool
	SelfPurchase bool
	// 附加量：OverheadTokens = adj（seller / 探针已从 Billed 扣除，buyer 含在 Billed 里）；OverheadBearer 为 nil 表示没有快照
	OverheadTokens int64
	OverheadBearer *int16
	// 平台采购挂牌：采购行、采购单与采购成本 = 计费 token × 采购价（money.Cost，与买家扣费同口径舍入）
	POItemID *int64
	POID     int64
	POCost   *int64
}

// overheadOf 取一条记录的附加量参数：网关快照优先；回调 / SpendLogs 合成的记录（没有快照）按挂牌当前生效值兜底（F1）；
// 探针带强制扣减量（F2，两种方式都扣，承担方式记 seller 表示已扣除）。返回的 bearer 为 nil 表示没有附加量信息（旧行）。
func overheadOf(m Meter, li *listingInfo, prices money.Prices) (Overhead, *int16) {
	ov := Overhead{Prices: overhead.Prices{Input: int64(prices.In), CacheRead: int64(prices.CacheRead), CacheWrite: int64(prices.CacheWrite)}}
	var bearer *int16
	switch {
	case m.OverheadIn != nil:
		ov.Snapshot, ov.Bearer = *m.OverheadIn, m.OverheadBearer
		if m.OverheadMinIn != nil {
			ov.Min = *m.OverheadMinIn
		}
		if ov.Bearer == 0 {
			ov.Bearer = enum.OverheadSeller
		}
		bearer = &ov.Bearer
	case m.OverheadFallback && li != nil:
		ov.Snapshot, ov.Bearer, ov.Min = li.OverheadIn, li.OverheadBearer, li.OverheadMin
		if ov.Bearer == 0 {
			ov.Bearer = enum.OverheadSeller
		}
		bearer = &ov.Bearer
	}
	if m.Probe && m.OverheadForced != nil {
		ov.Forced = m.OverheadForced
		if *m.OverheadForced > 0 {
			b := enum.OverheadSeller
			bearer = &b
		}
	}
	return ov, bearer
}

// price 计算计费 token、金额（不写库）。
func (s *Service) price(ctx context.Context, lk *lookup, in billInput) (*record, error) {
	m := in.m
	r := &record{ID: ids.New(), CallID: m.RequestID, UserID: m.UserID, ModelCode: m.ModelCode, Source: in.source, Input: in,
		EngineCost: in.engineCost, CountSkipped: m.CountSkipped, MeterIn: m.MeterIn, MeterOut: m.MeterOut}
	if m.APIKeyID != 0 {
		k := m.APIKeyID
		r.APIKeyID = &k
	}
	if m.CountMethod != 0 {
		c := m.CountMethod
		r.CountMethod = &c
	}
	statusOK := m.StatusCode == 0 || (m.StatusCode >= 200 && m.StatusCode < 400)
	// 输出未通过内容安全检查（safety_blocked = 2）按上游实际产生的用量计费、卖家照常结算——
	// 非流式命中扣下响应（400、没写出内容）也一样；输入命中没有挂牌，走 Blocked 不计费。
	charged := !m.Blocked && ((in.hasUsage && statusOK) || m.ContentForwarded || (m.SafetyBlocked == SafetyOutput && in.hasUsage))
	switch {
	case m.Blocked:
		r.BillingState = enum.BillingBlocked
	case !charged:
		r.BillingState = enum.BillingFailed
	case m.Probe:
		r.BillingState = enum.BillingPlatformPaid
	default:
		r.BillingState = enum.BillingCharged
	}
	if m.ListingID != 0 {
		li, err := lk.listing(ctx, m.ListingID)
		if err != nil && !(errors.Is(err, ErrUnpriced) && !charged) {
			return nil, err
		}
		r.Listing = li
		if li != nil && r.ModelCode == "" {
			r.ModelCode = li.ModelCode
		}
	}
	if !charged {
		if in.hasUsage {
			u := in.usage
			r.UpstreamIn, r.UpstreamOut = &u.InputTokens, &u.OutputTokens
			r.UpstreamCR, r.UpstreamCW = &u.CacheReadTokens, &u.CacheWriteTokens
		}
		return r, nil
	}
	if r.Listing == nil {
		return nil, ErrUnpriced
	}
	start := m.StartedAt
	if start.IsZero() {
		start = s.now()
	}
	p, err := lk.priceAt(ctx, r.Listing.ID, start)
	if err != nil {
		return nil, err
	}
	r.PriceID, r.Prices = &p.ID, p.Prices
	// token 数与计量交叉校验（含附加量扣减，先取价格版本，扣减桶顺序按它的单价）
	ov, bearer := overheadOf(m, r.Listing, p.Prices)
	r.OverheadBearer = bearer
	if in.platformEst {
		// 平台估算按请求体计数，本来就不含附加量；buyer 方式也不补加（F6，偏向买家）
		r.Billed = PlatformEstimate(m.MeterIn, m.MeterOut)
		r.UsageSource = enum.UsagePlatformEstimated
	} else {
		cr := CrossCheckCal(in.usage, in.estimated, m.MeterIn, m.MeterOut, r.Listing.CountMethod, m.CountSkipped, r.Listing.MeterRebill, lk.tol, ov,
			Calibration{InUncalibrated: m.InUncalibrated, OutUncalibrated: m.OutUncalibrated, OutReasoning: deref0(m.MeterReasoning)})
		r.Billed, r.UsageSource, r.Deviation = cr.Billed, cr.UsageSource, cr.Deviation()
		r.OverheadTokens = cr.Overhead
		if cr.Compared {
			ci, co := cr.CmpIn, cr.CmpOut
			r.CmpIn, r.CmpOut = &ci, &co
		}
		st := cr.MeterState
		r.MeterState = &st
		ui, uo := in.usage.InputTokens, in.usage.OutputTokens
		ucr, ucw := in.usage.CacheReadTokens, in.usage.CacheWriteTokens
		r.UpstreamIn, r.UpstreamOut = &ui, &uo
		r.UpstreamCR, r.UpstreamCW = &ucr, &ucw
	}
	r.Billed = EmbedBilled(m.CallType, r.Billed) // 向量、重排只按输入计费
	cost, err := money.Cost(r.Billed.Tokens(), p.Prices)
	if err != nil {
		return nil, err
	}
	r.Gross = int64(cost)
	if !m.Probe && !r.Listing.SelfOperated {
		if r.FeePPM, err = lk.feeAt(ctx, r.Listing.SellerID, start); err != nil {
			return nil, err
		}
	}
	fee, income, err := money.Split(cost, money.PPM(r.FeePPM))
	if err != nil {
		return nil, err
	}
	r.Fee, r.Income = int64(fee), int64(income)
	if m.Probe {
		r.Fee, r.Income = 0, r.Gross
	} else {
		r.BuyerCost = r.Gross
	}
	end := m.EndedAt
	if end.IsZero() {
		end = start
	}
	r.ReleaseAt = end.Add(time.Duration(r.Listing.HoldDays) * 24 * time.Hour)
	if r.Listing.POItemID != nil {
		ic, err := lk.poItem(ctx, *r.Listing.POItemID)
		if err != nil {
			return nil, err
		}
		pc, err := money.Cost(r.Billed.Tokens(), ic.Prices)
		if err != nil {
			return nil, err
		}
		c := int64(pc)
		r.POItemID, r.POID, r.POCost = r.Listing.POItemID, ic.POID, &c
	}
	r.SelfPurchase = !m.Probe && m.UserID != 0 && m.UserID == r.Listing.SellerID && r.Gross > 0
	return r, nil
}

// ---- 写库 ----

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nonZeroID：0 写 NULL（项目 ID）。
func nonZeroID(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func (s *Service) insertRecord(ctx context.Context, tx execer, r *record) error {
	m := r.Input.m
	var sellerID, assetID, listingID any
	var sourceTag any
	if r.Listing != nil {
		sellerID, assetID, listingID, sourceTag = r.Listing.SellerID, r.Listing.AssetID, r.Listing.ID, r.Listing.SourceTag
	} else if m.ListingID != 0 {
		listingID = m.ListingID
	}
	reqTime := m.StartedAt
	if reqTime.IsZero() {
		reqTime = s.now()
	}
	var ended any
	var dur any
	if !m.EndedAt.IsZero() {
		ended = m.EndedAt
		dur = int(m.EndedAt.Sub(reqTime) / time.Millisecond)
	}
	var status any
	if m.StatusCode != 0 {
		status = m.StatusCode
	}
	callType := m.CallType
	if callType == 0 {
		callType = enum.CallChat
	}
	var attempts any
	if len(m.Attempts) > 0 && json.Valid(m.Attempts) {
		attempts = []byte(m.Attempts)
	}
	routeMode := int16(1)
	if m.Pinned {
		routeMode = 2
	}
	var attribution, attributed any
	if m.Attribution != 0 {
		attribution, attributed = m.Attribution, m.AttributedIDs
	}
	var usageSource int16 = r.UsageSource
	if usageSource == 0 {
		usageSource = enum.UsageUpstream
	}
	_, err := tx.Exec(ctx, `INSERT INTO usage_records (id, litellm_call_id, engine_request_id, user_id, api_key_id, seller_id, asset_id,
		listing_id, model_code, price_id, fee_rate_ppm, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, usage_source,
		upstream_in_tokens, upstream_out_tokens, meter_in, meter_out, count_method, count_skipped, meter_state, call_type, source_tag,
		buyer_cost, paid_by_cash_refundable, paid_by_cash_transferred, paid_by_gift, platform_fee, seller_income, engine_cost,
		billing_state, client_disconnected, attempts, status_code, is_stream, duration_ms, ttft_ms, request_time, ended_at, source,
		client_ip, route_mode, error_code, base_request_id, overhead_tokens, overhead_bearer, upstream_cache_read_tokens, upstream_cache_write_tokens,
		in_uncalibrated, out_uncalibrated, listing_attribution, attributed_listing_ids, po_item_id, po_cost, meter_cmp_in, meter_cmp_out,
		client_request_id, usage_tag, project_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,
		        $31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43::inet,$44,$45,$46,$47,$48,$49,$50,$51,$52,$53,$54,$55,$56,$57,$58,$59,$60,
		        CASE WHEN $61::bigint IS NOT NULL THEN $61::bigint WHEN $62::bool THEN (SELECT k.project_id FROM api_keys k WHERE k.id = $5::bigint) END)`,
		r.ID, r.CallID, nullStr(m.EngineRequestID), r.UserID, r.APIKeyID, sellerID, assetID, listingID, r.ModelCode, r.PriceID, r.FeePPM,
		r.Billed.InputTokens, r.Billed.OutputTokens, r.Billed.CacheReadTokens, r.Billed.CacheWriteTokens, usageSource,
		r.UpstreamIn, r.UpstreamOut, r.MeterIn, r.MeterOut, r.CountMethod, r.CountSkipped, r.MeterState, callType, sourceTag,
		r.BuyerCost, r.Paid.CashRefundable, r.Paid.CashTransferred, r.Paid.Gift, r.Fee, r.Income, r.EngineCost,
		r.BillingState, m.ClientDisconnected, attempts, status, m.Stream, dur, m.TTFTMs, reqTime, ended, r.Source,
		nullStr(m.ClientIP), routeMode, nullStr(m.ErrorCode), nullStr(m.BaseRequestID), r.OverheadTokens, r.OverheadBearer,
		r.UpstreamCR, r.UpstreamCW, m.InUncalibrated, m.OutUncalibrated, attribution, attributed, r.POItemID, r.POCost, r.CmpIn, r.CmpOut,
		nullStr(m.ClientRequestID), nullStr(m.UsageTag),
		nonZeroID(m.ProjectID), r.Input.noMeter) // 网关计量带的项目；只有没有网关计量的合成补录才按 Key 当前所属项目

	return err
}

// bumpProjectBilled 给本批有费用的用量记录所属项目（usage_records.project_id）的 billed_seq 加上条数，作为项目预算预警的变化信号
// （与项目花费同一口径，Key 移出项目后才入账的记录也能触发原项目重扫）。有网关计量的记录项目在计量上，直接按 Go 里的计数；
// 合成补录（少见）的项目是写入时按 Key 当前项目回退的，回表读。按项目 ID 顺序加锁。
func bumpProjectBilled(ctx context.Context, tx pgx.Tx, byProject map[int64]int64, synthIDs []int64) error {
	if len(synthIDs) > 0 {
		rows, err := tx.Query(ctx, `SELECT project_id, count(*) FROM usage_records WHERE id = ANY($1) AND project_id IS NOT NULL GROUP BY project_id`, synthIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var pid, n int64
			if err := rows.Scan(&pid, &n); err != nil {
				rows.Close()
				return err
			}
			byProject[pid] += n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if len(byProject) == 0 {
		return nil
	}
	pids := make([]int64, 0, len(byProject))
	for p := range byProject {
		pids = append(pids, p)
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
	ns := make([]int64, len(pids))
	for i, p := range pids {
		ns[i] = byProject[p]
	}
	// 项目被删不会发生（项目只归档）；仍用 JOIN projects 防外键错误让整批入账失败
	_, err := tx.Exec(ctx, `INSERT INTO project_billed_seq (project_id, billed_seq)
		SELECT u.pid, u.n FROM unnest($1::bigint[], $2::bigint[]) AS u(pid, n) JOIN projects p ON p.id = u.pid ORDER BY u.pid
		ON CONFLICT (project_id) DO UPDATE SET billed_seq = project_billed_seq.billed_seq + EXCLUDED.billed_seq`, pids, ns)
	return err
}

func insertPlatformLedger(ctx context.Context, tx execer, account string, amount int64, refID int64) error {
	if amount == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO platform_ledgers (id, account_code, amount, ref_type, ref_id) VALUES ($1, $2, $3, $4, $5)`,
		ids.New(), account, amount, enum.RefSettlementEntry, refID)
	return err
}

// insertEntries 写结算明细（deal / probe）。平台服务费收入、验真成本、自营收入由 settlement 过账时按批次记 platform_ledgers；
// 赠送余额的消耗（营销费用）只有入账时知道，这里逐笔记 marketing_gift。自买兜底的全额冲正在买家钱包提交后由 ingestGroup 调 settlement。
func (s *Service) insertEntries(ctx context.Context, tx execer, r *record) error {
	if r.Listing == nil || r.Gross <= 0 || (r.BillingState != enum.BillingCharged && r.BillingState != enum.BillingPlatformPaid) {
		return nil
	}
	typ := enum.EntryDeal
	var buyer any = r.UserID
	if r.Input.m.Probe {
		typ = enum.EntryProbe
		buyer = nil
	} else if r.UserID == 0 {
		buyer = nil
	}
	var hold int16
	if r.Overdraft {
		hold |= enum.HoldOverdraft
	}
	r.EntryID = ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee,
		seller_income, status, hold_flags, release_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		r.EntryID, r.Listing.SellerID, typ, r.ID, buyer, r.Gross, r.Fee, r.Income, enum.EntryBooked, hold, r.ReleaseAt); err != nil {
		return err
	}
	return insertPlatformLedger(ctx, tx, enum.PAMarketingGift, r.Paid.Gift, r.EntryID)
}

// execer 是写库语句的最小接口：事务本身，或把语句排进管道批次的 batchExec。
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// batchExec 把语句排进 pgx.Batch，flush 时在事务里一次发送并逐条检查错误（任一失败整个事务回滚）。
type batchExec struct{ b pgx.Batch }

func (w *batchExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	w.b.Queue(sql, args...)
	return pgconn.CommandTag{}, nil
}

func (w *batchExec) flush(ctx context.Context, tx pgx.Tx) error {
	n := w.b.Len()
	if n == 0 {
		return nil
	}
	br := tx.SendBatch(ctx, &w.b)
	for i := 0; i < n; i++ {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	w.b = pgx.Batch{}
	return br.Close()
}

// statsKey / statsDelta：listing_stats_5m 的一个桶在本批里的累加量。
type statsKey struct {
	listing int64
	bucket  time.Time
}

type statsDelta struct {
	req, success, err429, estimated, meterDev int64
	inTok, outTok, gross                      int64
	ttft                                      bool  // 本批有带首字延迟的成功请求，需要重算该桶 P50 / P95
	tputTok, tputMs, tputN                    int64 // 输出吞吐样本：可见输出 token、生成耗时毫秒、条数
	tputBurst                                 int64 // 被当作伪流式丢弃的吞吐样本数
}

// TputMinOutTokens 是计入输出吞吐的最少可见输出 token（太短的回答几乎全是首字延迟，吞吐没有意义）。
const TputMinOutTokens = 20

// TputMaxTokPerSec 是单条吞吐样本的合理上限（token/s）。超过的多半是「上游整段生成完再一次性按 SSE 吐出」的伪流式
// （首个内容分片到结束只有几毫秒），不计入样本、单独记 tput_burst_n。目前公开可用的最快推理服务约 2000～3000 token/s，
// 取 5000 留余量；真流式不会碰到。
const TputMaxTokPerSec = 5000

// 吞吐样本判定结果。
const (
	tputNo    = iota // 不是样本（非流式、没首字时刻、断开、太短、计量偏差等）
	tputOK           // 计入样本
	tputBurst        // 伪流式：可见输出够、耗时却短到不合理，丢弃并单独计数
)

// tputSample 判断一条成功入账的记录能否作为输出吞吐样本：流式、有首字时刻、买家没中途断开、
// 本条计量没有超容差（deviation 为假）、平台计数的可见输出 m.MeterOut ≥ TputMinOutTokens、生成耗时（结束 − 首个内容分片，网关计时）> 0，
// 且速度不超过 TputMaxTokPerSec。
// 分子用平台自己数的可见输出（MeterOut：网关转给买家的正文 + 随流返回的推理，不含看不到的推理），不用上游报的 usage：
// 卖家改 usage 刷不高吞吐。没有公开分词器的模型 MeterOut 是平台按字符估算的，同一模型各卖家同一估算口径，仍可比。
func tputSample(m Meter, deviation bool) (tok, ms int64, kind int) {
	if !m.Stream || m.TTFTMs == nil || m.ClientDisconnected || m.StartedAt.IsZero() || m.EndedAt.IsZero() || m.MeterOut == nil || deviation {
		return 0, 0, tputNo
	}
	tok = *m.MeterOut
	ms = m.EndedAt.Sub(m.StartedAt).Milliseconds() - int64(*m.TTFTMs)
	if tok < TputMinOutTokens {
		return 0, 0, tputNo
	}
	// 生成耗时 ≤ 0 或快到不合理（tok ÷ 秒 > 上限，即 ms × 上限 < tok × 1000）都按伪流式处理
	if ms <= 0 || ms*TputMaxTokPerSec < tok*1000 {
		return 0, 0, tputBurst
	}
	return tok, ms, tputOK
}

// statsAcc 在一个入账事务里按桶累加，提交前一次性写入（压测优化：原来逐条 SAVEPOINT + UPSERT，
// 带首字延迟的还要逐条扫整个桶重算分位数，入账吞吐随桶内行数下降）。
type statsAcc map[statsKey]*statsDelta

// addStats 累加 listing_stats_5m（真实流量：探针、拦截不计），只记在内存里，由 flushStats 写库。
// 智能路由整组失败按 AttributedIDs 给每个归因到的挂牌各记一次失败（兜底归因时 ListingID 为空，只有这一处计入）。
func (s *Service) addStats(acc statsAcc, r *record) {
	m := r.Input.m
	if len(m.AttributedIDs) > 0 && !m.Probe && r.BillingState != enum.BillingCharged {
		if m.StatusCode == 400 || m.StatusCode == 413 || m.StatusCode == 403 {
			return
		}
		start := m.StartedAt
		if start.IsZero() {
			start = s.now()
		}
		for _, id := range m.AttributedIDs {
			k := statsKey{listing: id, bucket: start.UTC().Truncate(5 * time.Minute)}
			d := acc[k]
			if d == nil {
				d = &statsDelta{}
				acc[k] = d
			}
			d.req++
			if m.StatusCode == 429 {
				d.err429++
			}
		}
		return
	}
	if m.Probe || m.Blocked || m.ListingID == 0 {
		return
	}
	// 护栏出错按失败策略中断（content_check_unavailable，503）是平台审核服务的问题，不算卖家挂牌失败；
	// 内容安全命中而没计费的（兜底，正常输出命中都会计费）同样不算
	if r.BillingState != enum.BillingCharged && (m.ErrorCode == string(httpx.CodeContentCheckUnavailable) || m.SafetyBlocked != 0) {
		return
	}
	// req_n 不含买家侧错误（400、413、内容审核类 403），这些不反映挂牌质量（market 口径）
	if r.BillingState != enum.BillingCharged && (m.StatusCode == 400 || m.StatusCode == 413 || m.StatusCode == 403) {
		return
	}
	start := m.StartedAt
	if start.IsZero() {
		start = s.now()
	}
	k := statsKey{listing: m.ListingID, bucket: start.UTC().Truncate(5 * time.Minute)}
	d := acc[k]
	if d == nil {
		d = &statsDelta{}
		acc[k] = d
	}
	success := r.BillingState == enum.BillingCharged
	est := r.UsageSource == enum.UsageEstimated || r.UsageSource == enum.UsagePlatformEstimated
	d.req++
	if success {
		d.success++
		if est {
			d.estimated++
		}
		if m.TTFTMs != nil {
			d.ttft = true
		}
		switch tok, ms, kind := tputSample(m, r.Deviation); kind {
		case tputOK:
			d.tputTok += tok
			d.tputMs += ms
			d.tputN++
		case tputBurst:
			d.tputBurst++
		}
	}
	if m.StatusCode == 429 {
		d.err429++
	}
	if r.Deviation {
		d.meterDev++
	}
	d.inTok += r.Billed.InputTokens + r.Billed.CacheReadTokens + r.Billed.CacheWriteTokens
	d.outTok += r.Billed.OutputTokens
	d.gross += r.BuyerCost
}

// flushStats 把本批累加量写入 listing_stats_5m。按 (挂牌, 桶) 排序加锁，并发入账的事务之间不会死锁。
// 每个桶一个 SAVEPOINT：桶所在分区缺失时只丢这一桶的统计，不影响入账。
func (s *Service) flushStats(ctx context.Context, tx pgx.Tx, acc statsAcc) {
	keys := make([]statsKey, 0, len(acc))
	for k := range acc {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].listing != keys[j].listing {
			return keys[i].listing < keys[j].listing
		}
		return keys[i].bucket.Before(keys[j].bucket)
	})
	for _, k := range keys {
		d := acc[k]
		sp, err := tx.Begin(ctx)
		if err != nil {
			return
		}
		_, err = sp.Exec(ctx, `INSERT INTO listing_stats_5m (listing_id, bucket_start, req_n, success_n, err_429_n, in_tokens, out_tokens,
			gross_amount, estimated_n, meter_dev_n, tput_out_tokens, tput_gen_ms, tput_n, tput_burst_n)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (listing_id, bucket_start) DO UPDATE SET req_n = listing_stats_5m.req_n + EXCLUDED.req_n,
			  success_n = listing_stats_5m.success_n + EXCLUDED.success_n, err_429_n = listing_stats_5m.err_429_n + EXCLUDED.err_429_n,
			  in_tokens = listing_stats_5m.in_tokens + EXCLUDED.in_tokens, out_tokens = listing_stats_5m.out_tokens + EXCLUDED.out_tokens,
			  gross_amount = listing_stats_5m.gross_amount + EXCLUDED.gross_amount, estimated_n = listing_stats_5m.estimated_n + EXCLUDED.estimated_n,
			  meter_dev_n = listing_stats_5m.meter_dev_n + EXCLUDED.meter_dev_n,
			  tput_out_tokens = listing_stats_5m.tput_out_tokens + EXCLUDED.tput_out_tokens,
			  tput_gen_ms = listing_stats_5m.tput_gen_ms + EXCLUDED.tput_gen_ms, tput_n = listing_stats_5m.tput_n + EXCLUDED.tput_n,
			  tput_burst_n = listing_stats_5m.tput_burst_n + EXCLUDED.tput_burst_n`,
			k.listing, k.bucket, d.req, d.success, d.err429, d.inTok, d.outTok, d.gross, d.estimated, d.meterDev, d.tputTok, d.tputMs, d.tputN, d.tputBurst)
		if err == nil && d.ttft {
			// 首字延迟 P50 / P95 按桶内已入账的成功请求重算（本事务新写的行可见；每桶每批一次）
			_, err = sp.Exec(ctx, `UPDATE listing_stats_5m s SET ttft_p50_ms = q.p50, ttft_p95_ms = q.p95
				FROM (SELECT percentile_disc(0.5) WITHIN GROUP (ORDER BY ttft_ms) AS p50, percentile_disc(0.95) WITHIN GROUP (ORDER BY ttft_ms) AS p95
				        FROM usage_records WHERE listing_id = $1 AND request_time >= $2 AND request_time < $3 AND billing_state = 1 AND ttft_ms IS NOT NULL) q
				WHERE s.listing_id = $1 AND s.bucket_start = $2`, k.listing, k.bucket, k.bucket.Add(5*time.Minute))
		}
		if err != nil {
			s.log().Warn("billing: listing_stats_5m 累加失败", "listing", ids.Format(ids.Listing, k.listing), "err", err)
			_ = sp.Rollback(ctx)
			continue
		}
		_ = sp.Commit(ctx)
	}
}

// ---- 一个买家的一批入账 ----

// ingestResult 是一批入账的结果。
type ingestResult struct {
	Ingested  []*record
	Duplicate []billInput // 幂等键已存在（已入账），交给比对
	Unpriced  []billInput // 找不到挂牌或价格（进待补录、记差异）
}

// ingestGroup 在一个事务里为同一买家（或探针组，userID 为 probe 时不碰钱包）入账一批。
func (s *Service) ingestGroup(ctx context.Context, userID int64, probe bool, inputs []billInput) (*ingestResult, error) {
	var res *ingestResult
	prm := s.loadParams(ctx)
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		res = &ingestResult{}
		lk := newLookup(tx, prm)
		var err error
		var book *wallet.Book
		var startCash int64
		if !probe && userID != 0 {
			if book, err = wallet.Open(ctx, tx, userID); err != nil {
				return err
			}
			book.SetSyncThreshold(s.SyncThreshold)
			startCash = book.W.CashRefundable
		}
		batchID := ids.New()
		if book != nil {
			book.SetBatch(batchID, "")
		}
		var first, last time.Time
		charged := 0
		var selfBuys []*record
		stats := statsAcc{}
		quota := map[int64]int64{}      // Key → 本批累加的已用额度（提交前按 Key ID 顺序一次写入）
		var billed []string             // 本批入账或已入账（重复）的 call id：标记 request_meters.billed_at
		costedProj := map[int64]int64{} // 项目 → 本批写入且有费用的用量记录条数：给 billed_seq 加上
		var costedSynth []int64         // 同上，但项目由 SQL 按 Key 当前项目回退得出的合成补录（记录 ID）
		// 先算价（只读，挂牌、价格、费率按批缓存），再一条语句写全部幂等键，拿回本批真正抢到的 call id。
		priced := make([]*record, 0, len(inputs))
		for _, in := range inputs {
			r, err := s.price(ctx, lk, in)
			if errors.Is(err, ErrUnpriced) {
				res.Unpriced = append(res.Unpriced, in)
				continue
			}
			if err != nil {
				return err
			}
			priced = append(priced, r)
			billed = append(billed, r.CallID)
		}
		claimed := map[string]bool{}
		if len(billed) > 0 {
			rows, err := tx.Query(ctx, `INSERT INTO usage_ingest_keys (litellm_call_id) SELECT unnest($1::text[])
				ON CONFLICT DO NOTHING RETURNING litellm_call_id`, billed)
			if err != nil {
				return err
			}
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, id := range got {
				claimed[id] = true
			}
		}
		// 逐条写库的语句（用量记录、结算明细、营销费用）排进一个管道批次，循环结束后一次发送（原来每条 3 次往返）。
		wb := &batchExec{}
		var mismatches []*record
		var poUses []procurement.Usage // 平台采购挂牌的采购成本：与买家扣费同一事务记进预付台账
		for _, r := range priced {
			in := r.Input
			if !claimed[r.CallID] {
				res.Duplicate = append(res.Duplicate, in)
				continue
			}
			delete(claimed, r.CallID) // 同一批里重复出现的 call id，第二条按已入账处理
			if book != nil && r.BillingState == enum.BillingCharged && r.BuyerCost > 0 {
				paid, err := book.Charge(r.BuyerCost, r.Listing.SelfOperated)
				if err != nil {
					return err
				}
				r.Paid = paid
				r.Overdraft = in.m.Pinned && paid.CashRefundable > 0 && book.W.CashRefundable < 0
				charged++
				t := in.m.StartedAt
				if first.IsZero() || t.Before(first) {
					first = t
				}
				if e := in.m.EndedAt; e.After(last) {
					last = e
				}
			}
			if book != nil && r.EngineCost != nil {
				book.AddDrift(*r.EngineCost - r.BuyerCost)
			}
			if in.m.Superseded && r.BillingState != enum.BillingCharged {
				// 网关层重试里失败的中间尝试：只计质量统计，调用日志里由最终那次尝试的 attempts 体现
				s.addStats(stats, r)
				res.Ingested = append(res.Ingested, r)
				continue
			}
			if err := s.insertRecord(ctx, wb, r); err != nil {
				return err
			}
			if err := s.insertEntries(ctx, wb, r); err != nil {
				return err
			}
			if r.APIKeyID != nil && r.BuyerCost > 0 {
				quota[*r.APIKeyID] += r.BuyerCost
				if in.noMeter {
					costedSynth = append(costedSynth, r.ID)
				} else if in.m.ProjectID != 0 {
					costedProj[in.m.ProjectID]++
				}
			}
			s.addStats(stats, r)
			if r.POCost != nil {
				poUses = append(poUses, procurement.Usage{POID: r.POID, Cost: *r.POCost, Sale: r.BuyerCost, Records: 1})
			}
			mismatches = append(mismatches, r)
			if r.SelfPurchase && r.EntryID != 0 {
				selfBuys = append(selfBuys, r)
			}
			res.Ingested = append(res.Ingested, r)
		}
		if err := wb.flush(ctx, tx); err != nil {
			return err
		}
		if err := procurement.Consume(ctx, tx, batchID, poUses, s.now()); err != nil {
			return err
		}
		// 计量偏差风控事件按 (挂牌, 北京日) 去重并排序后写：并发入账的事务按同一顺序拿去重键，避免互相等待成死锁
		sort.SliceStable(mismatches, func(i, j int) bool { return mismatchKey(mismatches[i]) < mismatchKey(mismatches[j]) })
		var lastKey string
		for _, r := range mismatches {
			k := mismatchKey(r)
			if k == "" || k == lastKey {
				continue
			}
			lastKey = k
			if err := recordMeterMismatch(ctx, tx, r); err != nil {
				return err
			}
		}
		// 待补录：本批入账的、以及已经入账过（重复）的 call id 都删掉——后者是待补录写入与别处补录入账并发时留下的
		if len(billed) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM usage_pending WHERE call_id = ANY($1)`, billed); err != nil {
				return err
			}
		}
		if err := markMetersBilled(ctx, tx, billed, s.now()); err != nil {
			return err
		}
		keyIDs := make([]int64, 0, len(quota))
		for k := range quota {
			keyIDs = append(keyIDs, k)
		}
		sort.Slice(keyIDs, func(i, j int) bool { return keyIDs[i] < keyIDs[j] })
		for _, k := range keyIDs {
			if err := apikey.AddQuotaUsed(ctx, tx, k, money.Micros(quota[k])); err != nil {
				return err
			}
		}
		if err := bumpProjectBilled(ctx, tx, costedProj, costedSynth); err != nil {
			return err
		}
		s.flushStats(ctx, tx, stats)
		if book != nil {
			if charged > 0 {
				if last.IsZero() {
					last = first
				}
				book.SetBatchRemark(wallet.FormatBatchRemark(first, last, charged, clock.Shanghai))
			}
			if _, err := book.Commit(ctx); err != nil {
				return err
			}
			if startCash >= 0 && book.W.CashRefundable < 0 {
				// 余额被扣成负数即欠款，网关拦截其全部 Key
				day := s.now().In(clock.Shanghai).Format("2006-01-02")
				if _, err := notify.Send(ctx, tx, notify.Message{UserID: userID, Kind: notify.KindDebtBlocked, Title: "余额不足，已产生欠款",
					Body: fmt.Sprintf("充值余额已扣至 ¥%s（欠款），全部 Key 已暂停调用；充值后先抵扣欠款并自动恢复。",
						money.FormatYuan(money.Micros(book.W.Cash()), 2)), Target: "/wallet", DedupeKey: "debt:" + day}); err != nil {
					return err
				}
			}
			if err := recordOverspend(ctx, tx, userID, startCash, book.W.CashRefundable, prm.overspend, s.now()); err != nil {
				return err
			}
		}
		// 自买兜底：钱包提交后再冲正（settlement 会重新打开钱包行，按原支付来源退回）
		for _, r := range selfBuys {
			rev, err := s.settle().CreateReversal(ctx, tx, settlement.ReversalInput{EntryID: r.EntryID, Reason: enum.ReverseSelfPurchase,
				RefundBuyer: true, Remark: "自买兜底，全额退回"})
			if err != nil {
				return err
			}
			if err := insertPlatformLedger(ctx, tx, enum.PAMarketingGift, -r.Paid.Gift, rev.EntryID); err != nil {
				return err
			}
			// 自买风控事件（settlement 的需求：自买另调 risk.RecordSelfPurchase；同一请求 ID 去重）
			if err := risk.RecordSelfPurchase(ctx, tx, r.UserID, r.Listing.ID, r.CallID); err != nil {
				return err
			}
			if r.APIKeyID != nil {
				if err := apikey.AddQuotaUsed(ctx, tx, *r.APIKeyID, -money.Micros(r.BuyerCost)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	countMeterChecks(res.Ingested) // 提交之后再计，事务重试不会重复
	if !probe && userID != 0 && len(res.Ingested) > 0 {
		wallet.NotifyChanged(ctx, s.Redis, userID)
		if err := wallet.CheckAlert(ctx, s.DB, s.log(), userID); err != nil {
			s.log().Warn("billing: 余额预警检查失败", "user", ids.Format(ids.User, userID), "err", err)
		}
	}
	return res, nil
}

// markMetersBilled 在入账事务里标记网关用量记录已入账（入账轮询只扫 billed_at 为空的行）。
// 按 request_id 前缀走主键索引；只看回看范围内的分区。回调、对账来源的 call id 没有对应行时不更新任何行。
func markMetersBilled(ctx context.Context, tx pgx.Tx, callIDs []string, now time.Time) error {
	if len(callIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE request_meters SET billed_at = $3 WHERE request_id = ANY($1) AND created_at >= $2 AND billed_at IS NULL`,
		callIDs, now.Add(-MeterLookback-time.Hour), now)
	return err
}

// mismatchKey 是 recordMeterMismatch 的去重键（挂牌 ID 定宽 + 北京日），不需要记事件的返回空串。
func mismatchKey(r *record) string {
	if r.MeterState == nil || (*r.MeterState != enum.MeterRebilled && *r.MeterState != enum.MeterDeviationRaw) || r.Listing == nil || r.Input.m.Probe {
		return ""
	}
	return fmt.Sprintf("%020d:%s", r.Listing.ID, r.Input.m.StartedAt.In(clock.Shanghai).Format("2006-01-02"))
}

// recordMeterMismatch 在入账事务里为计量超容差的请求记风控事件 metering_mismatch（meter_state 偏差已改判 / 偏差未改判），
// 每个挂牌每个北京自然日一条（dedupe），证据带首个请求 ID。billing 不直接写 risk 的表，经 riskcore 写。
func recordMeterMismatch(ctx context.Context, tx pgx.Tx, r *record) error {
	if r.MeterState == nil || (*r.MeterState != enum.MeterRebilled && *r.MeterState != enum.MeterDeviationRaw) || r.Listing == nil || r.Input.m.Probe {
		return nil
	}
	day := r.Input.m.StartedAt.In(clock.Shanghai).Format("2006-01-02")
	lst := ids.Format(ids.Listing, r.Listing.ID)
	_, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: riskcore.RuleMeteringMismatch, SubjectType: enum.SubjectListing,
		SubjectID: r.Listing.ID, Action: enum.RiskRecordOnly, DedupeKey: lst + ":" + day,
		Evidence: meterMismatchEvidence(r, lst, day)})
	return err
}

// meterMismatchEvidence 是计量偏差风控事件的证据：带上本次扣除 / 计入的附加量与承担方式（O4，管理端事件详情展示）。
func meterMismatchEvidence(r *record, lst, day string) map[string]any {
	ev := map[string]any{"listing_id": lst, "day": day, "first_request_id": r.CallID, "meter_state": enum.MeterState(*r.MeterState).Code(),
		"overhead_tokens": r.OverheadTokens, "overhead_bearer": nil}
	if r.OverheadBearer != nil {
		ev["overhead_bearer"] = enum.OverheadBearer(*r.OverheadBearer).Code()
	}
	return ev
}

// recordOverspend 在入账事务里为超支（欠款 = −cash_refundable）超过 overspend_alert 的买家记风控告警 buyer_overspend。
// 只在本批让欠款增加且欠款超过阈值时记；每个买家每个北京自然日一条（dedupe），证据带当前欠款与阈值。
func recordOverspend(ctx context.Context, tx pgx.Tx, userID, before, after, threshold int64, now time.Time) error {
	if userID == 0 || threshold <= 0 || after >= 0 || after >= before || -after <= threshold {
		return nil
	}
	day := now.In(clock.Shanghai).Format("2006-01-02")
	usr := ids.Format(ids.User, userID)
	_, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleBuyerOverspend, SubjectType: enum.SubjectUser,
		SubjectID: userID, Action: enum.RiskAlert, DedupeKey: usr + ":" + day,
		Evidence: map[string]any{"user_id": usr, "day": day, "debt_micros": -after, "threshold_micros": threshold}})
	return err
}

type groupKey struct {
	user  int64
	probe bool
}

// ingest 按买家分组入账，返回全部结果；已入账的转比对，找不到价格的进待补录。
func (s *Service) ingest(ctx context.Context, inputs []billInput) (*ingestResult, error) {
	groups := map[groupKey][]billInput{}
	var keys []groupKey
	for _, in := range inputs {
		k := groupKey{user: in.m.UserID, probe: in.m.Probe}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], in)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].user < keys[j].user })
	all := &ingestResult{}
	var firstErr error
	par := s.Parallel
	if par <= 0 {
		par = 4
	}
	results := make([]*ingestResult, len(keys))
	errs := make([]error, len(keys))
	sem := make(chan struct{}, par)
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, k groupKey) {
			defer func() { <-sem; wg.Done() }()
			// 子 goroutine 的 panic 任务调度器的 recover 接不住，会让整个 worker 退出：这里转成本组的错误（事务已由 InTx 回滚）
			defer func() {
				if p := recover(); p != nil {
					errs[i] = fmt.Errorf("billing: 入账 panic: %v\n%s", p, debug.Stack())
				}
			}()
			results[i], errs[i] = s.ingestGroup(ctx, k.user, k.probe, groups[k])
		}(i, k)
	}
	wg.Wait()
	for i, k := range keys {
		if err := errs[i]; err != nil {
			if firstErr == nil {
				firstErr = err
			}
			s.log().Error("billing: 入账失败", "user", ids.Format(ids.User, k.user), "n", len(groups[k]), "err", err)
			continue
		}
		r := results[i]
		all.Ingested = append(all.Ingested, r.Ingested...)
		all.Duplicate = append(all.Duplicate, r.Duplicate...)
		all.Unpriced = append(all.Unpriced, r.Unpriced...)
	}
	for _, in := range all.Duplicate {
		if err := s.compareExisting(ctx, nil, eventFromInput(in)); err != nil {
			s.log().Warn("billing: 比对失败", "call_id", in.m.RequestID, "err", err)
		}
	}
	for _, in := range all.Unpriced {
		if err := s.parkUnpriced(ctx, in); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return all, firstErr
}

// parkUnpriced 把找不到挂牌或价格的请求放进待补录（下一轮重试），并记差异待人工处理。
func (s *Service) parkUnpriced(ctx context.Context, in billInput) error {
	meter, err := json.Marshal(in.m)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO usage_pending (call_id, user_id, meter, deadline, attempts, last_error)
		VALUES ($1, $2, $3, $4, 1, 'unpriced')
		ON CONFLICT (call_id) DO UPDATE SET attempts = usage_pending.attempts + 1, last_error = 'unpriced'`,
		in.m.RequestID, in.m.UserID, meter, s.now())
	if err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]any{"listing_id": formatListing(in.m.ListingID), "model_code": in.m.ModelCode,
		"started_at": in.m.StartedAt, "source": enum.UsageRecordSource(in.source)})
	var listing any
	if in.m.ListingID != 0 {
		listing = in.m.ListingID
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO reconcile_diffs (id, kind, litellm_call_id, listing_id, detail) VALUES ($1, 3, $2, $3, $4)
		ON CONFLICT (litellm_call_id, kind) DO NOTHING`, ids.New(), in.m.RequestID, listing, detail)
	return err
}

func formatListing(id int64) string {
	if id == 0 {
		return ""
	}
	return ids.Format(ids.Listing, id)
}

// SubmitMeters 接收网关的用量记录（gateway.meter_flush 落 request_meters 的同时调用；worker 进程）。
//
//	读到 usage 的、失败的、被拦截的：立即入账（失败与拦截只写调用日志，不计费）。
//	没读到 usage 但已向买家转发内容的：进待补录，按「回调 → SpendLogs → 平台估算」补录（deadline = 结束 + 对账窗口）。
//
// 幂等：同一 call id 只入账一次；重复提交的转去比对。
func (s *Service) SubmitMeters(ctx context.Context, meters []Meter) error {
	var now []billInput
	for _, m := range meters {
		if m.RequestID == "" {
			return errors.New("billing: Meter.RequestID 不能为空")
		}
		if needsPending(m) {
			if err := s.addPending(ctx, m); err != nil {
				return err
			}
			continue
		}
		now = append(now, fromGateway(m))
	}
	if len(now) == 0 {
		return nil
	}
	_, err := s.ingest(ctx, now)
	return err
}

// needsPending：没读到 usage、但应计费的进待补录——已向买家转发内容的；以及输出未通过内容安全检查被中断的
// （流式在第一段正文就命中时还没转发内容、也读不到末尾的 usage 块，但上游已经产生用量，
// 照样按「回调 → SpendLogs → 平台估算」补录后计费、卖家照常结算）。
func needsPending(m Meter) bool {
	return !m.Blocked && !m.UsageSeen && (m.ContentForwarded || m.SafetyBlocked == SafetyOutput)
}

func (s *Service) addPending(ctx context.Context, m Meter) error {
	var done bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM usage_ingest_keys WHERE litellm_call_id = $1)`, m.RequestID).Scan(&done); err != nil {
		return err
	}
	if done {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	end := m.EndedAt
	if end.IsZero() {
		end = s.now()
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO usage_pending (call_id, user_id, meter, deadline) VALUES ($1, $2, $3, $4)
		ON CONFLICT (call_id) DO NOTHING`, m.RequestID, m.UserID, b, end.Add(s.window()))
	return err
}

func deref0(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
