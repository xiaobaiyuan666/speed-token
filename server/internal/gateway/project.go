package gateway

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 项目级策略的网关执行。
//
// 一把 Key 最多属于一个项目（api_keys.project_id，NULL = 未分组）；鉴权那一次查询顺带读出项目的策略，不新增数据库往返。
// 项目策略与 Key / 账号级设置同时生效，取最严：
//   - 只用官方直连 / 只用自营挂牌：任一层开了就生效（候选集筛选沿用原逻辑；筛空、指定挂牌冲突时文案写明是项目「X」的设置）。
//   - 允许的模型：Key 的模型范围与项目的允许模型取交集；不在项目范围内 → 403 model_not_allowed，文案点名项目。
//     跨模型回退链的备用模型同样要在项目范围内（caller.allows）。
//   - 周期预算：与 Key 周期额度同一套周期与口径（keyquota.PeriodBounds / ProjectUsedBetween，已用按 usage_records.project_id 求和），
//     判断 = 本周期已入账 + 项目在途预留（projres，与 Key 的在途预留同额、同时预留与释放）≥ 预算 → 403 key_quota_exceeded，
//     文案点名项目并写明重置时间。已用按项目和周期缓存，入账序号变化后立即重算。
//   - 已归档的项目：归档前要求项目里没有启用中的 Key（project 模块 409）；之后若有人把停用的 Key 重新启用，网关按 Key 停用处理（401）。
// 计量：Meter.ProjectID = 请求时 Key 所属项目，写 request_meters.project_id，入账抄到 usage_records.project_id。

// projectPolicy 是 Key 所属项目的策略（caller.Project；nil = 未分组）。
type projectPolicy struct {
	ID           int64
	Name         string
	Archived     bool
	OfficialOnly bool
	SelfOnly     bool
	ModelScope   []string // nil = 不限
	Period       int16
	Limit        *int64
	BilledSeq    int64
}

const errModelNotAllowedFmt = "该模型不在项目「%s」允许的模型范围内：请在「项目」页调整允许的模型，或换一把 Key"

// projectBudgetActive：Key 所属项目设了周期预算。
func (c *caller) projectBudgetActive() bool {
	return c.Project != nil && c.Project.Period != keyquota.PeriodNone && c.Project.Limit != nil
}

// keyAllows 只看 Key 自己的模型范围。
func (c *caller) keyAllows(model string) bool {
	if c.ModelScope == nil {
		return true
	}
	for _, m := range c.ModelScope {
		if m == model {
			return true
		}
	}
	return false
}

// projectAllows 只看项目的允许模型（未分组或不限为 true）。
func (c *caller) projectAllows(model string) bool {
	if c.Project == nil || c.Project.ModelScope == nil {
		return true
	}
	for _, m := range c.Project.ModelScope {
		if m == model {
			return true
		}
	}
	return false
}

// modelErr 是模型不在范围内的错误：Key 范围内、但项目不允许时点名项目。
func (c *caller) modelErr(model string) *apiErr {
	if c.keyAllows(model) && !c.projectAllows(model) {
		return newErr(httpx.CodeModelNotAllowed, fmt.Sprintf(errModelNotAllowedFmt, c.Project.Name))
	}
	return errModelNotAllowed
}

// projOnlySelf：「只用自营」只来自项目（账号级没开），错误文案要点名项目。
func (c *caller) projOnlySelf() bool {
	return c.Project != nil && c.Project.SelfOnly && !c.acctSelfOnly
}

func (c *caller) noSelfErr() *apiErr {
	if c.projOnlySelf() {
		return newErr(httpx.CodeNoAvailableChannel, fmt.Sprintf("项目「%s」已开启「只用自营挂牌」，该模型当前没有可用的自营挂牌；不会改走第三方卖家", c.Project.Name))
	}
	return errNoSelfOnly
}

func (c *caller) prefSelfConflictErr() *apiErr {
	if c.projOnlySelf() {
		return newErr(httpx.CodeRoutePreferenceConflict, fmt.Sprintf("项目「%s」已开启「只用自营挂牌」，但指定的是第三方卖家的挂牌", c.Project.Name))
	}
	return errPrefSelfConflict
}

// 「只用官方直连」的设置来源：报错文案与 help 按来源分开写，买家按报错能找到开关在哪。
// 账号级优先（账号开着时 Key 上的开关关不掉）；其次 Key 级、项目级；都没开、却要求只用官方直连的是请求头 X-ST-Route。
type officialSrc int

const (
	officialFromHeader officialSrc = iota
	officialFromAccount
	officialFromKey
	officialFromProject
)

func (c *caller) officialSource() officialSrc {
	switch {
	case c.AcctRouteSource == enum.RouteOfficialOnly:
		return officialFromAccount
	case c.KeyRouteSource == enum.RouteOfficialOnly:
		return officialFromKey
	case c.Project != nil && c.Project.OfficialOnly:
		return officialFromProject
	}
	return officialFromHeader
}

// keyEditHelp 是 API Key 页打开这把 Key 编辑框的地址（/buy/keys?edit=key_xxx）。
func (c *caller) keyEditHelp() string {
	if c.KeyID == 0 {
		return "/buy/keys"
	}
	return "/buy/keys?edit=" + ids.Format(ids.APIKey, c.KeyID)
}

func (c *caller) noOfficialErr() *apiErr {
	const tail = "该模型当前没有可用的官方直连挂牌；不会改走中转"
	switch c.officialSource() {
	case officialFromAccount:
		return errNoOfficial
	case officialFromKey:
		e := newErr(httpx.CodeNoOfficialListing, "该 API Key 的来源偏好为「只用官方直连挂牌」，"+tail+"：可在「API Key」页编辑该 Key，改为不限来源")
		e.Help = c.keyEditHelp()
		return e
	case officialFromProject:
		e := newErr(httpx.CodeNoOfficialListing, fmt.Sprintf("项目「%s」已开启「只用官方直连挂牌」，%s", c.Project.Name, tail))
		e.Help = "/buy/projects"
		return e
	}
	e := newErr(httpx.CodeNoOfficialListing, "请求头 X-ST-Route: official-only 要求只用官方直连挂牌，"+tail+"：去掉该请求头即可使用智能路由")
	e.NoHelp = true
	return e
}

func (c *caller) prefConflictErr() *apiErr {
	switch c.officialSource() {
	case officialFromAccount:
		return errPrefConflict
	case officialFromKey:
		e := newErr(httpx.CodeRoutePreferenceConflict, "该 API Key 的来源偏好为「只用官方直连挂牌」，但指定的是中转挂牌")
		e.Help = c.keyEditHelp()
		return e
	case officialFromProject:
		e := newErr(httpx.CodeRoutePreferenceConflict, fmt.Sprintf("项目「%s」已开启「只用官方直连挂牌」，但指定的是中转挂牌", c.Project.Name))
		e.Help = "/buy/projects"
		return e
	}
	e := newErr(httpx.CodeRoutePreferenceConflict, "请求头 X-ST-Route: official-only 要求只用官方直连挂牌，但指定的是中转挂牌")
	e.NoHelp = true
	return e
}

func projectArchivedErr(name string) *apiErr {
	return newErr(httpx.CodeInvalidAPIKey, fmt.Sprintf("API Key 所属项目「%s」已归档，名下 Key 不可用：请把 Key 移到其他项目", name))
}

func projectBudgetErr(name string, p int16, reset time.Time) *apiErr {
	return newErr(httpx.CodeKeyQuotaExceeded, fmt.Sprintf("项目「%s」%s的预算已用尽，将于北京时间 %s 重置：请在「项目」页调高预算、等待重置或把 Key 移出该项目",
		name, periodLabel(p), reset.In(clock.Shanghai).Format("2006-01-02 15:04")))
}

func projResKey(projectID int64) string { return "projres:" + ids.Encode(projectID) }

func projectUsedKey(projectID int64, period int16, start time.Time) string {
	return redisx.Key("gw", "pjused", "v2", ids.Encode(projectID), strconv.Itoa(int(period)), strconv.FormatInt(start.Unix(), 10))
}

// projectUsed 返回项目当前周期的已入账费用（keyquota 口径）与周期终点。先读 Redis 缓存，未命中从 usage_records 重算。
func (g *Gateway) projectUsed(ctx context.Context, projectID int64, period int16, seq int64) (used int64, end time.Time, err error) {
	now := g.now()
	start, end := keyquota.PeriodBounds(period, now)
	// 入账序号与用量在同一事务提交。缓存值带版本，旧请求晚写入也不会被新版本误用。
	key := projectUsedKey(projectID, period, start)
	version := strconv.FormatInt(seq, 10) + ":"
	if g.rdb != nil {
		if v, e := g.rdb.Get(ctx, key).Result(); e == nil {
			if amount, ok := strings.CutPrefix(v, version); ok {
				if n, err := strconv.ParseInt(amount, 10, 64); err == nil && n >= 0 {
					return n, end, nil
				}
			}
		}
	}
	used, err = keyquota.ProjectUsedBetween(ctx, g.db, projectID, start, now)
	if err != nil {
		return 0, end, err
	}
	if g.rdb != nil {
		if e := g.rdb.Set(ctx, key, version+strconv.FormatInt(used, 10), periodUsedTTL).Err(); e != nil {
			g.log.Warn("gateway: project usage cache unavailable", "err", e)
		}
	}
	return used, end, nil
}

// checkProjectBudget 返回扣除本周期已入账金额后的余量，以及下次重置时间。
// 在途金额随并发变化，预检只做快速拦截，预留时再按同一余量做原子判断。
func (x *exchange) checkProjectBudget() (int64, time.Time, *apiErr) {
	c := x.c
	if !c.projectBudgetActive() {
		return 0, time.Time{}, nil
	}
	used, end, err := x.g.projectUsed(x.ctx, c.Project.ID, c.Project.Period, c.Project.BilledSeq)
	if err != nil {
		x.g.log.Error("gateway: project usage failed", "project_id", ids.Encode(c.Project.ID), "err", err)
		return 0, end, errUnavailable
	}
	remaining := *c.Project.Limit - used
	if remaining <= 0 || x.g.peek(x.ctx, projResKey(c.Project.ID)) >= remaining {
		return 0, end, projectBudgetErr(c.Project.Name, c.Project.Period, end)
	}
	return remaining, end, nil
}

// reserveProject 首次预留按 remaining 判断已有在途。换方案时只追加差额，
// 传入 0 跳过准入判断，避免本次请求被自己之前的预留挡住。
func (x *exchange) reserveProject(delta, remaining int64) (bool, func()) {
	if !x.c.projectBudgetActive() || delta <= 0 {
		return true, func() {}
	}
	return x.g.acquireCounter(x.ctx, projResKey(x.c.Project.ID), delta, 0, remaining)
}

// projectMeterID 是计量用的项目 ID（未分组为 0）。
func (c *caller) projectMeterID() int64 {
	if c == nil || c.Project == nil {
		return 0
	}
	return c.Project.ID
}
