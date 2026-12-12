package buyerbill

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/file"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// Register 注册接口（由 billing.Register 调用）：
//
//	买家（钱包「账单与开票」页签）：
//	  GET  /api/console/billing/bills                     账单列表 + 本月至今 + 开票说明 + 开票信息是否齐
//	  GET  /api/console/billing/statement?month=2026-10    月度明细 CSV（按模型、按 Key、按项目；任何已结束或进行中的月份都可下）
//	                                                      可选 project_id=prj_…|none 只看某项目 / 未分组
//	  POST /api/console/billing/bills/{id}/apply          一键申请开票 {invoice_type: normal|special}
//	  POST /api/console/billing/bills/{id}/cancel         撤回申请（导出前）
//	  GET  /api/console/billing/bills/{id}/invoice-file   下载财务上传的电子发票
//	财务（管理端「买家开票」）：
//	  GET  /api/admin/buyer-invoices?status=&month=&keyword=
//	  POST /api/admin/buyer-invoices/export               批量导出 {ids?}（不带 ids = 全部已申请）→ {batch, count}
//	  GET  /api/admin/buyer-invoices/batches/{batch}      下载这一批的 CSV（可重复下载）
//	  POST /api/admin/buyer-invoices/{id}/issue           回填发票号 {invoice_no, file_id?}
//	  POST /api/admin/buyer-invoices/{id}/return          退回申请 {reason}
//	  POST /api/admin/buyer-invoices/{id}/red-done        冲红 / 改开已处理 {note, invoice_no?, file_id?}
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d}
	r.Console("GET /api/console/billing/bills", httpx.Handle(h.myBills))
	r.Console("GET /api/console/billing/statement", httpx.Handle(h.myStatement))
	r.Console("POST /api/console/billing/bills/{id}/apply", httpx.Handle(h.apply))
	r.Console("POST /api/console/billing/bills/{id}/cancel", httpx.Handle(h.cancel))
	r.Console("GET /api/console/billing/bills/{id}/invoice-file", httpx.Handle(h.myInvoiceFile))

	r.Admin("GET /api/admin/buyer-invoices", app.Finance, httpx.Handle(h.adminList))
	r.Admin("POST /api/admin/buyer-invoices/export", app.Finance, httpx.Handle(h.adminExport))
	r.Admin("GET /api/admin/buyer-invoices/batches/{batch}", app.Finance, httpx.Handle(h.adminBatch))
	r.Admin("POST /api/admin/buyer-invoices/{id}/issue", app.Finance, httpx.Handle(h.adminIssue))
	r.Admin("POST /api/admin/buyer-invoices/{id}/return", app.Finance, httpx.Handle(h.adminReturn))
	r.Admin("POST /api/admin/buyer-invoices/{id}/red-done", app.Finance, httpx.Handle(h.adminRedDone))
}

// Jobs 返回任务（由 billing.Jobs 追加）。
func Jobs(d *app.Deps) []app.Job {
	return []app.Job{{Name: "billing.buyer_bills", Proc: app.ProcWorker, Every: time.Hour,
		Doc: "D60 Z37：每月 1 日 04:00 后给上月有消费的买家生成月度账单与开票申请草稿（D84 内置规则；在线申请开票由 buyer_invoice_enabled 控制，默认关）；已申请、已导出、已开具的账单重算，退回后提示冲红",
		Run: func(ctx context.Context) error {
			now := nowOf(d)
			n, err := GenerateMonthly(ctx, d, now)
			if n > 0 && d.Log != nil {
				d.Log.Info("billing.buyer_bills", "generated", n)
			}
			if err != nil {
				return err
			}
			m, err := RefreshOpen(ctx, d, now)
			if m > 0 && d.Log != nil {
				d.Log.Info("billing.buyer_bills", "red_flagged", m)
			}
			return err
		}}}
}

type handlers struct{ d *app.Deps }

// bom 是 UTF-8 BOM（Excel 直接打开不乱码）。
const bom = "\xef\xbb\xbf"

// BillDTO 是一张账单。
type BillDTO struct {
	ID                string         `json:"id"`
	Month             string         `json:"month"`
	UserID            string         `json:"user_id,omitempty"`
	UserName          string         `json:"user_name,omitempty"`
	ReqN              int64          `json:"req_n"`
	ConsumedMicros    int64          `json:"consumed_micros"`
	GiftMicros        int64          `json:"gift_micros"`
	ReturnedMicros    int64          `json:"returned_micros"`
	InvoiceableMicros int64          `json:"invoiceable_micros"`
	InvoiceStatus     string         `json:"invoice_status"`
	InvoiceType       *string        `json:"invoice_type"`
	InvoiceAmount     *int64         `json:"invoice_amount_micros"`
	Title             *titleSnapshot `json:"invoice_title"`
	RequestedAt       *time.Time     `json:"requested_at"`
	ExportBatch       *string        `json:"export_batch,omitempty"`
	ExportedAt        *time.Time     `json:"exported_at"`
	IssuedAt          *time.Time     `json:"issued_at"`
	InvoiceNo         *string        `json:"invoice_no"`
	FileURL           *string        `json:"invoice_file_url"`
	ReturnReason      *string        `json:"return_reason"`
	ReturnedAt        *time.Time     `json:"returned_at"`
	RedNeededMicros   int64          `json:"red_needed_micros"`
	RedNote           *string        `json:"red_note"`
	RedFlaggedAt      *time.Time     `json:"red_flagged_at"`
	RedDoneAt         *time.Time     `json:"red_done_at"`
	GeneratedAt       time.Time      `json:"generated_at"`
	RefreshedAt       time.Time      `json:"refreshed_at"`
	// CanApply / ApplyBlock：买家能不能一键申请、为什么不能（只在买家接口里给）
	CanApply   bool   `json:"can_apply"`
	ApplyBlock string `json:"apply_block,omitempty"`
}

const billCols = `b.id, b.month, b.user_id, b.req_n, b.consumed, b.gift, b.returned, b.invoiceable, b.invoice_status, b.invoice_type, b.invoice_amount,
	b.invoice_title, b.requested_at, b.export_batch, b.exported_at, b.issued_at, b.invoice_no, b.invoice_file_id, b.return_reason, b.returned_at,
	b.red_needed, b.red_note, b.red_flagged_at, b.red_done_at, b.generated_at, b.refreshed_at`

func scanBill(row pgx.Row, admin bool, extra ...any) (BillDTO, int64, error) {
	var b BillDTO
	var id, uid int64
	var month time.Time
	var status int16
	var typ *int16
	var title []byte
	var fileID *int64
	dest := []any{&id, &month, &uid, &b.ReqN, &b.ConsumedMicros, &b.GiftMicros, &b.ReturnedMicros, &b.InvoiceableMicros, &status, &typ, &b.InvoiceAmount,
		&title, &b.RequestedAt, &b.ExportBatch, &b.ExportedAt, &b.IssuedAt, &b.InvoiceNo, &fileID, &b.ReturnReason, &b.ReturnedAt,
		&b.RedNeededMicros, &b.RedNote, &b.RedFlaggedAt, &b.RedDoneAt, &b.GeneratedAt, &b.RefreshedAt}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return b, 0, err
	}
	b.ID, b.Month, b.InvoiceStatus, b.Title = ids.Format(BillKind, id), month.Format("2006-01"), StatusCode(status), parseTitle(title)
	if typ != nil {
		s := "normal"
		if *typ == TypeSpecial {
			s = "special"
		}
		b.InvoiceType = &s
	}
	if fileID != nil {
		u := "/api/console/billing/bills/" + b.ID + "/invoice-file"
		if admin {
			u = file.AdminURL(*fileID)
		}
		b.FileURL = &u
	}
	if admin {
		b.UserID = ids.Format(ids.User, uid)
	} else {
		b.ExportBatch = nil
	}
	return b, uid, nil
}

func currentUser(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

func (h *handlers) setting(ctx context.Context, key, def string) string {
	if h.d.Settings == nil {
		return def
	}
	var v string
	if err := h.d.Settings.Get(ctx, key, &v); err != nil || strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// GET /api/console/billing/bills
func (h *handlers) myBills(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := nowOf(h.d)
	enabled := Enabled(ctx, h.d)
	prof, err := loadProfile(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	// 未导出的先重算一次金额（列表最多 24 张，按买家索引查，量小）
	rows, err := h.d.DB.Query(ctx, `SELECT id FROM buyer_bills WHERE user_id = $1 AND invoice_status IN ($2, $3, $4) AND refreshed_at < $5`,
		uid, StatusDraft, StatusRequested, StatusReturned, now.Add(-10*time.Minute))
	if err != nil {
		return err
	}
	var stale []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		stale = append(stale, id)
	}
	rows.Close()
	for _, id := range stale {
		if err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error { _, err := Refresh(ctx, tx, id, now); return err }); err != nil {
			return err
		}
	}
	list, err := h.d.DB.Query(ctx, `SELECT `+billCols+` FROM buyer_bills b WHERE b.user_id = $1 ORDER BY b.month DESC LIMIT 24`, uid)
	if err != nil {
		return err
	}
	defer list.Close()
	items := []BillDTO{}
	for list.Next() {
		b, _, err := scanBill(list, false)
		if err != nil {
			return err
		}
		b.CanApply, b.ApplyBlock = applyState(b, enabled, prof)
		items = append(items, b)
	}
	if err := list.Err(); err != nil {
		return err
	}
	cur := MonthStart(now)
	t, err := Compute(ctx, h.d.DB, uid, cur)
	if err != nil {
		return err
	}
	// 按项目拆分的消费，project_month=YYYY-MM 选月份（默认本月，近 24 个月内）
	pm := cur
	if v := strings.TrimSpace(r.URL.Query().Get("project_month")); v != "" {
		if pm, err = parseRecentMonth(v, now); err != nil {
			return err
		}
	}
	byProject, err := ComputeByProject(ctx, h.d.DB, uid, pm)
	if err != nil {
		return err
	}
	profile := map[string]any{"filled": prof != nil, "missing_special": missingFor(prof, TypeSpecial)}
	if prof != nil {
		profile["title"], profile["tax_no"] = prof.Title, prof.TaxNo
	}
	httpx.OK(w, map[string]any{"enabled": enabled, "notice": h.setting(ctx, SettingNotice, ""), "profile": profile, "items": items,
		"current":           map[string]any{"month": MonthLabel(cur), "totals": t},
		"project_breakdown": map[string]any{"month": MonthLabel(pm), "items": byProject}})
	return nil
}

func applyState(b BillDTO, enabled bool, prof *titleSnapshot) (bool, string) {
	switch {
	case b.InvoiceStatus != "draft" && b.InvoiceStatus != "returned":
		return false, ""
	case !enabled:
		return false, "在线申请开票暂未开放，需要发票请通过站内信联系平台"
	case b.InvoiceableMicros <= 0:
		return false, "这个月没有可开票金额（消费由赠送余额支付或已退回）"
	case prof == nil:
		return false, "请先在钱包「账单与发票」页签下方的「开票信息」填写发票抬头"
	}
	return true, ""
}

// GET /api/console/billing/statement?month=2026-10：月度明细 CSV（UTF-8 带 BOM，Excel 直接打开）。
func (h *handlers) myStatement(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	now := nowOf(h.d)
	m, err := parseRecentMonth(r.URL.Query().Get("month"), now)
	if err != nil {
		return err
	}
	pf, err := parseProjectFilter(r.Context(), h.d.DB, uid, r.URL.Query().Get("project_id"))
	if err != nil {
		return err
	}
	data, err := statementCSV(r.Context(), h.d.DB, uid, m, now, pf, h.d.Settings.Operator(r.Context()))
	if err != nil {
		return err
	}
	name := "账单_" + MonthLabel(m) + ".csv"
	if pf.active() {
		name = "账单_" + MonthLabel(m) + "_" + strings.NewReplacer("/", "_", "\\", "_").Replace(pf.Name) + ".csv"
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="bill-%s.csv"; filename*=UTF-8''%s`, MonthLabel(m), url.PathEscape(name)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
	return nil
}

func yuan(m int64) string { return money.FormatYuan(money.Micros(m), 2) }

// parseRecentMonth 解析 YYYY-MM，只接受近 24 个月（含本月）。
func parseRecentMonth(v string, now time.Time) (time.Time, error) {
	m, err := ParseMonth(v)
	if err != nil {
		return m, httpx.BadRequest("month 用 YYYY-MM，如 2026-10")
	}
	cur := MonthStart(now)
	if m.After(cur) || m.Before(cur.In(clock.Shanghai).AddDate(-2, 0, 0).UTC()) {
		return m, httpx.BadRequest("只能下载近 24 个月（含本月）的账单")
	}
	return m, nil
}

// parseProjectFilter 解析明细的 project_id：空 = 不筛选；none = 未分组；prj_… 必须是本人的项目（含已归档），否则 404。
func parseProjectFilter(ctx context.Context, q db.Querier, uid int64, v string) (ProjectFilter, error) {
	switch v = strings.TrimSpace(v); v {
	case "":
		return ProjectFilter{}, nil
	case "none":
		return ProjectFilter{Unassigned: true, Name: UnassignedLabel}, nil
	}
	id, err := ids.Parse(ids.Project, v)
	if err != nil {
		return ProjectFilter{}, httpx.BadRequest("project_id 格式不对（prj_… 或 none）")
	}
	var name string
	err = q.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1 AND user_id = $2`, id, uid).Scan(&name)
	if db.IsNoRows(err) {
		return ProjectFilter{}, httpx.NotFound("项目不存在")
	}
	if err != nil {
		return ProjectFilter{}, err
	}
	return ProjectFilter{ID: &id, Name: name}, nil
}

// statementCSV 是月度明细：合计 + 按模型 + 按 Key + 按项目。
// pf 有值时只统计该项目 / 未分组的用量：合计只给请求数、消费、赠送抵扣，退回与可开票金额按账号算、不拆到项目（不写），也不再出「按项目」一节。
// op 是运营主体（账单出具方，写进抬头）。
func statementCSV(ctx context.Context, q db.Querier, uid int64, m, now time.Time, pf ProjectFilter, op settings.OperatorEntity) ([]byte, error) {
	t, err := Compute(ctx, q, uid, m)
	if err != nil {
		return nil, err
	}
	from, to := m, m.In(clock.Shanghai).AddDate(0, 1, 0).UTC()
	pcond, pargs := pf.cond(4)
	if pf.active() {
		t = Totals{}
		if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(u.buyer_cost), 0)::bigint, COALESCE(sum(u.paid_by_gift), 0)::bigint FROM usage_records u
			WHERE u.user_id = $1 AND u.request_time >= $2 AND u.request_time < $3 AND u.billing_state = 1`+pcond,
			append([]any{uid, from, to}, pargs...)...).Scan(&t.ReqN, &t.Consumed, &t.Gift); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	buf.WriteString(bom)
	cw := csv.NewWriter(&buf)
	end := "（本月尚未结束，金额截至导出时）"
	if !now.Before(to) {
		end = ""
	}
	_ = cw.Write([]string{"账期", MonthLabel(m) + end})
	_ = cw.Write([]string{"出具方", op.Name})
	_ = cw.Write([]string{"出具方统一社会信用代码", op.USCC})
	_ = cw.Write([]string{"买家 ID", ids.Format(ids.User, uid)})
	_ = cw.Write([]string{"导出时间", now.In(clock.Shanghai).Format("2006-01-02 15:04:05")})
	if pf.active() {
		_ = cw.Write([]string{"项目", csvx.Text(pf.Name)})
	}
	_ = cw.Write([]string{"已计费请求数", strconv.FormatInt(t.ReqN, 10)})
	_ = cw.Write([]string{"消费合计（元）", yuan(t.Consumed)})
	_ = cw.Write([]string{"其中赠送余额抵扣（元）", yuan(t.Gift)})
	if pf.active() {
		_ = cw.Write([]string{"说明", "以上只统计该项目的用量；争议退回、不结算退回与可开票金额按账号计算，不拆到项目，请看不带项目筛选的整月明细。"})
	} else {
		_ = cw.Write([]string{"其后争议退回 / 不结算退回（元）", yuan(t.Returned)})
		_ = cw.Write([]string{"可开票金额（元）", yuan(t.Invoiceable)})
	}
	_ = cw.Write([]string{})
	head := []string{"请求数", "输入 tokens", "输出 tokens", "缓存读 tokens", "缓存写 tokens", "消费（元）", "其中赠送抵扣（元）"}
	write := func(title string, first []string, sql string) error {
		_ = cw.Write([]string{title})
		_ = cw.Write(append(first, head...))
		rows, err := q.Query(ctx, sql, append([]any{uid, from, to}, pargs...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a, b string
			var n, in, out, cr, cwt, cost, gift int64
			if err := rows.Scan(&a, &b, &n, &in, &out, &cr, &cwt, &cost, &gift); err != nil {
				return err
			}
			rec := []string{csvx.Text(a)}
			if len(first) == 2 {
				if title == "按项目" && b != "" { // 项目 ID 转成 prj_…
					if v, err := strconv.ParseInt(b, 10, 64); err == nil {
						b = ids.Format(ids.Project, v)
					}
				}
				rec = append(rec, csvx.Text(b))
			}
			_ = cw.Write(append(rec, strconv.FormatInt(n, 10), strconv.FormatInt(in, 10), strconv.FormatInt(out, 10), strconv.FormatInt(cr, 10),
				strconv.FormatInt(cwt, 10), money.FormatYuan(money.Micros(cost), 6), money.FormatYuan(money.Micros(gift), 6)))
		}
		_ = cw.Write([]string{})
		return rows.Err()
	}
	const agg = `count(*), COALESCE(sum(u.in_tokens), 0)::bigint, COALESCE(sum(u.out_tokens), 0)::bigint, COALESCE(sum(u.cache_read_tokens), 0)::bigint,
		COALESCE(sum(u.cache_write_tokens), 0)::bigint, COALESCE(sum(u.buyer_cost), 0)::bigint, COALESCE(sum(u.paid_by_gift), 0)::bigint`
	if err := write("按模型", []string{"模型"}, `SELECT u.model_code, '', `+agg+` FROM usage_records u
		WHERE u.user_id = $1 AND u.request_time >= $2 AND u.request_time < $3 AND u.billing_state = 1`+pcond+` GROUP BY u.model_code ORDER BY 8 DESC, 1`); err != nil {
		return nil, err
	}
	if err := write("按 Key", []string{"Key 名称", "Key"}, `SELECT COALESCE(k.name, '（已删除或无 Key）'), COALESCE(k.key_prefix || '…' || k.key_tail, ''), `+agg+`
		FROM usage_records u LEFT JOIN api_keys k ON k.id = u.api_key_id
		WHERE u.user_id = $1 AND u.request_time >= $2 AND u.request_time < $3 AND u.billing_state = 1`+pcond+`
		GROUP BY u.api_key_id, k.name, k.key_prefix, k.key_tail ORDER BY 8 DESC, 1`); err != nil {
		return nil, err
	}
	// 按项目（请求当时 Key 所属的项目，usage_records.project_id；未分组单列一行）
	if !pf.active() {
		if err := write("按项目", []string{"项目", "项目 ID"}, `SELECT COALESCE(p.name, CASE WHEN u.project_id IS NULL THEN '`+UnassignedLabel+`' ELSE '（项目已不存在）' END),
			COALESCE(u.project_id::text, ''), `+agg+`
			FROM usage_records u LEFT JOIN projects p ON p.id = u.project_id AND p.user_id = u.user_id
			WHERE u.user_id = $1 AND u.request_time >= $2 AND u.request_time < $3 AND u.billing_state = 1
			GROUP BY u.project_id, p.name ORDER BY 8 DESC, 1`); err != nil {
			return nil, err
		}
	}
	_ = cw.Write([]string{"说明", "消费按请求发生时间（北京时间）归月；逐笔金额保留 6 位小数，可开票金额按分四舍五入；赠送余额支付的部分不开票。"})
	cw.Flush()
	return buf.Bytes(), cw.Error()
}

type applyReq struct {
	InvoiceType string `json:"invoice_type"` // normal（电子普通发票，默认）/ special（增值税专用发票）
}

func lockOwnBill(ctx context.Context, tx pgx.Tx, id, uid int64) (int16, error) {
	var owner int64
	var st int16
	err := tx.QueryRow(ctx, `SELECT user_id, invoice_status FROM buyer_bills WHERE id = $1 FOR UPDATE`, id).Scan(&owner, &st)
	if db.IsNoRows(err) || (err == nil && owner != uid) {
		return 0, httpx.NotFound("账单不存在")
	}
	return st, err
}

// POST /api/console/billing/bills/{id}/apply：一键申请开票（抬头取「开票信息」，申请时快照；金额 = 重算后的可开票金额）。
func (h *handlers) apply(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", BillKind)
	if err != nil {
		return err
	}
	var req applyReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	typ := TypeNormal
	switch req.InvoiceType {
	case "", "normal":
	case "special":
		typ = TypeSpecial
	default:
		return httpx.BadRequest("invoice_type 取 normal 或 special")
	}
	ctx := r.Context()
	if !Enabled(ctx, h.d) {
		return httpx.E(httpx.CodeForbidden, "在线申请开票暂未开放，需要发票请通过站内信联系平台")
	}
	now := nowOf(h.d)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		st, err := lockOwnBill(ctx, tx, id, uid)
		if err != nil {
			return err
		}
		if st != StatusDraft && st != StatusReturned {
			return httpx.Conflict("这张账单已经申请过开票")
		}
		if _, err := Refresh(ctx, tx, id, now); err != nil {
			return err
		}
		prof, err := loadProfile(ctx, tx, uid)
		if err != nil {
			return err
		}
		if prof == nil {
			return httpx.E(httpx.CodeConflict, "请先在钱包「账单与发票」页签下方的「开票信息」填写发票抬头")
		}
		if miss := missingFor(prof, typ); len(miss) > 0 {
			return httpx.E(httpx.CodeConflict, "开专用发票还需要在开票信息里填：税号、地址、电话、开户行、银行账号（缺 "+strings.Join(miss, "、")+"）")
		}
		var amt int64
		if err := tx.QueryRow(ctx, `SELECT invoiceable FROM buyer_bills WHERE id = $1`, id).Scan(&amt); err != nil {
			return err
		}
		if amt <= 0 {
			return httpx.Conflict("这个月没有可开票金额")
		}
		snap, _ := json.Marshal(prof)
		if _, err := tx.Exec(ctx, `UPDATE buyer_bills SET invoice_status = $2, invoice_type = $3, invoice_amount = $4, invoice_title = $5, requested_at = $6,
			return_reason = NULL, returned_at = NULL, returned_by = NULL, updated_at = $6 WHERE id = $1`, id, StatusRequested, typ, amt, snap, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "buyer_bill.apply", ObjectType: "buyer_bill", ObjectID: ids.Format(BillKind, id),
			After: map[string]any{"invoice_type": req.InvoiceType, "amount_micros": amt, "title": prof.Title}})
	})
	if err != nil {
		return err
	}
	return h.writeOwn(w, r.Context(), id, uid)
}

// POST /api/console/billing/bills/{id}/cancel：导出前可以撤回。
func (h *handlers) cancel(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", BillKind)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := nowOf(h.d)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		st, err := lockOwnBill(ctx, tx, id, uid)
		if err != nil {
			return err
		}
		if st != StatusRequested {
			return httpx.Conflict("只有「已申请」、财务还没导出的可以撤回；已导出的请通过站内信联系平台")
		}
		if _, err := tx.Exec(ctx, `UPDATE buyer_bills SET invoice_status = $2, invoice_type = NULL, invoice_amount = NULL, invoice_title = NULL,
			requested_at = NULL, updated_at = $3 WHERE id = $1`, id, StatusDraft, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "buyer_bill.cancel", ObjectType: "buyer_bill", ObjectID: ids.Format(BillKind, id)})
	})
	if err != nil {
		return err
	}
	return h.writeOwn(w, ctx, id, uid)
}

func (h *handlers) writeOwn(w http.ResponseWriter, ctx context.Context, id, uid int64) error {
	b, _, err := scanBill(h.d.DB.QueryRow(ctx, `SELECT `+billCols+` FROM buyer_bills b WHERE b.id = $1 AND b.user_id = $2`, id, uid), false)
	if err != nil {
		return err
	}
	prof, err := loadProfile(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	b.CanApply, b.ApplyBlock = applyState(b, Enabled(ctx, h.d), prof)
	httpx.OK(w, b)
	return nil
}

// GET /api/console/billing/bills/{id}/invoice-file
func (h *handlers) myInvoiceFile(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", BillKind)
	if err != nil {
		return err
	}
	var fid *int64
	err = h.d.DB.QueryRow(r.Context(), `SELECT invoice_file_id FROM buyer_bills WHERE id = $1 AND user_id = $2 AND invoice_status = $3`, id, uid, StatusIssued).Scan(&fid)
	if db.IsNoRows(err) || (err == nil && fid == nil) {
		return httpx.NotFound("发票文件不存在")
	}
	if err != nil {
		return err
	}
	f, err := file.Get(r.Context(), h.d.DB, *fid)
	if err != nil {
		return err
	}
	return file.Serve(w, r, h.d.Storage, f)
}

// ---- 财务 ----

var adminStatus = map[string]string{
	"requested": fmt.Sprintf("b.invoice_status = %d", StatusRequested),
	"exported":  fmt.Sprintf("b.invoice_status = %d", StatusExported),
	"issued":    fmt.Sprintf("b.invoice_status IN (%d, %d)", StatusIssued, StatusVoided), // 已冲红作废的也在「已开具」里看
	"returned":  fmt.Sprintf("b.invoice_status = %d", StatusReturned),
	"red":       "b.red_flagged_at IS NOT NULL AND b.red_done_at IS NULL",
	"all":       fmt.Sprintf("b.invoice_status <> %d", StatusDraft),
}

// GET /api/admin/buyer-invoices?status=requested|exported|issued|returned|red|all&month=2026-10&keyword=
func (h *handlers) adminList(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	st := q.Get("status")
	if st == "" {
		st = "requested"
	}
	cond, ok := adminStatus[st]
	if !ok {
		return httpx.BadRequest("status 取 requested、exported、issued、returned、red、all")
	}
	var month *time.Time
	if s := q.Get("month"); s != "" {
		m, err := ParseMonth(s)
		if err != nil {
			return httpx.BadRequest("month 用 YYYY-MM")
		}
		md := monthDate(m)
		month = &md
	}
	var kw *string
	if s := strings.TrimSpace(q.Get("keyword")); s != "" {
		kw = &s
	}
	where := cond + ` AND ($1::date IS NULL OR b.month = $1) AND ($2::text IS NULL OR b.invoice_title->>'title' ILIKE '%' || $2 || '%' OR b.invoice_no = $2)`
	ctx := r.Context()
	var total, amt int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*), COALESCE(sum(b.invoice_amount), 0)::bigint FROM buyer_bills b WHERE `+where, month, kw).Scan(&total, &amt); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT `+billCols+`, `+market.AdminSellerNameSQL("b.user_id")+` FROM buyer_bills b WHERE `+where+`
		ORDER BY b.requested_at NULLS LAST, b.id LIMIT $3 OFFSET $4`, month, kw, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []BillDTO{}
	for rows.Next() {
		var name string
		b, _, err := scanBill(rows, true, &name)
		if err != nil {
			return err
		}
		b.UserName = name
		items = append(items, b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	counts := map[string]int64{}
	for k, c := range adminStatus {
		if k == "all" {
			continue
		}
		var n int64
		if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM buyer_bills b WHERE `+c).Scan(&n); err != nil {
			return err
		}
		counts[k] = n
	}
	httpx.OK(w, map[string]any{"items": items, "total": total, "page": pg.Page, "page_size": pg.PageSize, "amount_micros": amt, "counts": counts,
		"enabled": Enabled(ctx, h.d)})
	return nil
}

func staffOf(r *http.Request) (int64, error) {
	s := auth.StaffSession(r.Context())
	if s == nil {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return s.SubjectID, nil
}

type exportReq struct {
	IDs []string `json:"ids"`
}

// POST /api/admin/buyer-invoices/export：把已申请的（或指定的几张）标为已导出、编一个批次号；CSV 用 GET batches/{batch} 下载。
func (h *handlers) adminExport(w http.ResponseWriter, r *http.Request) error {
	staff, err := staffOf(r)
	if err != nil {
		return err
	}
	var req exportReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	if len(req.IDs) > 500 {
		return httpx.BadRequest("一次最多导出 500 张")
	}
	var list []int64
	for _, s := range req.IDs {
		id, err := ids.Parse(BillKind, s)
		if err != nil {
			return httpx.BadRequest("ids 里有不对的账单号：" + s)
		}
		list = append(list, id)
	}
	ctx := r.Context()
	now := nowOf(h.d)
	// 后缀用整条新 ID：ID 的高位是时间戳，只取前几位同一秒（甚至同一两小时）里都一样，两次导出会合进同一个批次
	batch := "BI" + now.In(clock.Shanghai).Format("20060102150405") + "-" + ids.Encode(ids.New())
	var n int64
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var tag pgconnTag
		var err error
		if len(list) == 0 {
			tag, err = tx.Exec(ctx, `UPDATE buyer_bills SET invoice_status = $1, export_batch = $2, exported_at = $3, exported_by = $4, updated_at = $3
				WHERE id IN (SELECT id FROM buyer_bills WHERE invoice_status = $5 ORDER BY requested_at, id LIMIT 500)`, StatusExported, batch, now, staff, StatusRequested)
		} else {
			tag, err = tx.Exec(ctx, `UPDATE buyer_bills SET invoice_status = $1, export_batch = $2, exported_at = $3, exported_by = $4, updated_at = $3
				WHERE id = ANY($6) AND invoice_status = $5`, StatusExported, batch, now, staff, StatusRequested, list)
		}
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		if n == 0 {
			return httpx.Conflict("没有可导出的开票申请（只有「已申请」的能导出）")
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "buyer_bill.export", ObjectType: "buyer_bill_batch", ObjectID: batch, After: map[string]any{"count": n}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"batch": batch, "count": n, "download_url": "/api/admin/buyer-invoices/batches/" + batch})
	return nil
}

type pgconnTag interface{ RowsAffected() int64 }

// GET /api/admin/buyer-invoices/batches/{batch}：开票平台导入用的 CSV（可重复下载）。
func (h *handlers) adminBatch(w http.ResponseWriter, r *http.Request) error {
	batch := r.PathValue("batch")
	if batch == "" || len(batch) > 40 {
		return httpx.NotFound("批次不存在")
	}
	ctx := r.Context()
	rows, err := h.d.DB.Query(ctx, `SELECT `+billCols+`, `+market.AdminSellerNameSQL("b.user_id")+` FROM buyer_bills b WHERE b.export_batch = $1 ORDER BY b.requested_at, b.id`, batch)
	if err != nil {
		return err
	}
	defer rows.Close()
	item := h.setting(ctx, SettingItemName, "*信息技术服务*模型调用服务费")
	var buf bytes.Buffer
	buf.WriteString(bom)
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{"申请单号", "买家 ID", "买家", "账期", "发票类型", "购买方名称", "购买方税号", "购买方地址", "购买方电话", "开户行", "银行账号",
		"收票邮箱", "商品和服务名称", "金额（元，含税）", "备注"})
	n := 0
	for rows.Next() {
		var name string
		b, _, err := scanBill(rows, true, &name)
		if err != nil {
			return err
		}
		t := b.Title
		if t == nil {
			t = &titleSnapshot{}
		}
		typ := "电子普通发票"
		if b.InvoiceType != nil && *b.InvoiceType == "special" {
			typ = "增值税专用发票"
		}
		amt := int64(0)
		if b.InvoiceAmount != nil {
			amt = *b.InvoiceAmount
		}
		note := "SpeedToken " + b.Month + " 模型调用消费"
		if b.RedNote != nil && b.RedDoneAt == nil {
			note += "；" + *b.RedNote
		}
		// 抬头、地址、开户行等是买家自填文本，按口径过 csvx.Text 防公式注入
		// （财务用 Excel / WPS 打开这份导入文件时不执行买家写的 =HYPERLINK、DDE 等）
		ct := csvx.Text
		_ = cw.Write([]string{b.ID, b.UserID, ct(name), b.Month, typ, ct(t.Title), ct(t.TaxNo), ct(t.Address), ct(t.Phone), ct(t.BankName),
			ct(t.BankAccount), ct(t.Email), ct(item), yuan(amt), ct(note)})
		n++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n == 0 {
		return httpx.NotFound("批次不存在")
	}
	cw.Flush()
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "buyer_bill.export_download", ObjectType: "buyer_bill_batch", ObjectID: batch,
		After: map[string]any{"count": n}}); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="buyer-invoices-%s.csv"; filename*=UTF-8''%s`, batch, url.PathEscape("买家开票_"+batch+".csv")))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
	return nil
}

type issueReq struct {
	InvoiceNo string `json:"invoice_no"`
	FileID    string `json:"file_id"`
	Note      string `json:"note"`
	Reason    string `json:"reason"`
}

func (req *issueReq) fileID(ctx context.Context, q db.Querier) (*int64, error) {
	if strings.TrimSpace(req.FileID) == "" {
		return nil, nil
	}
	id, err := ids.Parse(ids.File, strings.TrimSpace(req.FileID))
	if err != nil {
		return nil, httpx.BadRequest("file_id 不对")
	}
	f, err := file.Get(ctx, q, id)
	if err != nil {
		return nil, httpx.BadRequest("发票文件不存在")
	}
	if f.OwnerType != enum.FileOwnerStaff || f.Purpose != enum.FileInvoice {
		return nil, httpx.BadRequest("请上传用途为「发票」的文件")
	}
	return &id, nil
}

func validInvoiceNo(s string) (string, error) {
	s = strings.TrimSpace(s)
	if n := utf8.RuneCountInString(s); n < 8 || n > 40 {
		return "", httpx.BadRequest("发票号码 8～40 位")
	}
	return s, nil
}

// POST /api/admin/buyer-invoices/{id}/issue：回填发票号（可附电子发票文件），已导出 / 已申请 → 已开具，买家可下载。
func (h *handlers) adminIssue(w http.ResponseWriter, r *http.Request) error {
	staff, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", BillKind)
	if err != nil {
		return err
	}
	var req issueReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	no, err := validInvoiceNo(req.InvoiceNo)
	if err != nil {
		return err
	}
	ctx := r.Context()
	fid, err := req.fileID(ctx, h.d.DB)
	if err != nil {
		return err
	}
	now := nowOf(h.d)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var uid int64
		var st int16
		var month time.Time
		if err := tx.QueryRow(ctx, `SELECT user_id, invoice_status, month FROM buyer_bills WHERE id = $1 FOR UPDATE`, id).Scan(&uid, &st, &month); db.IsNoRows(err) {
			return httpx.NotFound("开票申请不存在")
		} else if err != nil {
			return err
		}
		if st != StatusExported && st != StatusRequested {
			return httpx.Conflict("只有「已申请」或「已导出」的可以回填发票号")
		}
		// 导出后消费全部退回、可开票金额成了 0 的，不能开一张 0 元发票：请退回（作废）这张申请
		var amount int64
		if err := tx.QueryRow(ctx, `SELECT CASE WHEN red_flagged_at IS NOT NULL AND red_done_at IS NULL THEN LEAST(invoice_amount, invoiceable)
			ELSE invoice_amount END FROM buyer_bills WHERE id = $1`, id).Scan(&amount); err != nil {
			return err
		}
		if amount <= 0 {
			return httpx.Conflict("可开票金额为 0，无需开票，请退回该申请")
		}
		// 导出后又有退回的（red_flagged_at 未处理），按标注的新金额开具
		if _, err := tx.Exec(ctx, `UPDATE buyer_bills SET invoice_status = $2, invoice_no = $3, invoice_file_id = $4, issued_at = $5, issued_by = $6,
			invoice_amount = CASE WHEN red_flagged_at IS NOT NULL AND red_done_at IS NULL THEN LEAST(invoice_amount, invoiceable) ELSE invoice_amount END,
			exported_at = COALESCE(exported_at, $5), red_needed = 0, red_note = NULL, red_flagged_at = NULL, updated_at = $5 WHERE id = $1`,
			id, StatusIssued, no, fid, now, staff); err != nil {
			return err
		}
		label := month.Format("2006-01")
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindSystemNotice, Title: label + " 账单发票已开具",
			Body: "发票号码 " + no + "，可在钱包「账单与开票」查看与下载。", Target: "/wallet?tab=bills"}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "buyer_bill.issue", ObjectType: "buyer_bill", ObjectID: ids.Format(BillKind, id),
			After: map[string]any{"invoice_no": no, "has_file": fid != nil}})
	})
	if err != nil {
		return err
	}
	return h.writeAdmin(w, ctx, id)
}

// POST /api/admin/buyer-invoices/{id}/return：退回申请（开票信息有误等），买家改好后可重新申请。
func (h *handlers) adminReturn(w http.ResponseWriter, r *http.Request) error {
	staff, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", BillKind)
	if err != nil {
		return err
	}
	var req issueReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > 300 {
		return httpx.BadRequest("退回原因必填，最多 300 字（会发给买家）")
	}
	ctx := r.Context()
	now := nowOf(h.d)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var uid int64
		var st int16
		var month time.Time
		if err := tx.QueryRow(ctx, `SELECT user_id, invoice_status, month FROM buyer_bills WHERE id = $1 FOR UPDATE`, id).Scan(&uid, &st, &month); db.IsNoRows(err) {
			return httpx.NotFound("开票申请不存在")
		} else if err != nil {
			return err
		}
		if st != StatusRequested && st != StatusExported {
			return httpx.Conflict("只有「已申请」或「已导出」的可以退回")
		}
		if _, err := tx.Exec(ctx, `UPDATE buyer_bills SET invoice_status = $2, return_reason = $3, returned_at = $4, returned_by = $5, export_batch = NULL,
			exported_at = NULL, exported_by = NULL, red_needed = 0, red_note = NULL, red_flagged_at = NULL, updated_at = $4 WHERE id = $1`,
			id, StatusReturned, reason, now, staff); err != nil {
			return err
		}
		label := month.Format("2006-01")
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindSystemNotice, Title: label + " 开票申请被退回",
			Body: "原因：" + reason + "。修改开票信息后可在钱包「账单与开票」重新申请。", Target: "/wallet?tab=bills"}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "buyer_bill.return", ObjectType: "buyer_bill", ObjectID: ids.Format(BillKind, id),
			Before: map[string]any{"status": StatusCode(st)}, After: map[string]any{"reason": reason}})
	})
	if err != nil {
		return err
	}
	return h.writeAdmin(w, ctx, id)
}

// POST /api/admin/buyer-invoices/{id}/red-done：冲红 / 改开已处理（已开具的可带新发票号与文件；开票金额改成当前可开票金额）。
func (h *handlers) adminRedDone(w http.ResponseWriter, r *http.Request) error {
	staff, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", BillKind)
	if err != nil {
		return err
	}
	var req issueReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	note := strings.TrimSpace(req.Note)
	if note == "" || utf8.RuneCountInString(note) > 300 {
		return httpx.BadRequest("处理说明必填，最多 300 字")
	}
	ctx := r.Context()
	var no *string
	if strings.TrimSpace(req.InvoiceNo) != "" {
		s, err := validInvoiceNo(req.InvoiceNo)
		if err != nil {
			return err
		}
		no = &s
	}
	fid, err := req.fileID(ctx, h.d.DB)
	if err != nil {
		return err
	}
	now := nowOf(h.d)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var st int16
		var flagged, done *time.Time
		var inv int64
		if err := tx.QueryRow(ctx, `SELECT invoice_status, red_flagged_at, red_done_at, invoiceable FROM buyer_bills WHERE id = $1 FOR UPDATE`, id).
			Scan(&st, &flagged, &done, &inv); db.IsNoRows(err) {
			return httpx.NotFound("开票申请不存在")
		} else if err != nil {
			return err
		}
		if flagged == nil || done != nil {
			return httpx.Conflict("这张没有待处理的冲红 / 改开")
		}
		// 可开票金额退到 0：只冲红、不重开，不用填号码，状态改成「已冲红作废」
		voided := st == StatusIssued && inv <= 0
		if voided && (no != nil || fid != nil) {
			return httpx.BadRequest("可开票金额已是 0，只需冲红原发票、不用重开，不要填新的发票号码或文件")
		}
		if st == StatusIssued && !voided && no == nil {
			return httpx.BadRequest("已开具的发票冲红后请填重开的发票号码")
		}
		newSt := st
		if voided {
			newSt = StatusVoided
		}
		if _, err := tx.Exec(ctx, `UPDATE buyer_bills SET red_done_at = $2, red_done_by = $3, red_note = $4, invoice_amount = $5,
			invoice_no = COALESCE($6, invoice_no), invoice_file_id = COALESCE($7, invoice_file_id), invoice_status = $8, updated_at = $2 WHERE id = $1`,
			id, now, staff, note, inv, no, fid, newSt); err != nil {
			return err
		}
		if voided {
			var uid int64
			var month time.Time
			if err := tx.QueryRow(ctx, `SELECT user_id, month FROM buyer_bills WHERE id = $1`, id).Scan(&uid, &month); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindSystemNotice, Title: month.Format("2006-01") + " 账单发票已冲红",
				Body: "这个月的消费已全部退回，原发票已冲红作废，不再重开。", Target: "/wallet?tab=bills"}); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "buyer_bill.red_done", ObjectType: "buyer_bill", ObjectID: ids.Format(BillKind, id),
			After: map[string]any{"note": note, "amount_micros": inv, "invoice_no": no, "voided": voided}})
	})
	if err != nil {
		return err
	}
	return h.writeAdmin(w, ctx, id)
}

func (h *handlers) writeAdmin(w http.ResponseWriter, ctx context.Context, id int64) error {
	var name string
	b, _, err := scanBill(h.d.DB.QueryRow(ctx, `SELECT `+billCols+`, `+market.AdminSellerNameSQL("b.user_id")+` FROM buyer_bills b WHERE b.id = $1`, id), true, &name)
	if err != nil {
		return err
	}
	b.UserName = name
	httpx.OK(w, b)
	return nil
}
