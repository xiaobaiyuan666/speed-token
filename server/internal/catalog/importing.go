package catalog

import (
	"context"
	"encoding/json"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 初始化导入（admin/initimport）用的导出函数：与 POST /api/admin/models、POST /api/admin/endpoints 同一套校验，
// 只是落库时机在超管复核整批通过之后。

// NewModelDefaults 返回新建目录行的默认值（与 POST /api/admin/models 相同：人民币标价、上限比例 100%、下限 20%、启用）。
func NewModelDefaults() *Model {
	return &Model{Aliases: []string{}, RefCurrency: "CNY", CapRatioPPM: money.PPMOne, FloorRatioPPM: 200_000,
		Capabilities: map[string]bool{}, Status: enum.CatalogEnabled}
}

// PrepareModel 按新建模型的规则补缺省并校验：缓存价缺省等于输入价；计量改判开关一律关闭；不能带验真基线；
// 算低余额阈值。cacheReadSet、cacheWriteSet 表示调用方是否给了缓存价。
func PrepareModel(m *Model, cacheReadSet, cacheWriteSet bool) error {
	if !cacheReadSet {
		m.RefPriceCacheRead = m.RefPriceIn
	}
	if !cacheWriteSet {
		m.RefPriceCacheWrite = m.RefPriceIn
	}
	if m.MeterRebill {
		return httpx.BadRequest("新建模型时计量改判开关必须关闭（取得计数误差分布后再在模型目录中逐个开启）")
	}
	if m.BaselineVersion != nil {
		return httpx.BadRequest("新建模型时不能指定验真基线，请先登记验真基线后再选用")
	}
	if err := validate(m); err != nil {
		return err
	}
	th, err := money.Cost(money.Tokens{Out: LowBalanceOutputTokens}, money.Prices{Out: m.RefPriceOut})
	if err != nil {
		return err
	}
	m.LowBalanceThreshold = th
	return nil
}

// InsertModel 写一行模型目录（m 先经 PrepareModel）。模型名、别名冲突返回 409。
func InsertModel(ctx context.Context, q db.Querier, m *Model) error {
	return mapModelErr(insertModel(ctx, q, m))
}

// ModelSnapshot 是写进审计的目录行快照（同管理端接口的 DTO）。
func ModelSnapshot(m *Model) any { return ToDTO(m, 0) }

// TakenModelNames 返回 names 里已被目录占用（作模型名或别名）的那些。
func TakenModelNames(ctx context.Context, q db.Querier, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT c FROM unnest($1::text[]) c
		WHERE EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code = c OR c = ANY (m.aliases)) ORDER BY c`, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ValidateEndpoint 规范化并校验一条官方端点（与 POST /api/admin/endpoints 相同：只认主机名完全一致）。
func ValidateEndpoint(s *EndpointState) error {
	if msg := validateEndpoint(s); msg != "" {
		return httpx.BadRequest(msg)
	}
	return nil
}

// UnknownModels 返回 codes 里目录中没有的模型名。
func UnknownModels(ctx context.Context, q db.Querier, codes []string) ([]string, error) {
	return unknownModels(ctx, q, codes)
}

// EndpointExists 判断同一主机、同一协议的端点是否已存在（任何状态）。
func EndpointExists(ctx context.Context, q db.Querier, host string, protocol int16) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM official_endpoints WHERE host = $1 AND protocol = $2)`, host, protocol).Scan(&ok)
	return ok, err
}

// InsertReviewedEndpoint 写一条已经超管复核通过的端点（状态启用）：发起人记 created_by、last_requested_by，
// 复核人记 reviewed_by（表约束保证两者不同）。s 先经 ValidateEndpoint。返回端点 ID。
func InsertReviewedEndpoint(ctx context.Context, q db.Querier, s EndpointState, requestedBy, reviewedBy int64, note string, now time.Time) (int64, error) {
	id := ids.New()
	_, err := q.Exec(ctx, `
		INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, model_codes, status, created_by,
			reviewed_by, reviewed_at, review_note, last_requested_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $9)`,
		id, s.Vendor, s.Host, s.Protocol, s.APIBase, s.ProviderPrefix, s.ModelCodes, enum.EndpointEnabled, requestedBy,
		reviewedBy, now, nullStr(note))
	if db.IsUniqueViolation(err, "official_endpoints_host_protocol_key") {
		return 0, httpx.Conflict("同一主机、同一协议的端点已存在：" + s.Host)
	}
	return id, err
}

// EndpointSnapshot 是写进审计的端点快照。
func EndpointSnapshot(s EndpointState) json.RawMessage {
	b, _ := json.Marshal(stateDTO(s))
	return b
}
