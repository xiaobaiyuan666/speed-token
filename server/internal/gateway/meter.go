package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
)

// Meter 是一条网关用量记录（request_meters 一行）：只有数字和标识，没有正文。
type Meter struct {
	// 只供当前网关判断本地响应大小上限，不进入计量队列或数据库。
	responseLimit bool
	RequestID     string `json:"request_id"`      // 本次尝试的 litellm_call_id
	BaseRequestID string `json:"base_request_id"` // 买家可见的请求 ID
	Attempt       int    `json:"attempt"`
	UserID        int64  `json:"user_id"`
	APIKeyID      int64  `json:"api_key_id"`
	ClientIP      string `json:"client_ip,omitempty"`
	ListingID     int64  `json:"listing_id,omitempty"` // 响应头 x-litellm-model-id；没有为 0
	ModelCode     string `json:"model_code"`
	CallType      int16  `json:"call_type"`
	IsStream      bool   `json:"is_stream"`
	InCount       *int64 `json:"in_count,omitempty"` // count_skipped 时是跳过前已计入的部分计数（文本部分，下限；F1）
	OutCount      *int64 `json:"out_count,omitempty"`
	// OutReasoning 是 OutCount 里可见推理（reasoning_content、thinking）的部分；nil = 没有可见推理
	OutReasoning *int64 `json:"out_reasoning,omitempty"`
	CountMethod  int16  `json:"count_method,omitempty"`
	CountSkipped bool   `json:"count_skipped"`
	// 该侧平台计数没有校准（模型拟合误差超容差、样本不足，或请求里没拟合的内容占比超上限）：交叉校验对该侧只记录
	InUncalibrated    bool      `json:"in_uncalibrated,omitempty"`
	OutUncalibrated   bool      `json:"out_uncalibrated,omitempty"`
	UsageSeen         bool      `json:"usage_seen"`
	UpstreamIn        *int64    `json:"upstream_in,omitempty"` // 不含缓存
	UpstreamOut       *int64    `json:"upstream_out,omitempty"`
	UpstreamCacheRead *int64    `json:"upstream_cache_read,omitempty"`
	UpstreamCacheWrt  *int64    `json:"upstream_cache_write,omitempty"`
	UpstreamReasoning *int64    `json:"upstream_reasoning,omitempty"`
	EngineCostRaw     string    `json:"engine_cost_raw,omitempty"`
	ContentForwarded  bool      `json:"content_forwarded"`
	ClientDisconnect  bool      `json:"client_disconnected"`
	StatusCode        int       `json:"status_code"`
	ErrorCode         string    `json:"error_code,omitempty"`
	StartedAt         time.Time `json:"started_at"`
	EndedAt           time.Time `json:"ended_at"`
	TTFTMs            *int64    `json:"ttft_ms,omitempty"`
	// 工具调用格式校验（toolcheck.go）：请求是否带工具、响应里的工具调用数与其中不合格数（被截断的响应两个数都记 0）
	HasTools     bool  `json:"has_tools,omitempty"`
	ToolCallsN   int16 `json:"tool_calls_n,omitempty"`
	ToolCallsBad int16 `json:"tool_calls_bad,omitempty"`
	// 结构化输出校验结果（0 不适用或不计入，1 合格，2 不合格）
	JSONOut           int16         `json:"json_out,omitempty"`
	Pinned            bool          `json:"pinned"`
	RouteReceipt      *routeReceipt `json:"route_receipt,omitempty"`
	Restricted        bool          `json:"restricted"`
	ProtocolConverted bool          `json:"protocol_converted"`
	MaxTokensCapped   *int64        `json:"max_tokens_capped,omitempty"`
	// 附加提示词快照：请求时实际命中挂牌的生效附加量与承担方式。billing、quality 一律读这份快照，
	// 不读挂牌当前值（入账延迟期间遇到复测更新也不会用错值）。没有命中挂牌时为空。
	OverheadIn     *int64 `json:"overhead_in,omitempty"`
	OverheadMinIn  *int64 `json:"overhead_min_in,omitempty"` // 生效分布 min 的快照（输入侧没校准时 seller 扣减下限）
	OverheadBearer int16  `json:"overhead_bearer,omitempty"`
	// 智能路由整组失败：组内选路（网关不定向）时引擎回了 429 / 5xx、且没带 x-litellm-model-id，网关不知道引擎试了哪些挂牌。
	// 入账时按引擎的失败回调（带 model_id）归因，拿不到再归到 FallbackListingID（网关候选里的首选挂牌）。
	GroupFailed       bool  `json:"group_failed,omitempty"`
	FallbackListingID int64 `json:"fallback_listing_id,omitempty"`
	// 买家追踪号（X-Request-Id）与用量标签（X-ST-Tag / 请求体 user），清洗后的值；空 = 没带
	ClientRequestID string `json:"client_request_id,omitempty"`
	UsageTag        string `json:"usage_tag,omitempty"`
	// 请求时 Key 所属的项目（api_keys.project_id）；0 = 未分组
	ProjectID int64 `json:"project_id,omitempty"`
	// SafetyBlocked 是内容安全命中：SafetyNone / SafetyInput（不转发、不计费）/ SafetyOutput（中断，按实际用量计费）。
	// 只是标记，不带任何正文与标签（正文只以密文进 content_hits）。
	SafetyBlocked int16 `json:"safety_blocked,omitempty"`
}

// 每次尝试都带上原始选择，最后一次计量单独到达时仍能说明成交依据。
// 授权只针对指定报价。模型回退由 Key 的备用模型设置决定。
type routeReceipt struct {
	RequestedModel   string `json:"requested_model_code"`
	RequestedListing string `json:"requested_listing_short_code,omitempty"`
	FallbackAllowed  *bool  `json:"fallback_allowed,omitempty"`
	FallbackReason   string `json:"fallback_reason,omitempty"`
}

// Meter.SafetyBlocked 的取值（request_meters.safety_blocked）。
const (
	SafetyNone   int16 = 0
	SafetyInput  int16 = 1
	SafetyOutput int16 = 2
)

// snapOverhead 把命中挂牌的附加量与承担方式写进用量记录（快照时点 = 请求时）。
func snapOverhead(m *Meter, l *Listing) {
	v := max(l.OverheadIn, 0)
	m.OverheadIn = &v
	mn := min(max(l.OverheadMin, 0), v)
	m.OverheadMinIn = &mn
	m.OverheadBearer = l.OverheadBearer
	if m.OverheadBearer == 0 {
		m.OverheadBearer = enum.OverheadSeller
	}
}

func i64(v int64) *int64 { return &v }

// meterStream 是网关用量记录的 Redis 流（网关先写 Redis 流，worker 批量落表）。
var meterStream = redisx.Key("gw", "meters")

const (
	meterGroup    = "meter_flush"
	meterMaxLen   = 2_000_000
	meterBatch    = 500
	meterClaimIdl = 30 * time.Second
)

type meterSink struct {
	db  *pgxpool.Pool
	rdb *redis.Client
	log *slog.Logger
}

// Publish 写一条用量记录：先写 Redis 流；Redis 写失败时直接落表（落表也失败只能记错误日志，由回调与 SpendLogs 补录，4.3）。
func (s *meterSink) Publish(ctx context.Context, m *Meter) {
	b, err := json.Marshal(m)
	if err != nil {
		s.log.Error("gateway: meter encode", "err", err)
		return
	}
	if s.rdb != nil {
		err = s.rdb.XAdd(ctx, &redis.XAddArgs{Stream: meterStream, MaxLen: meterMaxLen, Approx: true, Values: map[string]any{"m": b}}).Err()
		if err == nil {
			return
		}
		s.log.Warn("gateway: meter stream unavailable, writing to db", "request_id", m.RequestID, "err", err)
	}
	if s.db == nil {
		return
	}
	if err := insertMeters(ctx, s.db, []*Meter{m}); err != nil {
		s.log.Error("gateway: meter lost", "request_id", m.RequestID, "err", err)
	}
}

// insertMeters 批量落表；(request_id, created_at) 重复的跳过（流的重复投递）。created_at = started_at。
func insertMeters(ctx context.Context, q interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}, ms []*Meter) error {
	if len(ms) == 0 {
		return nil
	}
	b := &pgx.Batch{}
	for _, m := range ms {
		var listing any
		if m.ListingID != 0 {
			listing = m.ListingID
		}
		var cm any
		if m.CountMethod != 0 {
			cm = m.CountMethod
		}
		var ip any
		if m.ClientIP != "" {
			ip = m.ClientIP
		}
		var errCode any
		if m.ErrorCode != "" {
			errCode = m.ErrorCode
		}
		var cost any
		if m.EngineCostRaw != "" {
			cost = m.EngineCostRaw
		}
		var userID, keyID any
		if m.UserID != 0 {
			userID = m.UserID
		}
		if m.APIKeyID != 0 {
			keyID = m.APIKeyID
		}
		var capped any
		if m.MaxTokensCapped != nil {
			capped = *m.MaxTokensCapped
		}
		started := m.StartedAt.UTC()
		b.Queue(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, count_method, count_skipped,
				upstream_in, upstream_out, created_at, call_type, is_stream, usage_seen, upstream_cache_read, upstream_cache_write,
				upstream_reasoning, engine_cost_raw, content_forwarded, client_disconnected, status_code, started_at, ended_at, ttft_ms,
				user_id, api_key_id, client_ip, base_request_id, attempt, pinned, restricted, protocol_converted, max_tokens_capped, error_code,
				overhead_in, overhead_bearer, in_uncalibrated, out_uncalibrated, group_failed, fallback_listing_id, overhead_min_in, out_reasoning,
				client_request_id, usage_tag, project_id, safety_blocked, has_tools, tool_calls_n, tool_calls_bad, json_out, route_receipt)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44,$45,$46,$47,$48,$49,$50)
			ON CONFLICT (request_id, created_at) DO NOTHING`,
			m.RequestID, listing, truncate(m.ModelCode, 200), m.InCount, m.OutCount, cm, m.CountSkipped,
			m.UpstreamIn, m.UpstreamOut, started, nonZero16(m.CallType), m.IsStream, m.UsageSeen, m.UpstreamCacheRead, m.UpstreamCacheWrt,
			m.UpstreamReasoning, cost, m.ContentForwarded, m.ClientDisconnect, nonZeroInt(m.StatusCode), started, m.EndedAt.UTC(), m.TTFTMs,
			userID, keyID, ip, m.BaseRequestID, m.Attempt, m.Pinned, m.Restricted, m.ProtocolConverted, capped, errCode,
			m.OverheadIn, nonZero16(m.OverheadBearer), m.InUncalibrated, m.OutUncalibrated, m.GroupFailed, nonZero64(m.FallbackListingID), m.OverheadMinIn, m.OutReasoning,
			nullText(m.ClientRequestID), nullText(m.UsageTag), nonZero64(m.ProjectID), m.SafetyBlocked, m.HasTools, m.ToolCallsN, m.ToolCallsBad, m.JSONOut, m.RouteReceipt)
	}
	br := q.SendBatch(ctx, b)
	defer br.Close()
	for range ms {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// nullText 空串写 NULL（追踪号、标签没带时为空）。
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonZero16(v int16) any {
	if v == 0 {
		return nil
	}
	return v
}

func nonZero64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nonZeroInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---- gateway.meter_flush ----

// FlushMeters 从 Redis 流领取一批用量记录落表并确认（worker 每 2 秒一次）。返回落表条数。
// 消费组语义：落表成功才 XACK；进程崩溃留下的待确认消息在空闲 30 秒后由下一次执行认领重放（落表按主键去重）。
func FlushMeters(ctx context.Context, pool *pgxpool.Pool, rdb *redis.Client, consumer string) (int, error) {
	if rdb == nil {
		return 0, nil
	}
	if err := rdb.XGroupCreateMkStream(ctx, meterStream, meterGroup, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return 0, err
	}
	total := 0
	// 先认领别的消费者遗留的
	claimed, _, err := rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{Stream: meterStream, Group: meterGroup, Consumer: consumer,
		MinIdle: meterClaimIdl, Start: "0-0", Count: meterBatch}).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return 0, err
	}
	if n, err := flushMessages(ctx, pool, rdb, claimed); err != nil {
		return total, err
	} else {
		total += n
	}
	for i := 0; i < 20; i++ { // 单次最多 1 万条，余下的下个周期
		res, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{Group: meterGroup, Consumer: consumer, Streams: []string{meterStream, ">"},
			Count: meterBatch, Block: -1}).Result()
		if errors.Is(err, redis.Nil) {
			break
		}
		if err != nil {
			return total, err
		}
		if len(res) == 0 || len(res[0].Messages) == 0 {
			break
		}
		n, err := flushMessages(ctx, pool, rdb, res[0].Messages)
		total += n
		if err != nil {
			return total, err
		}
		if len(res[0].Messages) < meterBatch {
			break
		}
	}
	return total, nil
}

func flushMessages(ctx context.Context, pool *pgxpool.Pool, rdb *redis.Client, msgs []redis.XMessage) (int, error) {
	if len(msgs) == 0 {
		return 0, nil
	}
	ms := make([]*Meter, 0, len(msgs))
	idsToAck := make([]string, 0, len(msgs))
	for _, x := range msgs {
		idsToAck = append(idsToAck, x.ID)
		raw, _ := x.Values["m"].(string)
		var m Meter
		if err := json.Unmarshal([]byte(raw), &m); err != nil || m.RequestID == "" {
			continue // 坏消息直接确认丢弃
		}
		ms = append(ms, &m)
	}
	if err := insertMeters(ctx, pool, ms); err != nil {
		return 0, fmt.Errorf("gateway: meter flush: %w", err)
	}
	if err := rdb.XAck(ctx, meterStream, meterGroup, idsToAck...).Err(); err != nil {
		return len(ms), err
	}
	_ = rdb.XDel(ctx, meterStream, idsToAck...).Err()
	return len(ms), nil
}

// ---- gateway.meter_cleanup ----

var partRe = regexp.MustCompile(`^request_meters_(\d{8})$`)

// MinMeterRetentionDays 是 request_meters 的最短保留期（与 usage_ingest_keys 一致，不短于 67 天）。
const MinMeterRetentionDays = 67

// MeterRetentionDays 按推算保留期：max(67, 争议期 + 观察期上限 + 对账单周期 31 + 7 + 7)。
func MeterRetentionDays(ctx context.Context, st *settings.Store) int {
	days := MinMeterRetentionDays
	if st == nil {
		return days
	}
	dw, err1 := st.Int64(ctx, settings.DisputeWindowDays)
	hm, err2 := st.Int64(ctx, settings.HoldDaysMax)
	if err1 == nil && err2 == nil {
		if v := int(dw+hm) + 31 + 7 + 7; v > days {
			days = v
		}
	}
	return days
}

// CleanupMeters 删除整天都早于保留期的 request_meters 分区（只看分区名里的日期）。返回删除的分区名。
func CleanupMeters(ctx context.Context, pool *pgxpool.Pool, retentionDays int, now time.Time) ([]string, error) {
	if retentionDays < MinMeterRetentionDays {
		retentionDays = MinMeterRetentionDays
	}
	cutoff := now.UTC().AddDate(0, 0, -retentionDays)
	rows, err := pool.Query(ctx, `SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		JOIN pg_namespace n ON n.oid = p.relnamespace
		WHERE p.relname = 'request_meters' AND n.nspname = current_schema()`)
	if err != nil {
		return nil, err
	}
	var drop []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		mm := partRe.FindStringSubmatch(name)
		if mm == nil {
			continue
		}
		day, err := time.Parse("20060102", mm[1])
		if err != nil {
			continue
		}
		if !day.AddDate(0, 0, 1).After(cutoff) { // 分区的上界不晚于截止时刻
			drop = append(drop, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 生产以 st_app 连库，不是分区属主，不能直接 DROP TABLE；
	// 经 st_drop_partition（迁移 20261125000201，SECURITY DEFINER）删，库里再按 67 天下限校验一遍。
	var dropped []string
	for _, name := range drop {
		ok, err := db.DropPartition(ctx, pool, "request_meters", name)
		if err != nil {
			return dropped, err
		}
		if ok {
			dropped = append(dropped, name)
		}
	}
	return dropped, nil
}

// ---- 计量比对（给 billing 用的纯函数，判定）----

// MeterTolerance 是计量交叉校验的容差（系统设置 usage_tolerance_*、usage_abs_floor）。
type MeterTolerance struct {
	InPPM      int64 // 输入侧容差（默认 5%）
	OutPPM     int64 // 输出侧容差（默认 10%）
	RatioExtra int64 // ratio 法另加（默认 5 个百分点）
	AbsFloor   int64 // 差值不超过它不判偏差（默认 50 token）
}

// DefaultMeterTolerance 是 0002_defaults.sql 的默认值。
var DefaultMeterTolerance = MeterTolerance{InPPM: 50_000, OutPPM: 100_000, RatioExtra: 50_000, AbsFloor: 50}

// LoadMeterTolerance 从系统设置读容差，缺失的用默认值。
func LoadMeterTolerance(ctx context.Context, st *settings.Store) MeterTolerance {
	t := DefaultMeterTolerance
	if st == nil {
		return t
	}
	read := func(k string, dst *int64) {
		if v, err := st.Int64(ctx, k); err == nil {
			*dst = v
		}
	}
	read("usage_tolerance_in_ppm", &t.InPPM)
	read("usage_tolerance_out_ppm", &t.OutPPM)
	read("usage_tolerance_ratio_extra_ppm", &t.RatioExtra)
	read("usage_abs_floor", &t.AbsFloor)
	return t
}

// MeterVerdict 是一条记录的比对结果。
type MeterVerdict struct {
	Comparable  bool // 有上游 usage 且有平台计数（未 skipped）
	InExceeded  bool // 输入侧上游高报超容差
	OutExceeded bool
	UnderReport bool // 任一侧上游值低于平台计数
}

// Exceeded 报告任一侧超容差。
func (v MeterVerdict) Exceeded() bool { return v.InExceeded || v.OutExceeded }

// CompareMeter 比对一条网关用量记录：输入侧比「非缓存 + 缓存读 + 缓存写 − 附加量扣减 adj」与 in_count
// （adj = overhead.Adj(快照, 上游, 计数)，两种承担方式都扣）；输出侧比「上游输出 − 推理」与 out_count；
// 超容差 = (上游 − 平台) ÷ 平台 > 容差 且 差值 > abs_floor。只在测试里用到：生产判定在 billing.CrossCheck，两处口径相同。
func CompareMeter(m *Meter, ratio bool, t MeterTolerance) MeterVerdict {
	var v MeterVerdict
	if !m.UsageSeen || m.CountSkipped || m.InCount == nil || m.OutCount == nil || m.UpstreamIn == nil || m.UpstreamOut == nil {
		return v
	}
	v.Comparable = true
	inTol, outTol := t.InPPM, t.OutPPM
	if ratio {
		inTol += t.RatioExtra
		outTol += t.RatioExtra
	}
	upIn := *m.UpstreamIn + deref(m.UpstreamCacheRead) + deref(m.UpstreamCacheWrt)
	upIn -= overhead.Adj(deref(m.OverheadIn), upIn, *m.InCount)
	upOut := *m.UpstreamOut - deref(m.UpstreamReasoning)
	exceeds := func(up, mine, tolPPM int64) bool {
		d := up - mine
		if d <= t.AbsFloor {
			return false
		}
		if mine <= 0 {
			return true
		}
		return d*1_000_000 > tolPPM*mine
	}
	v.InExceeded = exceeds(upIn, *m.InCount, inTol)
	v.OutExceeded = exceeds(upOut, *m.OutCount, outTol)
	v.UnderReport = upIn < *m.InCount || upOut < *m.OutCount
	return v
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
