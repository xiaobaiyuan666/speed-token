package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// ErrNotFound 表示模型或端点不存在。
var ErrNotFound = errors.New("catalog: not found")

// LowBalanceOutputTokens 是低余额阈值的输出 token 数（16,384 × 当前最高挂牌输出价）。
const LowBalanceOutputTokens = 16384

// Model 是 models_catalog 的一行（价格单位：微元 / 百万 token）。
type Model struct {
	Code                string
	Aliases             []string
	DisplayName         string
	Vendor              string
	Origin              int16
	FilingNo            *string
	RefPriceIn          money.UnitPrice
	RefPriceOut         money.UnitPrice
	RefPriceCacheRead   money.UnitPrice
	RefPriceCacheWrite  money.UnitPrice
	RefCurrency         string
	RefFxRate           *string // NUMERIC(12,6) 的文本形式
	RefSource           *string // 对外来源短标签（公开接口下发）
	RefNote             *string // 参考价内部备注（取价页地址、待核对事项；仅管理端）
	RefDate             *time.Time
	GuidePriceIn        *money.UnitPrice // 为空时等于参考价
	GuidePriceOut       *money.UnitPrice
	CapRatioPPM         money.PPM
	FloorRatioPPM       money.PPM
	ContextLength       *int32
	MaxOutputTokens     *int32
	Capabilities        map[string]bool
	CountMethod         int16
	Tokenizer           *string
	MeterRebill         bool
	LowBalanceThreshold money.Micros
	BaselineVersion     *string
	Status              int16
	Kind                int16 // enum.ModelChat / ModelEmbedding / ModelRerank
	Featured            bool  // 实时价格页精选
	// 成本基准价（微美元 / 百万 token；nil = 未填）：上游中转按美元标准价 × 倍率计费，导入上游平台据此算成本
	CostBasisUSDIn         *int64
	CostBasisUSDOut        *int64
	CostBasisUSDCacheRead  *int64
	CostBasisUSDCacheWrite *int64
	CostBasisSource        *string
	CostBasisDate          *time.Time
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// EffectiveGuide 返回指导价（缺省等于参考价）。
func (m *Model) EffectiveGuide() (in, out money.UnitPrice) {
	in, out = m.RefPriceIn, m.RefPriceOut
	if m.GuidePriceIn != nil {
		in = *m.GuidePriceIn
	}
	if m.GuidePriceOut != nil {
		out = *m.GuidePriceOut
	}
	return in, out
}

// Limits 是挂牌价相对参考价的上下限：上限 = ref × cap_ratio_ppm ÷ 1e6，下限 = ref × floor_ratio_ppm ÷ 1e6，四舍五入到微元。
type Limits struct {
	CapIn, CapOut, CapCacheRead, CapCacheWrite         money.UnitPrice
	FloorIn, FloorOut, FloorCacheRead, FloorCacheWrite money.UnitPrice
}

// PriceLimits 计算该模型的限价上下限。
func (m *Model) PriceLimits() (Limits, error) {
	var l Limits
	pairs := []struct {
		dst   *money.UnitPrice
		ref   money.UnitPrice
		ratio money.PPM
	}{
		{&l.CapIn, m.RefPriceIn, m.CapRatioPPM}, {&l.CapOut, m.RefPriceOut, m.CapRatioPPM},
		{&l.CapCacheRead, m.RefPriceCacheRead, m.CapRatioPPM}, {&l.CapCacheWrite, m.RefPriceCacheWrite, m.CapRatioPPM},
		{&l.FloorIn, m.RefPriceIn, m.FloorRatioPPM}, {&l.FloorOut, m.RefPriceOut, m.FloorRatioPPM},
		{&l.FloorCacheRead, m.RefPriceCacheRead, m.FloorRatioPPM}, {&l.FloorCacheWrite, m.RefPriceCacheWrite, m.FloorRatioPPM},
	}
	for _, p := range pairs {
		v, err := money.MulPricePPM(p.ref, p.ratio)
		if err != nil {
			return l, err
		}
		*p.dst = v
	}
	return l, nil
}

// MessagesNative 表示模型声明支持 /v1/messages 原生（capabilities.messages_native）。
func (m *Model) MessagesNative() bool { return m.Capabilities["messages_native"] }

const modelCols = `model_code, aliases, display_name, vendor, origin, filing_no,
	ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
	ref_currency, ref_fx_rate::text, ref_source, ref_date, guide_price_in, guide_price_out,
	cap_ratio_ppm, floor_ratio_ppm, context_length, max_output_tokens, capabilities,
	count_method, tokenizer, meter_rebill, low_balance_threshold, baseline_version, status, created_at, updated_at, kind, featured,
	cost_basis_usd_in, cost_basis_usd_out, cost_basis_usd_cache_read, cost_basis_usd_cache_write, cost_basis_source, cost_basis_date, ref_note`

func scanModel(row pgx.Row) (*Model, error) {
	var m Model
	var caps []byte
	var gin, gout *int64
	var refIn, refOut, refCR, refCW, lowBal int64
	var capR, floorR int32
	if err := row.Scan(&m.Code, &m.Aliases, &m.DisplayName, &m.Vendor, &m.Origin, &m.FilingNo,
		&refIn, &refOut, &refCR, &refCW,
		&m.RefCurrency, &m.RefFxRate, &m.RefSource, &m.RefDate, &gin, &gout,
		&capR, &floorR, &m.ContextLength, &m.MaxOutputTokens, &caps,
		&m.CountMethod, &m.Tokenizer, &m.MeterRebill, &lowBal, &m.BaselineVersion, &m.Status, &m.CreatedAt, &m.UpdatedAt, &m.Kind, &m.Featured,
		&m.CostBasisUSDIn, &m.CostBasisUSDOut, &m.CostBasisUSDCacheRead, &m.CostBasisUSDCacheWrite, &m.CostBasisSource, &m.CostBasisDate, &m.RefNote); err != nil {
		return nil, err
	}
	m.RefPriceIn, m.RefPriceOut = money.UnitPrice(refIn), money.UnitPrice(refOut)
	m.RefPriceCacheRead, m.RefPriceCacheWrite = money.UnitPrice(refCR), money.UnitPrice(refCW)
	m.LowBalanceThreshold = money.Micros(lowBal)
	m.CapRatioPPM, m.FloorRatioPPM = money.PPM(capR), money.PPM(floorR)
	if gin != nil {
		v := money.UnitPrice(*gin)
		m.GuidePriceIn = &v
	}
	if gout != nil {
		v := money.UnitPrice(*gout)
		m.GuidePriceOut = &v
	}
	m.Capabilities = map[string]bool{}
	if len(caps) > 0 {
		// capabilities 约定为 {名称: bool}；非 bool 的值忽略
		var raw map[string]any
		if err := json.Unmarshal(caps, &raw); err == nil {
			for k, v := range raw {
				if b, ok := v.(bool); ok {
					m.Capabilities[k] = b
				}
			}
		}
	}
	if m.Aliases == nil {
		m.Aliases = []string{}
	}
	return &m, nil
}

// Get 按 model_code 取目录行（含停用）。不存在返回 ErrNotFound。
func Get(ctx context.Context, q db.Querier, code string) (*Model, error) {
	m, err := scanModel(q.QueryRow(ctx, `SELECT `+modelCols+` FROM models_catalog WHERE model_code = $1`, code))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return m, err
}

// Resolve 把请求里的模型名（统一模型名或别名）映射成 model_code，只认启用的模型（aliases，网关入口映射用）。
// 不存在或停用返回 ErrNotFound。先去掉首尾空白并转小写（目录里的模型名与别名都是小写，
// 厂商官方名有大写的如 MiniMax-M2，买家照官方写法请求也能匹配）。
func Resolve(ctx context.Context, q db.Querier, name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", ErrNotFound
	}
	var code string
	err := q.QueryRow(ctx, `
		SELECT model_code FROM models_catalog
		 WHERE status = $2 AND (model_code = $1 OR $1 = ANY (aliases))
		 ORDER BY (model_code = $1) DESC LIMIT 1`, name, enum.CatalogEnabled).Scan(&code)
	if db.IsNoRows(err) {
		return "", ErrNotFound
	}
	return code, err
}

// ListFilter 是 List 的筛选条件。
type ListFilter struct {
	Status int16  // 0 不限
	Vendor string // 空不限
	Origin int16  // 0 不限
	Query  string // 模糊匹配 model_code、display_name、别名
}

// List 返回目录（按厂商、模型名排序）。
func List(ctx context.Context, q db.Querier, f ListFilter) ([]*Model, error) {
	rows, err := q.Query(ctx, `SELECT `+modelCols+` FROM models_catalog
		WHERE ($1 = 0 OR status = $1) AND ($2 = '' OR vendor = $2) AND ($3 = 0 OR origin = $3)
		  AND ($4 = '' OR model_code ILIKE '%' || $4 || '%' OR display_name ILIKE '%' || $4 || '%'
		       OR EXISTS (SELECT 1 FROM unnest(aliases) a WHERE a ILIKE '%' || $4 || '%'))
		ORDER BY vendor, model_code`, f.Status, f.Vendor, f.Origin, escapeLike(f.Query))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func escapeLike(s string) string {
	s = strings.TrimSpace(s)
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// SetBaselineVersion 设置模型当前的验真基线版本（verification 登记基线后调用；版本必须已在 verification_baselines 里）。
// 传事务以便与基线写入原子。
func SetBaselineVersion(ctx context.Context, q db.Querier, code, version string) error {
	tag, err := q.Exec(ctx, `
		UPDATE models_catalog SET baseline_version = $2
		 WHERE model_code = $1
		   AND EXISTS (SELECT 1 FROM verification_baselines b WHERE b.model_code = $1 AND b.version = $2)`, code, version)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("catalog: 模型 %s 或基线版本 %s 不存在: %w", code, version, ErrNotFound)
	}
	return nil
}

// RecalcLowBalanceThreshold 重算并写回模型的低余额阈值：16,384 × 当前在售（LISTED）挂牌中最高的输出价，
// 没有在售挂牌时按参考输出价。挂牌价变动、上下架后调用；market 的聚合任务每轮也会对全部模型调用一次。
func RecalcLowBalanceThreshold(ctx context.Context, q db.Querier, code string, now time.Time) (money.Micros, error) {
	var maxOut int64
	err := q.QueryRow(ctx, `
		SELECT COALESCE((
		  SELECT max(p.price_out) FROM listings l
		    JOIN listing_prices p ON p.listing_id = l.id AND p.effective_from <= $2 AND (p.effective_to IS NULL OR p.effective_to > $2)
		   WHERE l.model_code = mc.model_code AND l.status = $3), mc.ref_price_out)
		  FROM models_catalog mc WHERE mc.model_code = $1`, code, now, enum.ListingListed).Scan(&maxOut)
	if db.IsNoRows(err) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	th, err := money.Cost(money.Tokens{Out: LowBalanceOutputTokens}, money.Prices{Out: money.UnitPrice(maxOut)})
	if err != nil {
		return 0, err
	}
	if _, err := q.Exec(ctx, `UPDATE models_catalog SET low_balance_threshold = $2 WHERE model_code = $1 AND low_balance_threshold <> $2`, code, int64(th)); err != nil {
		return 0, err
	}
	return th, nil
}

// ---- 校验 ----

var (
	reModelCode = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	reAlias     = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,127}$`)
	reCurrency  = regexp.MustCompile(`^[A-Z]{3}$`)
	reCapKey    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	reFx        = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,6})?$`)
)

// maxUnitPrice 是参考价、指导价的合理上限（100 万元 / 百万 token），防止溢出与误填。
const maxUnitPrice = 1_000_000 * int64(money.MicrosPerYuan)

// maxRatioPPM 是限价上限比例的上限（10 倍参考价）。
const maxRatioPPM = 10_000_000

// ValidModelCode 校验统一模型名：小写字母数字开头，只含 [a-z0-9._-]，最长 64；不能以 __ 开头（验真 deployment 专用），不能含 @（指定挂牌语法）。
func ValidModelCode(code string) bool { return reModelCode.MatchString(code) }

func validAlias(a string) bool { return reAlias.MatchString(a) && !strings.Contains(a, "@") }

// SetGuidePrice 写平台指导价（pricing 的 guide_price 任务：在售挂牌近 7 天成交量加权均价，每日更新）。
// 传 nil 表示恢复缺省（等于参考价）。不写审计（系统任务的例行计算）；运营在目录里手工改指导价走 PATCH /api/admin/models。
func SetGuidePrice(ctx context.Context, q db.Querier, code string, in, out *money.UnitPrice) error {
	for _, p := range []*money.UnitPrice{in, out} {
		if p != nil && (*p < 0 || int64(*p) > maxUnitPrice) {
			return fmt.Errorf("catalog: 指导价超出范围")
		}
	}
	tag, err := q.Exec(ctx, `UPDATE models_catalog SET guide_price_in = $2, guide_price_out = $3 WHERE model_code = $1`,
		code, priceArg(in), priceArg(out))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
