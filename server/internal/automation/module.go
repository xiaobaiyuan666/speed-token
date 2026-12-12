package automation

// 模块入口（wiring 的 modules 列表登记为 automation）。
//
//	接口：
//	  GET  /api/admin/auto-actions?rule=&object_type=&object_id=&outcome=done|repeat|tripped&page=（运营、财务、超管）
//	  GET  /api/admin/automation/summary（系统内置规则：今天 / 近 7 天自动处理次数、最近一次；三组熔断当天情况、待复核申请数）
//	  GET  /api/admin/auto-reviews?status=pending|upheld|overturned|all；POST /api/admin/auto-reviews/{id}/decide
//	  GET  /api/console/auto-reviews；POST /api/console/auto-reviews（用户对系统自动做出的不利结论申请人工复核，30 天内）
//	  GET  /api/console/auto-reviews/eligible（本人可以申请复核的系统结论：规则标了 Adverse、系统已办、30 天内、还没申请过）
//	表：auto_actions、auto_breaker_trips、auto_review_requests（迁移 20261116000001）；
//	    auto_sample_runs 与 auto_actions 的 sampled_at / checked_* 列只留历史（删除每周 5% 抽查，不再写入）

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

type handlers struct{ d *app.Deps }

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now()
	}
	return time.Now().UTC()
}

// Register 注册本模块的接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d}
	hh := httpx.Handle
	r.Admin("GET /api/admin/auto-actions", app.OperatorFinance, hh(h.adminActions))
	r.Admin("GET /api/admin/automation/summary", app.OperatorFinance, hh(h.adminSummary))
	r.Admin("GET /api/admin/auto-reviews", app.OperatorFinance, hh(h.adminReviews))
	r.Admin("POST /api/admin/auto-reviews/{id}/decide", app.OperatorFinance, hh(h.adminDecide))
	r.Console("GET /api/console/auto-reviews", hh(h.myReviews))
	r.Console("GET /api/console/auto-reviews/eligible", hh(h.myEligible))
	r.Console("POST /api/console/auto-reviews", hh(h.createReview))
}

// Jobs 返回本模块的定时任务：删除每周抽查（automation.weekly_sample）后没有定时任务。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 本模块不碰引擎。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

var outcomeCodes = map[int16]string{OutcomeDone: "done", OutcomeRepeat: "repeat", OutcomeTripped: "tripped"}

// ActionDTO 是一条系统自动动作。
type ActionDTO struct {
	ID          string          `json:"id"`
	Rule        string          `json:"rule"`
	RuleLabel   string          `json:"rule_label"`
	RuleVersion int             `json:"rule_version"`
	ObjectType  string          `json:"object_type"`
	ObjectID    string          `json:"object_id"`
	UserID      *string         `json:"user_id"`
	UserName    *string         `json:"user_name"`
	Outcome     string          `json:"outcome"`
	Amount      int64           `json:"amount_micros"`
	Fund        bool            `json:"fund"`
	Basis       json.RawMessage `json:"basis"`
	CreatedAt   time.Time       `json:"created_at"`
}

// userNameSQL 是后台列表里用户的简称：昵称，没有时脱敏手机号。
func userNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(btrim(u.nickname), ''), left(u.phone, 3) || '****' || right(u.phone, 4)) FROM users u WHERE u.id = ` + col + `)`
}

func staffNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

const actionCols = `a.id, a.rule, a.rule_version, a.object_type, a.object_id, a.user_id, a.outcome, a.amount, a.fund, a.basis, a.created_at`

func scanAction(row pgx.Row) (ActionDTO, error) {
	var x ActionDTO
	var id int64
	var uid *int64
	var oc int16
	err := row.Scan(&id, &x.Rule, &x.RuleVersion, &x.ObjectType, &x.ObjectID, &uid, &oc, &x.Amount, &x.Fund, &x.Basis, &x.CreatedAt, &x.UserName)
	if err != nil {
		return x, err
	}
	x.ID, x.Outcome, x.RuleLabel = ids.Format(ids.AutoAction, id), outcomeCodes[oc], Label(x.Rule)
	if uid != nil {
		s := ids.Format(ids.User, *uid)
		x.UserID = &s
	}
	return x, nil
}

func (h *handlers) adminActions(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	qs := r.URL.Query()
	var conds []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if s := strings.TrimSpace(qs.Get("rule")); s != "" {
		conds = append(conds, "a.rule = "+arg(s))
	}
	if s := strings.TrimSpace(qs.Get("object_type")); s != "" {
		conds = append(conds, "a.object_type = "+arg(s))
	}
	if s := strings.TrimSpace(qs.Get("object_id")); s != "" {
		conds = append(conds, "a.object_id = "+arg(s))
	}
	if s := strings.TrimSpace(qs.Get("outcome")); s != "" {
		found := false
		for k, v := range outcomeCodes {
			if v == s {
				conds, found = append(conds, "a.outcome = "+arg(k)), true
			}
		}
		if !found {
			return httpx.BadRequest("outcome 取 done / repeat / tripped")
		}
	}
	where := "true"
	if len(conds) > 0 {
		where = strings.Join(conds, " AND ")
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM auto_actions a WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	n := len(args)
	rows, err := h.d.DB.Query(ctx, `SELECT `+actionCols+`, `+userNameSQL("a.user_id")+`
		FROM auto_actions a WHERE `+where+` ORDER BY a.created_at DESC, a.id DESC LIMIT $`+strconv.Itoa(n+1)+` OFFSET $`+strconv.Itoa(n+2),
		append(args, pg.PageSize, pg.Offset())...)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []ActionDTO{}
	for rows.Next() {
		x, err := scanAction(rows)
		if err != nil {
			return err
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

// RuleSummary 是一条系统内置规则的说明与处理情况（没有开关，只读）。
type RuleSummary struct {
	Name      string     `json:"name"`
	Label     string     `json:"label"`
	Desc      string     `json:"desc"`
	Version   int        `json:"version"`
	Fund      bool       `json:"fund"`
	Adverse   bool       `json:"adverse"`           // 不利结论，用户可申请人工复核
	Breaker   string     `json:"breaker,omitempty"` // 计入哪一组单日熔断
	DoneToday int64      `json:"done_today"`        // 今天（北京自然日）系统已办
	Done7d    int64      `json:"done_7d"`
	Manual7d  int64      `json:"manual_7d"` // 近 7 天因反复出现或熔断转人工
	LastAt    *time.Time `json:"last_at"`   // 最近一次系统已办
}

// RuleSummaries 汇总全部登记规则的处理情况（今天、近 7 天、最近一次），按中文名排序。管理端两处共用：
// 运行状态的自动处理总览与「系统设置 › 自动化」只读清单。
func RuleSummaries(ctx context.Context, q db.Querier, now time.Time) ([]RuleSummary, error) {
	type agg struct {
		today, d7, m7 int64
		last          *time.Time
	}
	counts := map[string]agg{}
	// 最近一次不限 7 天：按 rule 取 max(created_at)（auto_actions 有 (rule, created_at) 方向的查询量很小，全表聚合可接受）
	rows, err := q.Query(ctx, `SELECT rule,
			count(*) FILTER (WHERE outcome = 1 AND created_at >= $1),
			count(*) FILTER (WHERE outcome = 1 AND created_at > $2),
			count(*) FILTER (WHERE outcome <> 1 AND created_at > $2),
			max(created_at) FILTER (WHERE outcome = 1)
		FROM auto_actions GROUP BY rule`, BeijingDayStart(now), now.Add(-7*24*time.Hour))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		var a agg
		if err := rows.Scan(&name, &a.today, &a.d7, &a.m7, &a.last); err != nil {
			rows.Close()
			return nil, err
		}
		counts[name] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []RuleSummary{}
	for _, rl := range Rules() {
		c := counts[rl.Name]
		out = append(out, RuleSummary{Name: rl.Name, Label: Label(rl.Name), Desc: rl.Desc, Version: rl.Version, Fund: rl.Fund, Adverse: rl.Adverse,
			Breaker: rl.Breaker, DoneToday: c.today, Done7d: c.d7, Manual7d: c.m7, LastAt: c.last})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out, nil
}

// Summary 是 GET /api/admin/automation/summary 的响应。
type Summary struct {
	Rules          []RuleSummary  `json:"rules"`
	Breakers       []BreakerState `json:"breakers"`
	PendingReviews int64          `json:"pending_reviews"`
	RepeatWindow   int64          `json:"repeat_window_days"`
	RepeatMax      int64          `json:"repeat_max"`
}

func (h *handlers) adminSummary(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	now := h.now()
	var out Summary
	out.RepeatWindow, out.RepeatMax = RepeatParams(ctx, h.d.Settings)
	var err error
	if out.Rules, err = RuleSummaries(ctx, h.d.DB, now); err != nil {
		return err
	}
	if out.Breakers, err = Breakers(ctx, h.d.DB, h.d.Settings, now); err != nil {
		return err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM auto_review_requests WHERE status = 1`).Scan(&out.PendingReviews); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ---- 申请人工复核（第 2 节第 9 条）----

var reviewStatusCodes = map[int16]string{1: "pending", 2: "upheld", 3: "overturned"}

// ReviewDTO 是一条人工复核申请。
type ReviewDTO struct {
	ID          string     `json:"id"`
	RequestNo   string     `json:"request_no"`
	UserID      string     `json:"user_id,omitempty"`   // 管理端
	UserName    *string    `json:"user_name,omitempty"` // 管理端
	Rule        string     `json:"rule"`
	RuleLabel   string     `json:"rule_label"`
	ObjectType  string     `json:"object_type"`
	ObjectID    string     `json:"object_id"`
	Reason      string     `json:"reason"`
	Status      string     `json:"status"`
	Conclusion  *string    `json:"conclusion"`
	HandlerName *string    `json:"handler_name,omitempty"` // 管理端
	HandledAt   *time.Time `json:"handled_at"`
	CreatedAt   time.Time  `json:"created_at"`
	// 被复核的系统结论（管理端）：auto_actions 那一行的依据
	AutoActionID *string         `json:"auto_action_id,omitempty"`
	AutoBasis    json.RawMessage `json:"auto_basis,omitempty"`
}

const reviewCols = `r.id, r.request_no, r.user_id, r.rule, r.object_type, r.object_id, r.reason, r.status, r.conclusion, r.handled_at, r.created_at,
	r.auto_action_id, (SELECT a.basis FROM auto_actions a WHERE a.id = r.auto_action_id)`

func scanReview(row pgx.Row, admin bool) (ReviewDTO, error) {
	var x ReviewDTO
	var id, uid int64
	var st int16
	var aid *int64
	var basis []byte
	var name, handler *string
	err := row.Scan(&id, &x.RequestNo, &uid, &x.Rule, &x.ObjectType, &x.ObjectID, &x.Reason, &st, &x.Conclusion, &x.HandledAt, &x.CreatedAt,
		&aid, &basis, &name, &handler)
	if err != nil {
		return x, err
	}
	x.ID, x.Status, x.RuleLabel = ids.Format(ids.AutoReview, id), reviewStatusCodes[st], Label(x.Rule)
	if admin {
		x.UserID, x.UserName, x.HandlerName = ids.Format(ids.User, uid), name, handler
		if aid != nil {
			s := ids.Format(ids.AutoAction, *aid)
			x.AutoActionID = &s
		}
		if len(basis) > 0 {
			x.AutoBasis = basis
		}
	}
	return x, nil
}

func (h *handlers) loadReviews(ctx context.Context, q db.Querier, where string, args []any, admin bool, limit, offset int) ([]ReviewDTO, error) {
	n := len(args)
	rows, err := q.Query(ctx, `SELECT `+reviewCols+`, `+userNameSQL("r.user_id")+`, `+staffNameSQL("r.handler_id")+`
		FROM auto_review_requests r WHERE `+where+` ORDER BY CASE WHEN r.status = 1 THEN 0 ELSE 1 END, r.created_at DESC
		LIMIT $`+strconv.Itoa(n+1)+` OFFSET $`+strconv.Itoa(n+2), append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewDTO{}
	for rows.Next() {
		x, err := scanReview(rows, admin)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (h *handlers) listReviews(w http.ResponseWriter, r *http.Request, where string, args []any, admin bool) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM auto_review_requests r WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	items, err := h.loadReviews(ctx, h.d.DB, where, args, admin, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

func (h *handlers) myReviews(w http.ResponseWriter, r *http.Request) error {
	uid, _ := auth.UserID(r.Context())
	return h.listReviews(w, r, `r.user_id = $1`, []any{uid}, false)
}

func (h *handlers) adminReviews(w http.ResponseWriter, r *http.Request) error {
	switch s := r.URL.Query().Get("status"); s {
	case "", "pending":
		return h.listReviews(w, r, `r.status = 1`, nil, true)
	case "upheld":
		return h.listReviews(w, r, `r.status = 2`, nil, true)
	case "overturned":
		return h.listReviews(w, r, `r.status = 3`, nil, true)
	case "all":
		return h.listReviews(w, r, `true`, nil, true)
	default:
		return httpx.BadRequest("status 取 pending / upheld / overturned / all")
	}
}

type createReviewReq struct {
	ObjectType string `json:"object_type"`
	ObjectID   string `json:"object_id"`
	Reason     string `json:"reason"`
}

// POST /api/console/auto-reviews：对系统自动做出的、涉及本人的结论申请人工复核。
// 只有该对象上有一条「系统已办」且受影响用户是本人的自动动作才能申请；同一对象同时只有一条待复核。
func (h *handlers) createReview(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, _ := auth.UserID(ctx)
	var req createReviewReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	req.ObjectType, req.ObjectID, req.Reason = strings.TrimSpace(req.ObjectType), strings.TrimSpace(req.ObjectID), strings.TrimSpace(req.Reason)
	if req.ObjectType == "" || req.ObjectID == "" {
		return httpx.BadRequest("object_type、object_id 必填（站内信里「申请人工复核」带过来的那一单）")
	}
	if n := utf8.RuneCountInString(req.Reason); n < 5 || n > 1000 {
		return httpx.BadRequest("复核理由 5～1000 字")
	}
	now := h.now()
	var out ReviewDTO
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var aid int64
		var rule string
		err := tx.QueryRow(ctx, `SELECT id, rule FROM auto_actions WHERE object_type = $1 AND object_id = $2 AND user_id = $3 AND outcome = 1
			AND rule = ANY($4) AND created_at > $5
			ORDER BY created_at DESC, id DESC LIMIT 1`, req.ObjectType, req.ObjectID, uid, AdverseRuleNames(), now.Add(-ReviewWindowDays*24*time.Hour)).Scan(&aid, &rule)
		if db.IsNoRows(err) {
			return httpx.NotFound(fmt.Sprintf("这一单没有系统自动做出的、对你不利的结论（或已超过 %d 天），不需要申请人工复核", ReviewWindowDays))
		}
		if err != nil {
			return err
		}
		id := ids.New()
		no := ids.NewNo("AR")
		_, err = tx.Exec(ctx, `INSERT INTO auto_review_requests (id, request_no, user_id, rule, object_type, object_id, auto_action_id, reason, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)`, id, no, uid, rule, req.ObjectType, req.ObjectID, aid, req.Reason, now)
		if db.IsUniqueViolation(err, "auto_review_requests_open_uq") {
			return httpx.Conflict("这一单已经申请过人工复核，正在处理")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "auto_review.create", ObjectType: "auto_review", ObjectID: ids.Format(ids.AutoReview, id),
			After: map[string]any{"rule": rule, "object": req.ObjectType + ":" + req.ObjectID, "auto_action_id": ids.Format(ids.AutoAction, aid)}}); err != nil {
			return err
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindAutoReview, Title: "已收到你的人工复核申请",
			Body:   fmt.Sprintf("你对系统自动结论（%s）的人工复核申请 %s 已提交，工作人员复核后会站内信告诉你结果。", Label(rule), no),
			Target: "/account?tab=auto-reviews"}); err != nil {
			return err
		}
		items, err := h.loadReviews(ctx, tx, `r.id = $1`, []any{id}, false, 1, 0)
		if err == nil && len(items) == 1 {
			out = items[0]
		}
		return err
	})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

type decideReq struct {
	Decision   string `json:"decision"` // uphold（维持系统结论）| overturn（改判）
	Conclusion string `json:"conclusion"`
}

// POST /api/admin/auto-reviews/{id}/decide：人工复核结论覆盖系统结论（记审计、站内信告诉用户）。
// 改判后的具体处理（重新查验、恢复、退款等）在对应业务页面按原流程做，这里只登记结论。
func (h *handlers) adminDecide(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", ids.AutoReview)
	if err != nil {
		return err
	}
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	req.Conclusion = strings.TrimSpace(req.Conclusion)
	var st int16
	switch req.Decision {
	case "uphold":
		st = 2
	case "overturn":
		st = 3
	default:
		return httpx.BadRequest("decision 取 uphold（维持系统结论）或 overturn（改判）")
	}
	if n := utf8.RuneCountInString(req.Conclusion); n < 5 || n > 2000 {
		return httpx.BadRequest("复核结论 5～2000 字（用户能看到）")
	}
	s := auth.StaffSession(ctx)
	if s == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	now := h.now()
	var out ReviewDTO
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var cur int16
		var uid int64
		var no, rule string
		if err := tx.QueryRow(ctx, `SELECT status, user_id, request_no, rule FROM auto_review_requests WHERE id = $1 FOR UPDATE`, id).Scan(&cur, &uid, &no, &rule); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("复核申请不存在")
			}
			return err
		}
		if cur != 1 {
			return httpx.Conflict("这条申请已经复核过")
		}
		if _, err := tx.Exec(ctx, `UPDATE auto_review_requests SET status = $2, handler_id = $3, conclusion = $4, handled_at = $5, updated_at = $5 WHERE id = $1`,
			id, st, s.SubjectID, req.Conclusion, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "auto_review.decide", ObjectType: "auto_review", ObjectID: ids.Format(ids.AutoReview, id),
			Before: map[string]any{"status": "pending"}, After: map[string]any{"status": reviewStatusCodes[st], "conclusion": req.Conclusion, "rule": rule}}); err != nil {
			return err
		}
		title := "人工复核结论：维持系统结论"
		if st == 3 {
			title = "人工复核结论：已改判"
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindAutoReview, Title: title,
			Body: fmt.Sprintf("你的人工复核申请 %s（%s）已复核：%s", no, Label(rule), req.Conclusion), Target: "/account?tab=auto-reviews"}); err != nil {
			return err
		}
		items, err := h.loadReviews(ctx, tx, `r.id = $1`, []any{id}, true, 1, 0)
		if err == nil && len(items) == 1 {
			out = items[0]
		}
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ReviewWindowDays 是系统自动结论之后可以申请人工复核的天数。
const ReviewWindowDays = 30

// EligibleDTO 是一条可以申请人工复核的系统自动结论。
type EligibleDTO struct {
	Rule       string    `json:"rule"`
	RuleLabel  string    `json:"rule_label"`
	ObjectType string    `json:"object_type"`
	ObjectID   string    `json:"object_id"`
	CreatedAt  time.Time `json:"created_at"`
}

// GET /api/console/auto-reviews/eligible：本人近 ReviewWindowDays 天内、对本人不利、还没申请过复核的系统自动结论
// （「人工复核申请」页签直接打开时从这里选一单申请，不依赖站内信链接）。最多 50 条。
func (h *handlers) myEligible(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, _ := auth.UserID(ctx)
	rows, err := h.d.DB.Query(ctx, `SELECT DISTINCT ON (a.object_type, a.object_id) a.rule, a.object_type, a.object_id, a.created_at
		FROM auto_actions a WHERE a.user_id = $1 AND a.outcome = 1 AND a.rule = ANY($2) AND a.created_at > $3
		  AND NOT EXISTS (SELECT 1 FROM auto_review_requests r WHERE r.user_id = a.user_id AND r.object_type = a.object_type AND r.object_id = a.object_id)
		ORDER BY a.object_type, a.object_id, a.created_at DESC LIMIT 50`, uid, AdverseRuleNames(), h.now().Add(-ReviewWindowDays*24*time.Hour))
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []EligibleDTO{}
	for rows.Next() {
		var x EligibleDTO
		if err := rows.Scan(&x.Rule, &x.ObjectType, &x.ObjectID, &x.CreatedAt); err != nil {
			return err
		}
		x.RuleLabel = Label(x.Rule)
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

// ReviewEntry 是站内信里「申请人工复核」入口的统一文案（各业务包写不利的系统自动结论时拼在正文末尾）。
func ReviewEntry() string {
	return fmt.Sprintf("如有异议，可点这条消息申请人工复核（%d 天内；也可在「账号 › 人工复核申请」页签的「可以申请复核的系统结论」里找到这一单），结论以人工复核为准。", ReviewWindowDays)
}

// ReviewTarget 是站内信「申请人工复核」的跳转地址（前端 /account 的「人工复核申请」页签，带上对象预填）。
func ReviewTarget(objectType, objectID string) string {
	return "/account?tab=auto-reviews&object_type=" + url.QueryEscape(objectType) + "&object_id=" + url.QueryEscape(objectID)
}

// WithReviewEntry 给一条不利的系统自动结论的站内信补上复核入口：正文末尾拼 ReviewEntry，跳转改成 ReviewTarget。
// 规则标了 Adverse 的业务包发结论通知时统一经这里，免得只拼文案不带链接。
func WithReviewEntry(m notify.Message, objectType, objectID string) notify.Message {
	m.Body = strings.TrimSpace(m.Body + " " + ReviewEntry())
	m.Target = ReviewTarget(objectType, objectID)
	return m
}
