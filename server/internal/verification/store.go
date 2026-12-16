package verification

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/proxyaddr"
)

// listingCtx 是一次验真需要的挂牌、资产、目录信息（只读 asset、catalog、pricing 的表）。
type listingCtx struct {
	ID, AssetID, SellerID int64
	ModelCode             string
	UpstreamModel         string
	Protocol              int16
	SourceTag             int16
	Status                int16
	StatusChangedAt       time.Time
	PauseReason           string
	PausedBy              int16
	VerifyStatus          int16
	RPM                   int
	PriceID               *int64
	Prices                money.Prices
	BaseURL               string
	AssetVersionID        *int64
	AssetName             string
	ContextLength         *int
	Capabilities          map[string]bool
	CountMethod           int16
	Vendor                string
	ListedAt              *time.Time
	RefPriceIn            int64
	RefPriceOut           int64
	FloorRatioPPM         int64
	// 附加提示词：承担方式、生效值、基线；NULL = 未实测
	OverheadBearer   int16
	OverheadIn       *int64
	OverheadBaseline *int64
	// OverheadBaselineLegacy：基线是 升级前的旧口径（最短请求中位数），下一次实测只重新定基、不判明显变大
	OverheadBaselineLegacy bool
	// Pending 为真表示本次验真针对资产的待生效变更（报告的 asset_version_id = assets.pending_version_id，M3）：
	// BaseURL 与 Proxy 取待生效配置。
	Pending bool
	// Proxy 是本次验真流量所走的卖家出站代理（只有类型、主机、端口，不含凭证，User 只作「配了账号」标记）；nil = 不走代理
	Proxy *proxyaddr.Addr
	// ModelKind 是目录模型类型（enum.ModelChat / ModelEmbedding / ModelRerank）：向量、重排只跑 embed.go 的检测项
	ModelKind int16
	// Caps 是挂牌的能力声明与当前核实结果：V8 按卖家声明判定，结论写回 cap_*
	Caps caps.Raw
}

func (l *listingCtx) PublicID() string { return ids.Format(ids.Listing, l.ID) }

func loadListing(ctx context.Context, q db.Querier, listingID int64) (*listingCtx, error) {
	return loadListingFor(ctx, q, listingID, nil)
}

// loadListingFor 读挂牌、资产与目录；versionID 是报告的资产版本：等于资产的 pending_version_id 时按待生效配置
// （待生效地址；换代理取待生效代理、「去掉代理」为不走代理，换 Key / 换地址沿用正式代理），否则按正式配置（M3）。
func loadListingFor(ctx context.Context, q db.Querier, listingID int64, versionID *int64) (*listingCtx, error) {
	l := &listingCtx{}
	var capb []byte
	var pin, pout, pcr, pcw *int64
	var pendingVID *int64
	var pendingKind *int16
	var pendingBase *string
	var pxScheme, ppxScheme *int16
	var pxHost, ppxHost *string
	var pxPort, ppxPort *int
	var pxUser, ppxUser, ppxClear bool
	err := q.QueryRow(ctx, `
		SELECT l.id, l.asset_id, l.seller_id, l.model_code, l.upstream_model, l.protocol, l.source_tag, l.status,l.status_changed_at,
		       COALESCE(l.pause_reason, ''), COALESCE(l.paused_by, 0), l.verify_status, l.rpm_limit, l.current_price_id,
		       p.price_in, p.price_out, p.price_cache_read, p.price_cache_write,
		       a.base_url, a.current_version_id, a.name,
		       m.context_length, m.capabilities, m.count_method, m.vendor, l.listed_at, m.ref_price_in, m.ref_price_out, m.floor_ratio_ppm,
		       l.overhead_bearer, l.overhead_in_tokens, l.overhead_baseline_tokens, l.overhead_baseline_legacy,
		       a.pending_version_id, a.pending_kind, a.pending_base_url,
		       a.proxy_scheme, a.proxy_host, a.proxy_port, a.proxy_user_set,
		       a.pending_proxy_scheme, a.pending_proxy_host, a.pending_proxy_port, a.pending_proxy_user_set, a.pending_proxy_clear,
		       m.kind
		  FROM listings l
		  JOIN assets a ON a.id = l.asset_id
		  JOIN models_catalog m ON m.model_code = l.model_code
		  LEFT JOIN listing_prices p ON p.id = l.current_price_id
		 WHERE l.id = $1`, listingID).Scan(
		&l.ID, &l.AssetID, &l.SellerID, &l.ModelCode, &l.UpstreamModel, &l.Protocol, &l.SourceTag, &l.Status, &l.StatusChangedAt,
		&l.PauseReason, &l.PausedBy, &l.VerifyStatus, &l.RPM, &l.PriceID,
		&pin, &pout, &pcr, &pcw,
		&l.BaseURL, &l.AssetVersionID, &l.AssetName,
		&l.ContextLength, &capb, &l.CountMethod, &l.Vendor, &l.ListedAt, &l.RefPriceIn, &l.RefPriceOut, &l.FloorRatioPPM,
		&l.OverheadBearer, &l.OverheadIn, &l.OverheadBaseline, &l.OverheadBaselineLegacy,
		&pendingVID, &pendingKind, &pendingBase,
		&pxScheme, &pxHost, &pxPort, &pxUser,
		&ppxScheme, &ppxHost, &ppxPort, &ppxUser, &ppxClear, &l.ModelKind)
	if err != nil {
		return nil, err
	}
	l.Proxy = proxyOf(pxScheme, pxHost, pxPort, pxUser)
	if versionID != nil && pendingVID != nil && *versionID == *pendingVID {
		l.Pending = true
		if pendingBase != nil {
			l.BaseURL = *pendingBase
		}
		if pendingKind != nil && *pendingKind == enum.ReviewProxyChange {
			l.Proxy = nil
			if !ppxClear {
				l.Proxy = proxyOf(ppxScheme, ppxHost, ppxPort, ppxUser)
			}
		}
	}
	if pin != nil {
		l.Prices = money.Prices{In: money.UnitPrice(*pin), Out: money.UnitPrice(*pout), CacheRead: money.UnitPrice(*pcr), CacheWrite: money.UnitPrice(*pcw)}
	}
	l.Capabilities = map[string]bool{}
	if len(capb) > 0 {
		_ = json.Unmarshal(capb, &l.Capabilities)
	}
	// 挂牌能力声明（单独读，不动上面的大查询）
	if err := q.QueryRow(ctx, `SELECT `+caps.Cols+` FROM listings l WHERE l.id = $1`, listingID).Scan(l.Caps.Dest()...); err != nil {
		return nil, err
	}
	return l, nil
}

// proxyOf 由明文代理列构造不含凭证的地址；列为空返回 nil。
func proxyOf(scheme *int16, host *string, port *int, user bool) *proxyaddr.Addr {
	if scheme == nil || host == nil || port == nil {
		return nil
	}
	a := &proxyaddr.Addr{Scheme: proxyaddr.Scheme(*scheme), Host: *host, Port: *port}
	if user {
		a.User = "-" // 只作「配了账号」标记（String() 带 (auth)），不是真实用户名
	}
	return a
}

// reportRow 是 verification_reports 的一行（收尾和接口用）。
type reportRow struct {
	ID              int64
	ListingID       int64
	AssetVersionID  *int64
	Trigger         int16
	Scope           Scope
	State           State
	Verdict         *int16
	GrayFlag        bool
	Suspicion       *int32
	QuestionSet     *string
	BaselineVersion *string
	EvidenceKey     *string
	TTFTMs          *int32
	TPS             *int32
	DurationMs      *int32
	ProbeCalls      int32
	CostMicros      int64
	TokensUsed      int64
	RequestedByType int16
	RequestedBy     *int64
	RetestOf        *int64
	ErrorCode       *string
	Note            *string
	Decision        *int16
	DecisionNote    *string
	DecidedBy       *int64
	DecidedAt       *time.Time
	Attempts        int32
	NotBefore       time.Time
	ChannelAt       *time.Time
	StartedAt       time.Time
	FinishedAt      *time.Time
	CreatedAt       time.Time
	Items           Items
}

const reportCols = `r.id, r.listing_id, r.asset_version_id, r.trigger, r.scope, r.state, r.verdict, r.gray_flag, r.suspicion_score,
	r.question_set_version, r.baseline_version, r.evidence_key, r.ttft_ms, r.tokens_per_sec, r.duration_ms, r.probe_calls, r.cost_amount,
	r.tokens_used, r.requested_by_type, r.requested_by, r.retest_of, r.error_code, r.note, r.decision, r.decision_note, r.decided_by,
	r.decided_at, r.attempts, r.not_before, r.channel_at, r.started_at, r.finished_at, r.created_at, r.items`

func scanReport(row pgx.Row) (*reportRow, error) {
	r := &reportRow{}
	var items []byte
	err := row.Scan(&r.ID, &r.ListingID, &r.AssetVersionID, &r.Trigger, &r.Scope, &r.State, &r.Verdict, &r.GrayFlag, &r.Suspicion,
		&r.QuestionSet, &r.BaselineVersion, &r.EvidenceKey, &r.TTFTMs, &r.TPS, &r.DurationMs, &r.ProbeCalls, &r.CostMicros,
		&r.TokensUsed, &r.RequestedByType, &r.RequestedBy, &r.RetestOf, &r.ErrorCode, &r.Note, &r.Decision, &r.DecisionNote, &r.DecidedBy,
		&r.DecidedAt, &r.Attempts, &r.NotBefore, &r.ChannelAt, &r.StartedAt, &r.FinishedAt, &r.CreatedAt, &items)
	if err != nil {
		return nil, err
	}
	if len(items) > 2 {
		_ = json.Unmarshal(items, &r.Items)
	}
	if r.Items.Groups == nil {
		r.Items = *newItems(groupsOf(scopeChecks(r.Scope, false, false)), false)
	}
	return r, nil
}

func getReport(ctx context.Context, q db.Querier, id int64) (*reportRow, error) {
	return scanReport(q.QueryRow(ctx, `SELECT `+reportCols+` FROM verification_reports r WHERE r.id = $1`, id))
}

// ErrActive 表示该 listing 已有排队或执行中的验真。
var ErrActive = errors.New("verification: 该挂牌已有进行中的验真")

// StartInput 是创建一次验真的参数。
type StartInput struct {
	ListingID       int64
	AssetVersionID  int64 // 0 表示取资产当前版本
	Trigger         int16 // enum.Trigger*
	Scope           Scope
	RequestedByType int16 // enum.Actor*；0 = 系统
	RequestedBy     int64
	NotBefore       time.Time // 零值 = 立即
	RetestOf        int64
	Note            string
	// ReplaceQueuedSampling 为真时，排队中（未开始）的例行抽检被取消让位（卖家申请、运营手动）
	ReplaceQueuedSampling bool
}

// Start 创建一份排队中的验真报告（同一事务里调用者可以同时改自己的业务状态）。q 传事务。
// 验真 deployment 由 probe 在开始执行前请求 worker 注册（outbox deployment.upsert，object v_lst_…，版本 = 报告 ID），
// 结束后入队删除；调用方不需要自己注册。
func Start(ctx context.Context, q db.Querier, in StartInput) (int64, error) {
	if in.ListingID == 0 || in.Trigger == 0 {
		return 0, errors.New("verification: listing 与 trigger 必填")
	}
	if in.Scope == 0 {
		in.Scope = ScopeFull
	}
	if in.RequestedByType == 0 {
		in.RequestedByType = enum.ActorSystem
	}
	if in.ReplaceQueuedSampling {
		if _, err := q.Exec(ctx, `
			UPDATE verification_reports SET state = $2, error_code = 'superseded', finished_at = now()
			 WHERE listing_id = $1 AND state = $3 AND trigger = $4 AND requested_by_type = $5 AND channel_at IS NULL`,
			in.ListingID, StateCancelled, StateQueued, enum.TriggerSample, enum.ActorSystem); err != nil {
			return 0, err
		}
	}
	id := ids.New()
	var asv any
	if in.AssetVersionID != 0 {
		asv = in.AssetVersionID
	}
	nb := in.NotBefore
	if nb.IsZero() {
		nb = time.Now()
	}
	var retest, by, note any
	if in.RetestOf != 0 {
		retest = in.RetestOf
	}
	if in.RequestedBy != 0 {
		by = in.RequestedBy
	}
	if in.Note != "" {
		note = in.Note
	}
	items, _ := json.Marshal(newItems(groupsOf(scopeChecks(in.Scope, false, true)), false))
	// 撞「同一挂牌只能有一份进行中的验真」时用 ON CONFLICT DO NOTHING 返回 ErrActive，不让语句报错：
	// PostgreSQL 里事务中任何一条语句报错整笔事务就作废了，调用方拿到 ErrActive 后还要在同一事务里继续写（顺延、审计等）。
	tag, err := q.Exec(ctx, `
		INSERT INTO verification_reports (id, listing_id, asset_version_id, trigger, items, state, scope, requested_by_type, requested_by,
		                                  retest_of, not_before, note, started_at,recovery_reason)
		SELECT $1, l.id, COALESCE($3, a.current_version_id), $4, $5, $6, $7, $8, $9, $10, $11, $12, $11,l.pause_reason
		  FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $2
		ON CONFLICT (listing_id) WHERE state IN (1, 2) DO NOTHING`,
		id, in.ListingID, asv, in.Trigger, items, StateQueued, in.Scope, in.RequestedByType, by, retest, nb, note)
	if db.IsUniqueViolation(err, "verification_reports_active_uq") {
		return 0, ErrActive
	}
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		var active bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM verification_reports WHERE listing_id = $1 AND state IN (1, 2))`, in.ListingID).Scan(&active); err != nil {
			return 0, err
		}
		if active {
			return 0, ErrActive
		}
		return 0, errors.New("verification: 挂牌不存在")
	}
	return id, nil
}

// ---- 验真通道：验真 deployment 的注册与删除（worker 的 asset 处理函数执行，payload verify=true）----

// ChannelStatus 是验真 deployment 的就绪状态。
type ChannelStatus int

const (
	ChannelPending ChannelStatus = iota
	ChannelReady
	ChannelFailed
)

// Channel 管理验真 deployment。
type Channel interface {
	Request(ctx context.Context, q db.Querier, listingID, reportID int64) error
	Status(ctx context.Context, q db.Querier, listingID, reportID int64) (ChannelStatus, error)
	Release(ctx context.Context, q db.Querier, listingID, reportID int64) error
}

// OutboxChannel 经 outbox 请求 worker 注册 / 删除验真 deployment。
// 对象 ID 用 engine.VerifyDeploymentID（v_lst_…），与正式 deployment（lst_…）分开串行，版本号 = 报告 ID（时间有序）。
type OutboxChannel struct{}

func verifyPayload(listingID, reportID int64) []byte {
	b, _ := json.Marshal(map[string]any{"verify": true, "listing_id": ids.Format(ids.Listing, listingID), "report_id": ids.Format(ids.VerifyReport, reportID)})
	return b
}

// Request 入队 deployment.upsert（verify=true）。
func (OutboxChannel) Request(ctx context.Context, q db.Querier, listingID, reportID int64) error {
	_, err := outbox.Enqueue(ctx, q, outbox.Task{Kind: outbox.KindDeploymentUpsert, ObjectID: engine.VerifyDeploymentID(ids.Format(ids.Listing, listingID)),
		ObjectVersion: reportID, Payload: verifyPayload(listingID, reportID)})
	return err
}

// Status 读 outbox 任务的状态。
func (OutboxChannel) Status(ctx context.Context, q db.Querier, listingID, reportID int64) (ChannelStatus, error) {
	var st int16
	err := q.QueryRow(ctx, `SELECT status FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2 AND object_version = $3`,
		outbox.KindDeploymentUpsert, engine.VerifyDeploymentID(ids.Format(ids.Listing, listingID)), reportID).Scan(&st)
	if db.IsNoRows(err) {
		return ChannelPending, nil
	}
	if err != nil {
		return ChannelPending, err
	}
	switch st {
	case enum.SyncSucceeded:
		return ChannelReady, nil
	case enum.SyncFailed, enum.SyncAbandoned:
		return ChannelFailed, nil
	}
	return ChannelPending, nil
}

// Release 入队 deployment.delete（verify=true）。
func (OutboxChannel) Release(ctx context.Context, q db.Querier, listingID, reportID int64) error {
	_, err := outbox.Enqueue(ctx, q, outbox.Task{Kind: outbox.KindDeploymentDelete, ObjectID: engine.VerifyDeploymentID(ids.Format(ids.Listing, listingID)),
		ObjectVersion: reportID, Payload: verifyPayload(listingID, reportID)})
	return err
}

// ---- 探针调用明细 ----

type probeCall struct {
	LivenessEpoch       *time.Time
	ListingID, SellerID int64
	ReportID            int64
	SelfTestID          int64
	Purpose             int16
	Check               string
	ViaEngine           bool
	Stream              bool
	Res                 ProbeResult
	PriceID             *int64
	Cost                money.Micros
	Settle              bool
	// OverheadTokens 是本次应扣除的附加量（F2）：Res.Usage 存上游原始值，Cost 已按扣除后的 usage 计
	OverheadTokens int64
	// OverheadObserved 是 V17 与探活的附加量原始观测（上游输入总量 − 平台计数，不封顶）；其他检测项为 nil
	OverheadObserved *int64
}

// SellerBorneAgreementVersion 是把验真费用改为卖家承担的卖家协议版本：
// 该版本生效（agreements.effective_from 已到）之后发出的探针不再按挂牌价结给卖家（settle = false），
// 探针经卖家上游发出，上游费用由卖家自行承担；生效之前仍按旧条款结算。版本不在库里时照旧条款。
const SellerBorneAgreementVersion = "2026-11-24"

func insertProbeCall(ctx context.Context, q db.Querier, c probeCall) error {
	var rep, st any
	if c.ReportID != 0 {
		rep = c.ReportID
	}
	if c.SelfTestID != 0 {
		st = c.SelfTestID
	}
	var status, ttft any
	if c.Res.Status != 0 {
		status = c.Res.Status
	}
	if c.Res.TTFT > 0 {
		ttft = c.Res.TTFT.Milliseconds()
	}
	var ecost any
	if c.Res.HasCost {
		ecost = int64(c.Res.EngineCost)
	}
	var reason, respID any
	if c.Res.Reason != "" {
		reason = c.Res.Reason
	}
	if c.Res.RespID != "" {
		respID = c.Res.RespID
	}
	u := c.Res.Usage
	_, err := q.Exec(ctx, `
		INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, report_id, self_test_id, purpose, check_code, via_engine, stream,
			status_code, success, error_code, response_id, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, price_id, cost_micros,
			engine_cost_micros, settle, ttft_ms, duration_ms, overhead_tokens, overhead_observed,liveness_epoch)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21,
			$22 AND NOT EXISTS (SELECT 1 FROM agreements WHERE kind = $27 AND version = $28 AND effective_from <= now()),
			$23, $24, $25, $26,$29)
		ON CONFLICT (call_id) DO NOTHING`,
		ids.New(), c.Res.CallID, c.ListingID, c.SellerID, rep, st, c.Purpose, c.Check, c.ViaEngine, c.Stream,
		status, c.Res.OK, reason, respID, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, c.PriceID, int64(c.Cost),
		ecost, c.Settle, ttft, c.Res.Duration.Milliseconds(), max(c.OverheadTokens, 0), c.OverheadObserved, enum.AgreementSeller, SellerBorneAgreementVersion, c.LivenessEpoch)
	return err
}

// routineSpendToday 是该 listing 今天（北京日期）例行探针（抽检、探活）的费用合计（probe_daily_budget）。
func routineSpendToday(ctx context.Context, q db.Querier, listingID int64, now time.Time) (money.Micros, error) {
	day := beijingDayStart(now)
	var sum int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(cost_micros), 0) FROM verification_probe_calls
		WHERE listing_id = $1 AND created_at >= $2 AND purpose IN ($3, $4)`, listingID, day, PurposeSampling, PurposeLiveness).Scan(&sum)
	return money.Micros(sum), err
}

// ProbeCall 是给结算侧的探针调用（按挂牌价生成 type=probe 的结算明细、服务费率 0、平台承担）。
type ProbeCall struct {
	ID          int64
	CallID      string
	ListingID   int64
	SellerID    int64
	ReportID    *int64
	Tokens      money.Tokens
	PriceID     *int64
	Cost        money.Micros
	EngineCost  *money.Micros
	Stream      bool
	Success     bool
	CreatedAt   time.Time
	DurationMs  int64
	ViaEngine   bool
	CheckCode   string
	PurposeCode int16
	// OverheadTokens 是本次探针应扣除的附加量（F2）：Tokens 存上游原始值，
	// billing 入账时把它作为强制扣减量（两种承担方式都扣），扣减只在 billing 做一次。
	OverheadTokens int64
}

// ProbeCallsAfter 按 (created_at, id) 游标返回需要结算的探针调用（settle = true、cost > 0）。
// settlement / billing 用它生成探针的 usage_records（billing_state = 平台承担）和 settlement_entries（type = probe），
// 以 call_id 幂等（README「跨模块需求」）。
func ProbeCallsAfter(ctx context.Context, q db.Querier, afterTime time.Time, afterID int64, limit int) ([]ProbeCall, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := q.Query(ctx, `
		SELECT id, call_id, listing_id, seller_id, report_id, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens,
		       price_id, cost_micros, engine_cost_micros, stream, success, created_at, COALESCE(duration_ms, 0), via_engine, check_code, purpose,
		       overhead_tokens
		  FROM verification_probe_calls
		 WHERE settle AND cost_micros > 0 AND (created_at, id) > ($1, $2)
		 ORDER BY created_at, id LIMIT $3`, afterTime, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProbeCall
	for rows.Next() {
		var c ProbeCall
		var cost int64
		var ec *int64
		if err := rows.Scan(&c.ID, &c.CallID, &c.ListingID, &c.SellerID, &c.ReportID, &c.Tokens.In, &c.Tokens.Out, &c.Tokens.CacheRead,
			&c.Tokens.CacheWrite, &c.PriceID, &cost, &ec, &c.Stream, &c.Success, &c.CreatedAt, &c.DurationMs, &c.ViaEngine, &c.CheckCode, &c.PurposeCode,
			&c.OverheadTokens); err != nil {
			return nil, err
		}
		c.Cost = money.Micros(cost)
		if ec != nil {
			m := money.Micros(*ec)
			c.EngineCost = &m
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
