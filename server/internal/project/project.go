// Package project 是买家「项目」（轻量团队管控；第 4 档「项目」）。
//
// 初衷痛点：团队共用一个 Key、用量说不清。一个买家账号下建多个项目，每个项目有自己的 Key、周期预算与策略，
// 用量与账单可按项目查看、导出。不做多登录身份。
//
// 本包负责：
//
//	接口（「我的买入 › 项目」）：
//	  GET    /api/console/buy/projects                    列表（include_archived=true 含已归档）：预算进度、Key 数、近 7 天用量；另给未分组 Key 的汇总
//	  POST   /api/console/buy/projects                    新建：name、note、budget_period、budget_limit_micros、alert_thresholds_ppm、
//	                                                      official_only、self_only、model_scope
//	  GET    /api/console/buy/projects/{id}               详情：同列表一行 + 项目里的 Key
//	  PATCH  /api/console/buy/projects/{id}               部分更新（同新建字段）
//	  POST   /api/console/buy/projects/{id}/archive       归档：项目里还有启用中的 Key 时 409（先移到其他项目或停用）
//	  POST   /api/console/buy/projects/{id}/unarchive     取消归档（同名未归档项目已存在时 409）
//	  POST   /api/console/buy/projects/{id}/keys          把若干 Key 移进项目：key_ids（最多 20 把）
//	  PUT    /api/console/buy/keys/{id}/project           设置一把 Key 的项目：project_id（null = 移出，回到未分组）
//	表：projects、project_budget_scans；api_keys.project_id；request_meters / usage_records.project_id
//	（migrations/archive/20261124000101_projects.sql）
//	任务：project.budget_alerts（每分钟，项目预算到预警阈值时发站内信、邮件与 Webhook project.budget_threshold；budget_alert.go）
//
// 执行：项目的预算、只用官方直连、只用自营、允许的模型都在网关执行（gateway/project.go，鉴权那一次查询读出），与 Key / 账号级设置取最严。
// 预算周期与「已用」口径：keyquota.PeriodBounds、keyquota.ProjectUsedBetween（按 usage_records.project_id 求和：计量时 Key 所属的项目）。
//
// 归档的取舍：归档要求项目里没有启用中的 Key（否则 409），停用的 Key 可以留在里面；归档后不能再把 Key 放进来。
// 有人在 Key 页重新启用了归档项目里的 Key，网关按 Key 停用处理（401 invalid_api_key，文案点名项目），不会悄悄绕过项目预算。
package project

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 上限与默认值。依据：一个团队的项目数通常是个位数到几十个；每账号 Key 上限 20 把（apikey.MaxKeysPerUser），
// 项目数给到 50 足够（含已归档不计）；名称 40 字、备注 200 字与 Key 的名称 / 备注同量级。
const (
	MaxPerUser      = 50
	MaxNameRunes    = 40
	MaxNoteRunes    = 200
	MaxMoveKeys     = 20
	MaxModels       = 200
	MaxAlertCount   = 5
	ppmPerPercent   = 10_000
	fullPPM         = 1_000_000
	maxBudgetMicros = int64(1e15)
)

// DefaultAlertThresholds 是新项目的默认预算预警阈值：80%、100%（与 Key 一致）。
var DefaultAlertThresholds = []int32{800_000, fullPPM}

// Project 是 projects 的一行。
type Project struct {
	ID           int64
	UserID       int64
	Name         string
	Note         *string
	Period       int16
	Limit        *int64
	Thresholds   []int32
	OfficialOnly bool
	SelfOnly     bool
	ModelScope   []string // nil = 不限
	ArchivedAt   *time.Time
	Version      int64
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

const cols = `id, user_id, name, note, budget_period, budget_limit_micros, alert_thresholds_ppm, official_only, self_only, model_scope,
	archived_at, version, created_at, updated_at`

type scanner interface{ Scan(dest ...any) error }

func scan(r scanner) (*Project, error) {
	var p Project
	if err := r.Scan(&p.ID, &p.UserID, &p.Name, &p.Note, &p.Period, &p.Limit, &p.Thresholds, &p.OfficialOnly, &p.SelfOnly, &p.ModelScope,
		&p.ArchivedAt, &p.Version, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, err
	}
	if p.Thresholds == nil {
		p.Thresholds = []int32{}
	}
	return &p, nil
}

var errNotFound = httpx.NotFound("项目不存在")

// get 读本人的一个项目（含已归档）；forUpdate 时加行锁。
func get(ctx context.Context, q db.Querier, userID, id int64, forUpdate bool) (*Project, error) {
	lock := ""
	if forUpdate {
		lock = ` FOR UPDATE`
	}
	return getLocked(ctx, q, userID, id, lock)
}

// getShared 读本人的一个项目并加共享锁（放 Key 进项目时先锁后查归档，与归档的 FOR UPDATE 互斥，
// 归档提交后才读到行，读到的 archived_at 是最新的）。
func getShared(ctx context.Context, q db.Querier, userID, id int64) (*Project, error) {
	return getLocked(ctx, q, userID, id, ` FOR SHARE`)
}

func getLocked(ctx context.Context, q db.Querier, userID, id int64, lock string) (*Project, error) {
	p, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM projects WHERE id = $1 AND user_id = $2`+lock, id, userID))
	if db.IsNoRows(err) {
		return nil, errNotFound
	}
	return p, err
}

// ---- 校验 ----

func validName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", httpx.BadRequest("项目名称不能为空")
	}
	if utf8.RuneCountInString(s) > MaxNameRunes {
		return "", httpx.BadRequest(fmt.Sprintf("项目名称最长 %d 字", MaxNameRunes))
	}
	return s, nil
}

func validNote(p *string) (*string, error) {
	if p == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*p)
	if s == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(s) > MaxNoteRunes {
		return nil, httpx.BadRequest(fmt.Sprintf("备注最长 %d 字", MaxNoteRunes))
	}
	return &s, nil
}

// validBudget：设了周期必须设上限（> 0，≤ 10 亿元），不设周期不能设上限。
func validBudget(period int16, limit *int64) error {
	if period == keyquota.PeriodNone {
		if limit != nil {
			return httpx.BadRequest("不设预算周期时不能填预算金额")
		}
		return nil
	}
	if limit == nil {
		return httpx.BadRequest("设了预算周期请填写每周期预算金额")
	}
	if *limit <= 0 {
		return httpx.BadRequest("每周期预算金额必须大于 0")
	}
	if *limit > maxBudgetMicros {
		return httpx.BadRequest("每周期预算金额过大")
	}
	return nil
}

// NormalizeThresholds 校验并规范化预警阈值：整百分点（1%～100%），最多 5 个，升序去重；nil 返回默认 80%、100%。
func NormalizeThresholds(in []int32) ([]int32, error) {
	if in == nil {
		return append([]int32(nil), DefaultAlertThresholds...), nil
	}
	seen := map[int32]bool{}
	out := make([]int32, 0, len(in))
	for _, t := range in {
		if t <= 0 || t > fullPPM || t%ppmPerPercent != 0 {
			return nil, httpx.BadRequest("预警阈值须为 1%～100% 的整百分点")
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if len(out) > MaxAlertCount {
		return nil, httpx.BadRequest(fmt.Sprintf("预警阈值最多 %d 个", MaxAlertCount))
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// normalizeScope 去重、校验模型都在模型目录（启用中）；空列表等同于不限（nil）。与 Key 的模型范围同一口径。
func normalizeScope(ctx context.Context, q db.Querier, in []string) ([]string, error) {
	if in == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if len(out) > MaxModels {
		return nil, httpx.BadRequest(fmt.Sprintf("允许的模型最多 %d 个", MaxModels))
	}
	rows, err := q.Query(ctx, `SELECT model_code FROM models_catalog WHERE model_code = ANY($1) AND status = $2`, out, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		known[c] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, m := range out {
		if !known[m] {
			return nil, httpx.BadRequest("模型 " + m + " 不在模型目录内")
		}
	}
	return out, nil
}

// ---- 预算现状 ----

// BudgetDTO 是项目预算的现状（微元）。Period = none 时只有阈值。
type BudgetDTO struct {
	Period          string     `json:"period"` // none / day / week / month
	LimitMicros     *int64     `json:"limit_micros"`
	UsedMicros      int64      `json:"used_micros"` // 本周期已入账费用；不设周期为 0
	RemainingMicros *int64     `json:"remaining_micros"`
	UsedPPM         *int64     `json:"used_ppm"` // 已用 / 预算（百万分比，可超过 100%）；不设预算为 null
	StartAt         *time.Time `json:"start_at"`
	ResetAt         *time.Time `json:"reset_at"` // 下次重置时间
	AlertThresholds []int32    `json:"alert_thresholds_ppm"`
}

func budgetOf(p *Project, used int64, now time.Time) BudgetDTO {
	b := BudgetDTO{Period: keyquota.PeriodCode(p.Period), LimitMicros: p.Limit, AlertThresholds: p.Thresholds}
	if p.Period == keyquota.PeriodNone {
		b.LimitMicros = nil
		return b
	}
	s, e := keyquota.PeriodBounds(p.Period, now)
	b.StartAt, b.ResetAt, b.UsedMicros = &s, &e, used
	if p.Limit != nil && *p.Limit > 0 {
		rem := max(*p.Limit-used, 0)
		ppm := int64(float64(used) * fullPPM / float64(*p.Limit))
		b.RemainingMicros, b.UsedPPM = &rem, &ppm
	}
	return b
}

// projectUsed 一次算多个项目当前周期的已用（只算设了周期的项目）。
func projectUsed(ctx context.Context, q db.Querier, ps []*Project, now time.Time) (map[int64]int64, error) {
	out := map[int64]int64{}
	var idsList []int64
	var starts []time.Time
	for _, p := range ps {
		if p.Period == keyquota.PeriodNone {
			continue
		}
		s, _ := keyquota.PeriodBounds(p.Period, now)
		idsList = append(idsList, p.ID)
		starts = append(starts, s)
	}
	for i, id := range idsList { // 项目数很少（≤ 50），逐个查走 usage_records_project_idx
		used, err := keyquota.ProjectUsedBetween(ctx, q, id, starts[i], now)
		if err != nil {
			return nil, err
		}
		out[id] = used
	}
	return out, nil
}

// ---- 对外形式 ----

// UsageSummary 是近 7 个北京时间自然日（含今天）的用量摘要。
type UsageSummary struct {
	Requests   int64 `json:"requests"`
	CostMicros int64 `json:"cost_micros"` // 已计费的 buyer_cost
}

// DTO 是项目的对外形式。
type DTO struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	Note            *string      `json:"note"`
	Archived        bool         `json:"archived"`
	ArchivedAt      *time.Time   `json:"archived_at"`
	Budget          BudgetDTO    `json:"budget"`
	OfficialOnly    bool         `json:"official_only"`
	SelfOnly        bool         `json:"self_only"`
	ModelScope      []string     `json:"model_scope"` // null = 不限
	KeyCount        int64        `json:"key_count"`   // 项目里未删除的 Key
	EnabledKeyCount int64        `json:"enabled_key_count"`
	Usage7d         UsageSummary `json:"usage_7d"`
	Version         int64        `json:"version"`
	CreatedAt       time.Time    `json:"created_at"`
	UpdatedAt       time.Time    `json:"updated_at"`
}

func toDTO(p *Project, used int64, now time.Time) DTO {
	return DTO{ID: ids.Format(ids.Project, p.ID), Name: p.Name, Note: p.Note, Archived: p.ArchivedAt != nil, ArchivedAt: p.ArchivedAt,
		Budget: budgetOf(p, used, now), OfficialOnly: p.OfficialOnly, SelfOnly: p.SelfOnly, ModelScope: p.ModelScope,
		Version: p.Version, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
}

// usage7dStart 是近 7 个北京时间自然日的起点（含今天）。
func usage7dStart(now time.Time) time.Time {
	s, _ := keyquota.PeriodBounds(keyquota.PeriodDay, now)
	return s.AddDate(0, 0, -6)
}
