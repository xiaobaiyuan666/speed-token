package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokenizer"
)

// 网关内存里的目录与在售挂牌表（3.2（8）「秒级刷新」）。请求路径上过期即同步刷新（同一时刻只有一个请求去刷），
// 刷新失败时继续用旧表并记日志；从没刷成功过时返回错误。

// Model 是目录里的一个模型。
type Model struct {
	Code          string
	DisplayName   string
	Vendor        string
	MaxOutput     int64 // 0 表示目录未填
	CountMethod   int16
	MeterRebill   bool
	LowBalance    int64 // models_catalog.low_balance_threshold（微元）
	MaxTokensKey  string
	Coef          Coef
	CreatedAt     time.Time
	ContextLength int64
	Kind          int16 // models_catalog.kind：enum.ModelChat / ModelEmbedding / ModelRerank
	// 折扣上限：官方参考价（微元 / 百万 token，已折人民币；任一项为 0 = 没有参考价，不受折扣上限限制）
	RefIn, RefOut int64
}

// Listing 是一个在售挂牌（status = LISTED 且引擎侧已生效）。
type Listing struct {
	ID        int64
	Ext       string // lst_…（= deployment 的 model_info.id）
	ShortCode string
	ModelCode string
	SellerID  int64
	// OwnerID 是资产的所有者：普通挂牌 = SellerID；平台采购挂牌（主体是平台内部卖家）= 供应商。「不能买自己的挂牌」两个都比。
	OwnerID int64
	// RouteSellerID 是「排除卖家」比对的唯一身份（同 apikey.RouteSellerSQL）：平台采购挂牌 = 平台自营卖家（SellerID），
	// 其余 = OwnerID。不比供应商，避免一次排除连带全部采购挂牌或反推货源。
	RouteSellerID int64
	Protocol      int16
	SourceTag     int16
	Weight        int
	Tier          int16
	SelfOperated  bool
	Blocked       bool // 网关拦截名单（scope = listing）生效中
	PriceIn       int64
	PriceOut      int64
	PriceCR       int64
	PriceCW       int64
	// 附加提示词：承担方式 enum.Overhead* 与生效实测附加量（NULL 记 0）。请求时快照进 request_meters。
	OverheadBearer int16
	OverheadIn     int64
	OverheadMin    int64 // 生效分布的 min（旧数据没有时取 OverheadIn）：输入侧计数没校准时 seller 扣减的下限
	// ResponsesNative：上游原生支持 OpenAI Responses API。OpenAI 协议且（资产声明了 responses_native，
	// 或官方直连、接入点厂商是 OpenAI，或验真实测支持 listings.cap_responses = 2）。/v1/responses 对它直通，否则网关转成 chat/completions。
	ResponsesNative bool

	// 路由偏好与按能力路由：
	//   NoRetention / NoTraining：生效中的数据政策声明「不留存」/「不用于训练」（平台采购挂牌没填时取采购单 data_terms）；未声明为 false。
	//   TTFTp50 / TPSMilli：24 小时窗口首字延迟 P50（毫秒）与输出吞吐（token/s × 1000），排序 ttft / throughput 用；没有样本为 0。
	//   CapTools / CapVision / CapJSON：能力核实状态（listings.cap_*：0 未声明、1 声明待核实、2 核实支持、3 核实不支持）。
	NoRetention bool
	NoTraining  bool
	TTFTp50     int32
	TPSMilli    int32
	CapTools    int16
	CapVision   int16
	CapJSON     int16
	// 卖家声明的上下文长度 / 最大输出（listings.declared_context_len / declared_max_output；没声明为 0 = 不限）。
	// 卖家承诺值，平台不单独实测；网关按它排除装不下本次请求的挂牌（limits.go）。
	DeclaredCtx    int64
	DeclaredMaxOut int64
	// 稳定优先：24 小时窗口成功率（ppm；listing_metrics.success_rate_ppm，口径同报价表）；没有样本为 -1。
	SuccessPPM int32
	// 近 7 天买家请求返回的工具调用数与其中格式不合格数（listing_metrics 7 天窗口）；带工具的请求按它降位
	ToolN, ToolBad int32
}

// OwnedBy 报告挂牌是否属于该用户（自己卖的，或平台采购挂牌的供应商本人）：买家不能调用自己的挂牌，
// 供应商用（赠送）余额买回自己的平台采购挂牌会把余额换成采购款（方案 12.3）。
func (l *Listing) OwnedBy(uid int64) bool { return uid != 0 && (l.SellerID == uid || l.OwnerID == uid) }

type snapshot struct {
	at     time.Time
	models map[string]*Model
	alias  map[string]string
	// keyIdx：模型名与别名去掉写法差异后的比较键（catalog.NameKey）→ 模型代码；对上多个模型的键存空串（不按它匹配）
	keyIdx  map[string]string
	byModel map[string][]*Listing
	byShort map[string]*Listing
	byID    map[int64]*Listing
}

type snapStore struct {
	q   db.Querier
	ttl time.Duration

	mu      sync.Mutex // 只有一个刷新者
	cur     sync.Mutex
	current *snapshot
}

func newSnapStore(q db.Querier, ttl time.Duration) *snapStore {
	if ttl <= 0 {
		ttl = 2 * time.Second
	}
	return &snapStore{q: q, ttl: ttl}
}

func (s *snapStore) load() *snapshot {
	s.cur.Lock()
	defer s.cur.Unlock()
	return s.current
}

// Get 返回当前快照；过期时刷新。
func (s *snapStore) Get(ctx context.Context) (*snapshot, error) {
	if sn := s.load(); sn != nil && time.Since(sn.at) < s.ttl {
		return sn, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sn := s.load(); sn != nil && time.Since(sn.at) < s.ttl {
		return sn, nil
	}
	sn, err := s.build(ctx)
	if err != nil {
		if old := s.load(); old != nil {
			return old, nil
		}
		return nil, err
	}
	s.cur.Lock()
	s.current = sn
	s.cur.Unlock()
	return sn, nil
}

// Invalidate 让下一次 Get 重新加载（测试和改偏好后用）。
func (s *snapStore) Invalidate() {
	s.cur.Lock()
	if s.current != nil {
		s.current.at = time.Time{}
	}
	s.cur.Unlock()
}

func (s *snapStore) build(ctx context.Context) (*snapshot, error) {
	sn := &snapshot{at: time.Now(), models: map[string]*Model{}, alias: map[string]string{}, keyIdx: map[string]string{},
		byModel: map[string][]*Listing{}, byShort: map[string]*Listing{}, byID: map[int64]*Listing{}}

	rows, err := s.q.Query(ctx, `
		SELECT m.model_code, m.aliases, m.display_name, m.vendor, COALESCE(m.max_output_tokens, 0), m.count_method, m.meter_rebill,
		       m.low_balance_threshold, m.capabilities, m.created_at, COALESCE(m.context_length, 0),
		       (SELECT b.meter_coef FROM verification_baselines b WHERE b.model_code = m.model_code
		           AND (b.version = m.baseline_version OR b.version NOT LIKE 'first-listing-%')
		         ORDER BY (b.version = m.baseline_version) DESC NULLS LAST, b.collected_at DESC, b.id DESC LIMIT 1),
		       m.kind, m.ref_price_in, m.ref_price_out
		FROM models_catalog m WHERE m.status = $1`, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m Model
		var aliases []string
		var caps, coef []byte
		if err := rows.Scan(&m.Code, &aliases, &m.DisplayName, &m.Vendor, &m.MaxOutput, &m.CountMethod, &m.MeterRebill,
			&m.LowBalance, &caps, &m.CreatedAt, &m.ContextLength, &coef, &m.Kind, &m.RefIn, &m.RefOut); err != nil {
			rows.Close()
			return nil, err
		}
		var cp struct {
			MaxTokensParam string `json:"max_tokens_param"`
		}
		_ = json.Unmarshal(caps, &cp)
		m.MaxTokensKey = "max_tokens"
		if cp.MaxTokensParam == "max_completion_tokens" {
			m.MaxTokensKey = "max_completion_tokens"
		}
		if len(coef) > 0 {
			_ = json.Unmarshal(coef, &m.Coef)
			if m.Coef.Tokenizer.Active() {
				tokenizer.Warm(m.Coef.Tokenizer.Name) // 后台加载词表，首个请求不用等（已加载时立即返回）
			}
		}
		mm := m
		sn.models[m.Code] = &mm
		for _, a := range aliases {
			sn.alias[a] = m.Code
		}
		for _, n := range append([]string{m.Code}, aliases...) {
			k := catalog.NameKey(n)
			if prev, ok := sn.keyIdx[k]; k == "" || (ok && prev != m.Code) {
				sn.keyIdx[k] = ""
			} else {
				sn.keyIdx[k] = m.Code
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.q.Query(ctx, `
		SELECT l.id, l.short_code, l.model_code, l.seller_id, COALESCE(a.seller_id, l.seller_id), `+apikey.RouteSellerSQL+`, l.protocol, l.source_tag, l.weight, l.route_tier,
		       COALESCE(sp.is_self_operated, false),
		       EXISTS (SELECT 1 FROM gateway_blocklist b WHERE b.scope = $3 AND b.scope_id = l.id AND b.lifted_at IS NULL),
		       COALESCE(p.price_in, 0), COALESCE(p.price_out, 0), COALESCE(p.price_cache_read, 0), COALESCE(p.price_cache_write, 0),
		       l.overhead_bearer, COALESCE(l.overhead_in_tokens, 0),
		       COALESCE(l.overhead_min_tokens, l.overhead_in_tokens, 0),
		       (l.protocol = $4 AND (COALESCE(a.responses_native, false) OR l.cap_responses = 2 OR EXISTS (SELECT 1 FROM official_endpoints oe
		         WHERE oe.id = a.endpoint_id AND a.source_tag = $5 AND lower(oe.vendor) = 'openai'))),
		       l.cap_tools, l.cap_vision, l.cap_json,
		       l.data_policy, l.data_policy_pending, COALESCE(l.data_policy_effective_at <= now(), false), pot.data_terms,
		       COALESCE(lm.ttft_p50_ms, 0), COALESCE(lm.out_tps_milli, 0),
		       COALESCE(l.declared_context_len, 0), COALESCE(l.declared_max_output, 0),
		       CASE WHEN COALESCE(lm.sample_n, 0) > 0 THEN COALESCE(lm.success_rate_ppm, -1) ELSE -1 END,
		       COALESCE(lm7.tool_calls_n, 0), COALESCE(lm7.tool_calls_bad, 0)
		FROM listings l
		LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id
		LEFT JOIN listing_prices p ON p.id = l.current_price_id
		LEFT JOIN assets a ON a.id = l.asset_id
		LEFT JOIN listing_metrics lm ON lm.listing_id = l.id AND lm.time_window = $6
		LEFT JOIN listing_metrics lm7 ON lm7.listing_id = l.id AND lm7.time_window = $7
		LEFT JOIN LATERAL (SELECT po.data_terms FROM purchase_order_items poi JOIN purchase_orders po ON po.id = poi.po_id
		  WHERE poi.id = l.po_item_id) pot ON true
		WHERE l.status = $1 AND l.engine_state = $2
		ORDER BY l.id`, enum.ListingListed, enum.EngineActive, enum.BlockListing, enum.ProtocolOpenAI, enum.SourceOfficial, enum.Window24h, enum.Window7d)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var l Listing
		var dpCur, dpPending, poTerms []byte
		var dpPassed bool
		if err := rows.Scan(&l.ID, &l.ShortCode, &l.ModelCode, &l.SellerID, &l.OwnerID, &l.RouteSellerID, &l.Protocol, &l.SourceTag, &l.Weight, &l.Tier,
			&l.SelfOperated, &l.Blocked, &l.PriceIn, &l.PriceOut, &l.PriceCR, &l.PriceCW, &l.OverheadBearer, &l.OverheadIn, &l.OverheadMin, &l.ResponsesNative,
			&l.CapTools, &l.CapVision, &l.CapJSON, &dpCur, &dpPending, &dpPassed, &poTerms, &l.TTFTp50, &l.TPSMilli,
			&l.DeclaredCtx, &l.DeclaredMaxOut, &l.SuccessPPM, &l.ToolN, &l.ToolBad); err != nil {
			return nil, err
		}
		l.NoRetention, l.NoTraining = policyFlags(dpCur, dpPending, dpPassed, poTerms)
		if _, ok := sn.models[l.ModelCode]; !ok {
			continue // 模型停用：挂牌不可路由
		}
		l.Ext = ids.Format(ids.Listing, l.ID)
		ll := l
		sn.byModel[l.ModelCode] = append(sn.byModel[l.ModelCode], &ll)
		sn.byShort[l.ShortCode] = &ll
		sn.byID[l.ID] = &ll
	}
	return sn, rows.Err()
}

// policyFlags 算挂牌生效中的数据政策是否声明「不留存」「不用于训练」（口径同 market.buildDataPolicy：
// 公示中的变更到点即生效；挂牌自己一项都没填、也没有公示中的变更时，平台采购挂牌取采购单 data_terms）。
func policyFlags(cur, pending []byte, passed bool, poTerms []byte) (noRetention, noTraining bool) {
	p, pend := datapolicy.Effective(cur, pending, passed)
	if p == nil && pend == nil && len(cur) == 0 {
		p = datapolicy.Lenient(poTerms)
	}
	if p == nil {
		return false, false
	}
	return p.Retention != nil && *p.Retention == datapolicy.RetentionNone, p.Training != nil && !*p.Training
}

// resolveModel 把买家写的模型名（统一模型名或别名）映射成目录里的 model_code。
// 目录名一律小写；精确匹配不到时按小写再找一次（厂商官方名有大写的如 MiniMax-M2）；
// 仍对不上时按去掉写法差异后的比较键找（claude-opus-4.8、anthropic/claude-opus-4-8 → claude-opus-4-8），
// 只在比较键唯一对应一个模型时匹配。计费、用量与日志一律记统一模型名。
func (sn *snapshot) resolveModel(name string) (*Model, bool) {
	for _, n := range []string{name, strings.ToLower(name)} {
		if m, ok := sn.models[n]; ok {
			return m, true
		}
		if code, ok := sn.alias[n]; ok {
			m, ok := sn.models[code]
			return m, ok
		}
	}
	if code := sn.keyIdx[catalog.NameKey(name)]; code != "" {
		m, ok := sn.models[code]
		return m, ok
	}
	return nil, false
}
