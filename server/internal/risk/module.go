// Package risk 是风控事件、关联交易识别、自买拦截、集中度检查、暂停结算。
//
// 本包负责：
//
//	接口（「我的卖出」、「风控事件」）：
//	  GET  /api/console/sell/risk-events（我的账号、资产、挂牌被暂停或暂停结算的原因与复核进度；不返回证据原文与买家身份）
//	  GET  /api/admin/risk-events（view、sort 见 events_ops.go）；POST /api/admin/risk-events/{id}/review（可带一键操作 op）；
//	  GET  /api/admin/related-parties；POST /api/admin/related-parties/{id}/confirm、/dismiss（财务发起、超管复核：请求体带 decision 为复核）
//	  GET  /api/admin/egress/denied（底座分配：上游出站代理拒绝记录）
//	表：risk_events、related_party_links、identity_signals 的比对读取、egress_denied_logs（只读）
//	任务：risk.related_party_scan（自动比对实名证件号、法人、收款账户、付款账户四项哈希，命中打 related_party 暂挂；已确认的对子新成交全额冲正）、
//	  risk.suspect_list（设备、IP、上游主机名信号与互为买卖方的账号对生成「疑似关联」人工抽查清单）、risk.key_spike（Key 用量及来源异常）、
//	  risk.account_groups / risk.account_groups_full（关联账户组增量 / 每日全量，见 accounts.go 与 risk/acctgroup）
//	关联账户：GET /api/admin/account-groups[/summary|/{id}]、POST …/rebuild、…/{id}/exclude-signal、
//	  GET /api/admin/account-signal-exclusions、POST …/{ref}/restore、GET /api/admin/account-suspects、POST …/{id}/confirm|dismiss、
//	  GET /api/admin/staff-identities、PUT …/{staff_id}
//	导出：CheckTransfer（wallet 收入转入前的关联比对与集中度检查）、RecordSelfPurchase（billing 自买兜底记事件）；
//	  底层比对在 risk/riskcore（settlement 锁定对账单前也用）。
//
// 启发式规则（指纹等）的处置上限是「暂停并人工复核」，系统不自动追溯冲正、不自动罚金。
package risk

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/verification"
)

func init() {
	// verification 的验真、巡检命中写风控事件（README「跨模块需求」verification 提出的 RaiseRisk 钩子）
	verification.SetHooks(verification.Hooks{RaiseRisk: raiseFromVerification})
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(settlement.New(d), d.Redis)
	h := httpx.Handle

	r.Console("GET /api/console/sell/risk-events", h(s.handleSellerEvents))

	r.Admin("GET /api/admin/risk-events", app.OperatorFinance, h(s.handleAdminEvents))
	r.Admin("GET /api/admin/risk/sample-preview", app.OperatorFinance, h(s.handleSamplePreview))
	r.Admin("POST /api/admin/risk-events/{id}/review", app.Operator, h(s.handleReviewEventOp(d)))
	r.Admin("GET /api/admin/related-parties", app.Finance, h(s.handleLinks))
	r.Admin("POST /api/admin/related-parties/{id}/confirm", app.Finance, s.handleLinkAction(linkConfirm))
	r.Admin("POST /api/admin/related-parties/{id}/dismiss", app.Finance, s.handleLinkAction(linkDismiss))
	r.Admin("GET /api/admin/egress/denied", app.OperatorSuper, h(s.handleEgressDenied))
	// 关联账户
	registerAccountRoutes(r, s, app.Operator, app.OperatorFinance, app.SuperOnly)
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(settlement.New(d), d.Redis)
	return []app.Job{
		{Name: "risk.related_party_scan", Proc: app.ProcWorker, Every: 10 * time.Minute, Doc: "四项哈希比对关联交易，命中打 related_party 暂挂（A28）",
			Run: func(ctx context.Context) error { _, _, err := s.ScanRelated(ctx, 60); return err }},
		{Name: "risk.suspect_list", Proc: app.ProcWorker, Every: time.Hour, Doc: "设备、IP、上游主机名信号生成疑似关联抽查清单（A28）",
			Run: func(ctx context.Context) error { _, _, err := s.SuspectList(ctx, 35); return err }},
		{Name: "risk.account_groups", Proc: app.ProcWorker, Every: time.Minute, Doc: "关联账户组增量更新、疑似关联计分、同组成交剔除标记与关联暂挂（D46）",
			Run: func(ctx context.Context) error { _, err := s.AccountGroupsTick(ctx); return err }},
		{Name: "risk.account_groups_full", Proc: app.ProcWorker, Every: 24 * time.Hour, Doc: "关联账户组每日全量重建兜底（D46）",
			Run: func(ctx context.Context) error { _, err := s.AccountGroupsFull(ctx, 0); return err }},
		{Name: "risk.auto_close", Proc: app.ProcWorker, Every: time.Minute, Doc: "风控事件自动关闭：仅记录类归档、五类告警条件恢复、质量类暂停解除后关闭（D50 Z25）",
			Run: func(ctx context.Context) error { _, err := s.AutoClose(ctx); return err }},
		{Name: "risk.key_spike", Proc: app.ProcWorker, Every: 5 * time.Minute, Doc: "Key 用量突增及来源地址预警",
			Run: func(ctx context.Context) error { _, err := s.KeySpike(ctx); return err }},
		{Name: "risk.key_4xx_ratio", Proc: app.ProcWorker, Every: 5 * time.Minute, Doc: "单 Key 高比例 4xx 响应告警",
			Run: func(ctx context.Context) error { _, err := s.KeyClientErrors(ctx); return err }},
		{Name: "risk.suspect_expire", Proc: app.ProcWorker, Every: 6 * time.Hour, Doc: "30 天没有新的关联信号的待确认疑似关联自动失效（D84）",
			Run: func(ctx context.Context) error { _, err := s.ExpireStaleSuspects(ctx, s.Clock.Now()); return err }},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数（本模块不碰引擎）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, arg any) {
	w.args = append(w.args, arg)
	w.conds = append(w.conds, strings.ReplaceAll(cond, "?", "$"+itoa(len(w.args))))
}

func itoa(n int) string { return strconv.Itoa(n) }

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

func (w *where) page(p httpx.Page) (string, []any) {
	args := append(append([]any{}, w.args...), p.PageSize, p.Offset())
	return " LIMIT $" + itoa(len(w.args)+1) + " OFFSET $" + itoa(len(w.args)+2), args
}

func (s *Service) listEvents(r *http.Request, f *where, admin bool) (any, error) {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM risk_events`+f.sql(), f.args...).Scan(&total); err != nil {
		return nil, err
	}
	lim, args := f.page(p)
	order := ` ORDER BY created_at DESC, id DESC`
	switch r.URL.Query().Get("sort") {
	case "", "time":
	case "severity":
		// 按处置严重程度，同级先来先处理
		order = ` ORDER BY ` + severitySQL + `, created_at, id`
	default:
		return nil, httpx.BadRequest("sort 取 time 或 severity")
	}
	rows, err := s.DB.Query(ctx, `SELECT `+eventCols+` FROM risk_events`+f.sql()+order+lim, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []EventDTO
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		if !admin {
			e.Evidence = nil // 证据可能含买家身份（关联交易、集中度），卖家侧只看类别与进度
			e.ReviewerID = nil
			e.ReviewerName = nil // 后台账号名不给卖家
			e.SubjectUserID, e.SubjectUserName = nil, nil
			e.QuickOps = []string{} // 一键操作只给管理端
		}
		items = append(items, *e)
	}
	return httpx.NewList(items, total, p), rows.Err()
}

func (s *Service) eventFilters(r *http.Request, f *where) error {
	q := r.URL.Query()
	if v := q.Get("status"); v != "" {
		st, err := enum.ParseRiskStatus(v)
		if err != nil {
			return httpx.BadParam("status 取值不对")
		}
		f.add("status = ?", st)
	}
	if v := strings.TrimSpace(q.Get("rule_code")); v != "" {
		f.add("rule_code = ?", v)
	}
	if q.Get("human") == "true" {
		// 只看需要人判断的待复核（与待办同口径）
		// 每日核对不平推给财务（财务待办「每日核对不平」），运营这里不算
		f.conds = append(f.conds, riskcore.OpsNeedsHumanSQL())
	}
	if c, err := eventViewCond(q.Get("view")); err != nil {
		return err
	} else if c != "" {
		f.conds = append(f.conds, c)
	}
	if v := q.Get("action"); v != "" {
		a, err := enum.ParseRiskAction(v)
		if err != nil {
			return httpx.BadParam("action 取值不对")
		}
		f.add("action = ?", a)
	}
	return nil
}

func (s *Service) handleSellerEvents(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	f := &where{}
	f.args = append(f.args, uid, enum.SubjectUser, enum.SubjectListing, enum.SubjectAsset)
	f.conds = append(f.conds, `((subject_type = $2 AND subject_id = $1)
		OR (subject_type = $3 AND subject_id IN (SELECT id FROM listings WHERE seller_id = $1))
		OR (subject_type = $4 AND subject_id IN (SELECT id FROM assets WHERE seller_id = $1)))`)
	f.conds = append(f.conds, "rule_code NOT IN ('key_usage_spike', 'wash_trade', 'suspect_related')")
	if err := s.eventFilters(r, f); err != nil {
		return err
	}
	out, err := s.listEvents(r, f, false)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) handleAdminEvents(w http.ResponseWriter, r *http.Request) error {
	f := &where{}
	if err := s.eventFilters(r, f); err != nil {
		return err
	}
	q := r.URL.Query()
	// 按编号只取这一条（管理端抽屉链接直达 ?id=rsk_…）
	if v := strings.TrimSpace(q.Get("id")); v != "" {
		id, err := ids.Parse(ids.RiskEvent, v)
		if err != nil {
			return httpx.BadParam("id 格式不对")
		}
		f.add("id = ?", id)
	}
	if v := q.Get("subject_type"); v != "" {
		st, err := enum.ParseRiskSubject(v)
		if err != nil {
			return httpx.BadParam("subject_type 取值不对")
		}
		f.add("subject_type = ?", st)
		if sid := q.Get("subject_id"); sid != "" {
			id, err := ids.Parse(subjectKinds[st], sid)
			if err != nil {
				return httpx.BadParam("subject_id 格式不对")
			}
			f.add("subject_id = ?", id)
		}
	}
	// 用户详情「相关记录」按用户筛（事件对象所属用户：用户本人 / 资产与挂牌的卖家 / Key 的持有人，同列表的 subject_user_id）
	if id, err := settlement.ParseOptionalID(r, "user_id", ids.User); err != nil {
		return err
	} else if id != 0 {
		f.add(eventOwnerSQL+" = ?", id)
	}
	if t, err := settlement.ParseTimeParam(r, "from"); err != nil {
		return err
	} else if t != nil {
		f.add("created_at >= ?", *t)
	}
	if t, err := settlement.ParseTimeParam(r, "to"); err != nil {
		return err
	} else if t != nil {
		f.add("created_at < ?", *t)
	}
	out, err := s.listEvents(r, f, true)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) handleLinks(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := &where{}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParseRiskStatus(v)
		if err != nil {
			return httpx.BadParam("status 取值不对")
		}
		f.add("l.status = ?", st)
	}
	if v := q.Get("signal"); v != "" {
		sig, err := enum.ParseRelatedSignal(v)
		if err != nil {
			return httpx.BadParam("signal 取值不对")
		}
		f.add("l.signal = ?", sig)
	}
	switch q.Get("kind") {
	case "":
	case "auto":
		f.conds = append(f.conds, "l.signal IN (1, 2, 3, 4, 8)")
	case "suspect":
		f.conds = append(f.conds, "l.signal IN (5, 6, 7)")
	default:
		return httpx.BadRequest("kind 取 auto 或 suspect")
	}
	for _, it := range []struct{ name, col string }{{"seller_id", "l.seller_id"}, {"buyer_id", "l.buyer_id"}} {
		if id, err := settlement.ParseOptionalID(r, it.name, ids.User); err != nil {
			return err
		} else if id != 0 {
			f.add(it.col+" = ?", id)
		}
	}
	if q.Get("pending_review") == "true" {
		f.conds = append(f.conds, "l.pending_action IS NOT NULL")
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM related_party_links l`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT `+linkCols+` FROM related_party_links l`+f.sql()+` ORDER BY l.detected_at DESC, l.id DESC`+lim, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []LinkDTO
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return err
		}
		items = append(items, *l)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

type linkBody struct {
	Note     string `json:"note"`
	Decision string `json:"decision"`
}

func (s *Service) handleLinkAction(action int16) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		staff, err := settlement.StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.RelatedParty)
		if err != nil {
			return err
		}
		var b linkBody
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
		if b.Decision != "" {
			out, err := s.ReviewLinkAction(r.Context(), staff, id, action, b.Decision, b.Note)
			if err != nil {
				return err
			}
			httpx.OK(w, out)
			return nil
		}
		out, err := s.RequestLinkAction(r.Context(), staff, id, action, b.Note)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusAccepted, out)
		return nil
	})
}

// EgressDenied 是出站代理拒绝的一条记录。
type EgressDenied struct {
	ID        string    `json:"id"`
	Host      string    `json:"host"`
	Port      *int32    `json:"port"`
	IP        *string   `json:"ip"`
	Reason    string    `json:"reason"`
	AssetID   *string   `json:"asset_id"`
	ListingID *string   `json:"listing_id"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Service) handleEgressDenied(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := &where{}
	if v := strings.TrimSpace(q.Get("host")); v != "" {
		f.add("host = ?", strings.ToLower(v))
	}
	for _, it := range []struct {
		name string
		kind ids.Kind
		col  string
	}{{"listing_id", ids.Listing, "listing_id"}, {"asset_id", ids.Asset, "asset_id"}} {
		if id, err := settlement.ParseOptionalID(r, it.name, it.kind); err != nil {
			return err
		} else if id != 0 {
			f.add(it.col+" = ?", id)
		}
	}
	if t, err := settlement.ParseTimeParam(r, "from"); err != nil {
		return err
	} else if t != nil {
		f.add("created_at >= ?", *t)
	}
	if t, err := settlement.ParseTimeParam(r, "to"); err != nil {
		return err
	} else if t != nil {
		f.add("created_at < ?", *t)
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM egress_denied_logs`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT id, host, port, host(ip), reason, asset_id, listing_id, created_at FROM egress_denied_logs`+f.sql()+
		` ORDER BY created_at DESC, id DESC`+lim, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []EgressDenied
	for rows.Next() {
		var e EgressDenied
		var id int64
		var asset, listing *int64
		if err := rows.Scan(&id, &e.Host, &e.Port, &e.IP, &e.Reason, &asset, &listing, &e.CreatedAt); err != nil {
			return err
		}
		e.ID = "egd_" + ids.Encode(id)
		if asset != nil {
			v := ids.Format(ids.Asset, *asset)
			e.AssetID = &v
		}
		if listing != nil {
			v := ids.Format(ids.Listing, *listing)
			e.ListingID = &v
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}
