package market

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/acctgroup"
)

// 管理端「卖家等级」：列表、汇总、详情（每日得分曲线、观察 / 暂停原因、买家分散度）、单卖家重算。
// 人工调整的接口在 grade_override.go。

// AdminGradeRow 是管理端等级列表的一行。Detail 是存库的完整等级（各项指标与阈值对照），前端从里面取各项得分。
type AdminGradeRow struct {
	SellerID        string           `json:"seller_id"`
	DisplayName     string           `json:"display_name"`
	Grade           SellerGradeCode  `json:"grade"`
	FormulaGrade    SellerGradeCode  `json:"formula_grade"`
	PrevGrade       *SellerGradeCode `json:"prev_grade"`
	IsNew           bool             `json:"is_new"`
	GradeDay        string           `json:"grade_day"`
	ComputedAt      time.Time        `json:"computed_at"`
	ChangedAt       time.Time        `json:"changed_at"`
	Override        *OverrideBrief   `json:"override"`
	PendingOverride bool             `json:"pending_override"`
	Detail          json.RawMessage  `json:"detail"`
}

// GET /api/admin/seller-grades?grade=&formula_grade=&is_new=true|false&manual=true&pending=true&keyword=&page=
func (h *handlers) adminGrades(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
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
	for _, f := range []struct{ key, col string }{{"grade", "g.grade"}, {"formula_grade", "COALESCE(g.formula_grade, g.grade)"}} {
		if s := qs.Get(f.key); s != "" {
			gr, ok := ParseGrade(s)
			if !ok {
				return httpx.BadRequest(f.key + " 取 preferred / normal / watch / suspended")
			}
			conds = append(conds, f.col+" = "+arg(gr.small()))
		}
	}
	switch qs.Get("is_new") {
	case "":
	case "true", "false":
		conds = append(conds, "g.is_new = "+arg(qs.Get("is_new") == "true"))
	default:
		return httpx.BadRequest("is_new 取 true 或 false")
	}
	if qs.Get("manual") == "true" {
		conds = append(conds, "g.override_id IS NOT NULL")
	}
	if qs.Get("pending") == "true" {
		conds = append(conds, "EXISTS (SELECT 1 FROM seller_grade_overrides o WHERE o.seller_id = g.seller_id AND o.status = 1)")
	}
	if kw := strings.TrimSpace(qs.Get("keyword")); kw != "" {
		if id, err := ids.Parse(ids.User, kw); err == nil {
			conds = append(conds, "g.seller_id = "+arg(id))
		} else {
			like := arg("%" + strings.ReplaceAll(strings.ReplaceAll(kw, "%", `\%`), "_", `\_`) + "%")
			conds = append(conds, "(u.nickname ILIKE "+like+" OR EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = g.seller_id AND iv.kind = 2 AND iv.status = 3 AND iv.real_name ILIKE "+like+"))")
		}
	}
	where := "true"
	if len(conds) > 0 {
		where = strings.Join(conds, " AND ")
	}
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM seller_grades g JOIN users u ON u.id = g.seller_id WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	lim, off := arg(pg.PageSize), arg(pg.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT g.seller_id, `+AdminAccountNameSQL("g.seller_id")+`, g.grade, COALESCE(g.formula_grade, g.grade), g.prev_grade,
			g.is_new, g.grade_day, g.computed_at, g.changed_at, g.metrics,
			EXISTS (SELECT 1 FROM seller_grade_overrides o WHERE o.seller_id = g.seller_id AND o.status = 1)
		FROM seller_grades g JOIN users u ON u.id = g.seller_id WHERE `+where+`
		ORDER BY g.grade DESC, g.changed_at DESC, g.seller_id LIMIT `+lim+` OFFSET `+off, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []AdminGradeRow{}
	for rows.Next() {
		var x AdminGradeRow
		var id int64
		var g, f int16
		var prev *int16
		var day time.Time
		var name *string
		if err := rows.Scan(&id, &name, &g, &f, &prev, &x.IsNew, &day, &x.ComputedAt, &x.ChangedAt, &x.Detail, &x.PendingOverride); err != nil {
			return err
		}
		x.SellerID, x.DisplayName = ids.Format(ids.User, id), AccountLabel(name, id)
		x.Grade, x.FormulaGrade, x.GradeDay = gradeBySmall[g], gradeBySmall[f], day.Format(time.DateOnly)
		if prev != nil {
			p := gradeBySmall[*prev]
			x.PrevGrade = &p
		}
		var sg SellerGrade
		if json.Unmarshal(x.Detail, &sg) == nil {
			x.Override = sg.Override
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

// GradeRun 是一次全量重算的记录。
type GradeRun struct {
	GradeDay   string    `json:"grade_day"`
	Sellers    int       `json:"sellers"`
	Changed    int       `json:"changed"`
	FinishedAt time.Time `json:"finished_at"`
}

// GradeSummary 是 GET /api/admin/seller-grades/summary 的响应。
type GradeSummary struct {
	LastRun         *GradeRun                 `json:"last_run"`
	Counts          map[SellerGradeCode]int64 `json:"counts"`
	ManualActive    int64                     `json:"manual_active"`
	PendingApproval int64                     `json:"pending_approval"`
}

func (h *handlers) adminGradeSummary(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	out := GradeSummary{Counts: map[SellerGradeCode]int64{}}
	for _, g := range gradeBySmall {
		out.Counts[g] = 0
	}
	var run GradeRun
	var day time.Time
	err := h.d.DB.QueryRow(ctx, `SELECT grade_day, sellers, changed, finished_at FROM seller_grade_runs ORDER BY grade_day DESC LIMIT 1`).
		Scan(&day, &run.Sellers, &run.Changed, &run.FinishedAt)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if err == nil {
		run.GradeDay = day.Format(time.DateOnly)
		out.LastRun = &run
	}
	rows, err := h.d.DB.Query(ctx, `SELECT grade, count(*) FROM seller_grades GROUP BY grade`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var g int16
		var n int64
		if err := rows.Scan(&g, &n); err != nil {
			rows.Close()
			return err
		}
		out.Counts[gradeBySmall[g]] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 2), count(*) FILTER (WHERE status = 1) FROM seller_grade_overrides WHERE status IN (1, 2)`).
		Scan(&out.ManualActive, &out.PendingApproval); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// AdminGradeDay 是详情里某一天的等级与主要得分（每日得分曲线）。
type AdminGradeDay struct {
	Day          string            `json:"day"`
	Grade        SellerGradeCode   `json:"grade"`
	FormulaGrade SellerGradeCode   `json:"formula_grade"`
	IsNew        bool              `json:"is_new"`
	Manual       bool              `json:"manual"`
	Values       map[string]*int64 `json:"values"` // success_rate / meter_consistency / sampling_pass（ppm，样本不足为 null）
	Hits         []string          `json:"hits"`   // 当天命中观察线的指标
	Suspend      string            `json:"suspend_reason,omitempty"`
}

// GradeChange 是等级的一次变化（进入观察 / 暂停的原因）。
type GradeChange struct {
	Day     string          `json:"day"`
	From    SellerGradeCode `json:"from"`
	To      SellerGradeCode `json:"to"`
	Manual  bool            `json:"manual"`  // 这一天的生效等级来自人工调整
	Reasons []string        `json:"reasons"` // 命中观察线的指标键，或暂停原因（seller_frozen 等），或 manual
}

// BuyerShare 是买家分散度明细的一行。
type BuyerShare struct {
	BuyerID  string  `json:"buyer_id"` // 合并成关联组时是组里请求最多的那个账号
	GroupID  *string `json:"group_id"` // 同一关联账户组的多个账号合并成一行
	Members  int     `json:"members"`  // 合并的账号数（不在组里为 1）
	Requests int64   `json:"requests"` // 有效请求（口径同等级：不含买家侧错误、429、买家断开）
	Success  int64   `json:"success"`
	SharePPM int64   `json:"share_ppm"`
	Dominant bool    `json:"dominant"`
}

// BuyerSpread 是近 30 天的买家分散度。
type BuyerSpread struct {
	WindowDays int64        `json:"window_days"`
	SharePPM   int64        `json:"buyer_share_ppm"`
	Total      int64        `json:"total_requests"`
	Buyers     int64        `json:"buyers"`
	Top        []BuyerShare `json:"top"`
	// SelfGroupRequests 是与卖家同一关联组的买家（视同自买）的有效请求，不计入分散度
	SelfGroupRequests int64 `json:"self_group_requests"`
}

// AdminGradeDetail 是 GET /api/admin/seller-grades/{seller_id} 的响应。
type AdminGradeDetail struct {
	Storefront   adminStorefront   `json:"storefront"`
	SellerID     string            `json:"seller_id"`
	DisplayName  string            `json:"display_name"`
	Official     *SellerGrade      `json:"official"`
	Live         *SellerGrade      `json:"live"`
	LiveDisputes *gradeDisputePage `json:"live_disputes,omitempty"`
	Rules        GradeRules        `json:"rules"`
	History      []AdminGradeDay   `json:"history"`
	Changes      []GradeChange     `json:"changes"`
	Buyers       BuyerSpread       `json:"buyers"`
	Overrides    []GradeOverride   `json:"overrides"`
	Appeals      []TrustAppeal     `json:"appeals"`
	LastRun      *GradeRun         `json:"last_run"`
}

var curveKeys = []string{CritSuccess, CritMeter, CritSampling}

func (h *handlers) adminGradeDetail(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	sid, err := httpx.PathID(r, "seller_id", ids.User)
	if err != nil {
		return err
	}
	now := h.now()
	rules := LoadGradeRules(ctx, h.d.Settings)
	out := AdminGradeDetail{SellerID: ids.Format(ids.User, sid), Rules: rules, History: []AdminGradeDay{}, Changes: []GradeChange{},
		Overrides: []GradeOverride{}, Appeals: []TrustAppeal{}}
	var name *string
	var active bool
	err = h.d.DB.QueryRow(ctx, `SELECT `+AdminAccountNameSQL("u.id")+`,
	    u.status=$2 AND u.can_sell AND EXISTS(SELECT 1 FROM seller_profiles sp WHERE sp.user_id=u.id AND sp.status=$3)
	    FROM users u WHERE u.id = $1`, sid, enum.UserActive, enum.SellerApproved).Scan(&name, &active)
	if db.IsNoRows(err) {
		return httpx.NotFound("卖家不存在")
	}
	if err != nil {
		return err
	}
	out.DisplayName = AccountLabel(name, sid)
	store, err := readSellerStore(ctx, h.d.DB, sid, !active, now)
	if err != nil {
		return err
	}
	out.Storefront = storeSummary(store)
	var raw []byte
	err = h.d.DB.QueryRow(ctx, `SELECT metrics FROM seller_grades WHERE seller_id = $1`, sid).Scan(&raw)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if len(raw) > 0 {
		var g SellerGrade
		if json.Unmarshal(raw, &g) == nil {
			out.Official = &g
		}
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	disputes := gradeDisputePage{List: httpx.NewList([]gradeDisputeCase{}, 0, pg)}
	live, err := computeGrades(ctx, h.d.DB, now, rules, []int64{sid}, &disputes)
	if err != nil {
		return err
	}
	out.Live = live[sid]
	if out.Live != nil {
		out.LiveDisputes = &disputes
	}
	if out.Official == nil && out.Live == nil {
		return httpx.NotFound("这个卖家还没有等级（没有开通卖出或没有挂牌）")
	}
	// 近 90 天每日等级与得分
	rows, err := h.d.DB.Query(ctx, `SELECT grade_day, grade, COALESCE(formula_grade, grade), is_new, override_id IS NOT NULL, metrics
		FROM seller_grade_history WHERE seller_id = $1 AND grade_day >= $2::date ORDER BY grade_day`,
		sid, now.Add(-90*24*time.Hour).In(clock.Shanghai).Format(time.DateOnly))
	if err != nil {
		return err
	}
	for rows.Next() {
		var d time.Time
		var g, f int16
		var x AdminGradeDay
		var m []byte
		if err := rows.Scan(&d, &g, &f, &x.IsNew, &x.Manual, &m); err != nil {
			rows.Close()
			return err
		}
		x.Day, x.Grade, x.FormulaGrade = d.Format(time.DateOnly), gradeBySmall[g], gradeBySmall[f]
		x.Values, x.Hits = map[string]*int64{}, []string{}
		var sg SellerGrade
		if json.Unmarshal(m, &sg) == nil {
			x.Suspend = sg.SuspendReason
			for _, c := range sg.Criteria {
				for _, k := range curveKeys {
					if c.Key == k {
						x.Values[k] = c.Value
					}
				}
				if c.WatchHit {
					x.Hits = append(x.Hits, c.Key)
				}
			}
		}
		out.History = append(out.History, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out.Changes = gradeChanges(out.History)
	// 买家分散度（近 30 天，口径同等级的买家分散度，不再扣申诉剔除）
	out.Buyers = BuyerSpread{WindowDays: rules.WindowDays, SharePPM: rules.BuyerSharePPM, Top: []BuyerShare{}}
	from := now.Add(-time.Duration(rules.WindowDays) * 24 * time.Hour)
	rows, err = h.d.DB.Query(ctx, `SELECT user_id,
			count(*) FILTER (WHERE billing_state = 1),
			count(*) FILTER (WHERE billing_state = 1 OR (billing_state = 2 AND COALESCE(status_code, 0) NOT IN (400, 403, 413, 429, 499)))
		  FROM usage_records WHERE seller_id = $1 AND request_time >= $2 AND request_time <= $3 AND billing_state IN (1, 2)
		 GROUP BY user_id`, sid, from, now)
	if err != nil {
		return err
	}
	type urow struct{ uid, ok, den int64 }
	var urows []urow
	people := []int64{sid}
	for rows.Next() {
		var x urow
		if err := rows.Scan(&x.uid, &x.ok, &x.den); err != nil {
			rows.Close()
			return err
		}
		urows = append(urows, x)
		people = append(people, x.uid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// 同一关联组的买家合并成一行，与卖家同组的视同自买、不计入
	groups, err := acctgroup.UserGroups(ctx, h.d.DB, people)
	if err != nil {
		return err
	}
	var all []BuyerShare
	byGroup := map[int64]int{}
	top := map[int64]int64{}
	for _, x := range urows {
		g := groups[x.uid]
		if g != 0 && g == groups[sid] {
			out.Buyers.SelfGroupRequests += x.den
			continue
		}
		if g != 0 {
			if i, ok := byGroup[g]; ok {
				all[i].Success += x.ok
				all[i].Requests += x.den
				all[i].Members++
				if x.den > top[g] {
					top[g], all[i].BuyerID = x.den, ids.Format(ids.User, x.uid)
				}
				continue
			}
			gid := ids.Format(ids.AccountGroup, g)
			byGroup[g], top[g] = len(all), x.den
			all = append(all, BuyerShare{BuyerID: ids.Format(ids.User, x.uid), GroupID: &gid, Members: 1, Success: x.ok, Requests: x.den})
			continue
		}
		all = append(all, BuyerShare{BuyerID: ids.Format(ids.User, x.uid), Members: 1, Success: x.ok, Requests: x.den})
	}
	for _, b := range all {
		if b.Requests > 0 {
			out.Buyers.Buyers++
		}
		out.Buyers.Total += b.Requests
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Requests > all[j].Requests })
	for i := range all {
		if out.Buyers.Total > 0 {
			all[i].SharePPM = all[i].Requests * 1_000_000 / out.Buyers.Total
			all[i].Dominant = all[i].Requests*1_000_000 > out.Buyers.Total*rules.BuyerSharePPM
		}
		if i < 20 {
			out.Buyers.Top = append(out.Buyers.Top, all[i])
		}
	}
	if out.Overrides, err = loadOverrides(ctx, h.d.DB, `o.seller_id = $1`, sid); err != nil {
		return err
	}
	if out.Appeals, err = h.loadAppeals(ctx, `t.seller_id = $1`, []any{sid}, true, 20, 0); err != nil {
		return err
	}
	var run GradeRun
	var day time.Time
	if err := h.d.DB.QueryRow(ctx, `SELECT grade_day, sellers, changed, finished_at FROM seller_grade_runs ORDER BY grade_day DESC LIMIT 1`).
		Scan(&day, &run.Sellers, &run.Changed, &run.FinishedAt); err == nil {
		run.GradeDay = day.Format(time.DateOnly)
		out.LastRun = &run
	} else if !db.IsNoRows(err) {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// gradeChanges 从每日历史里找出等级变化的日子与原因（纯函数）。
func gradeChanges(hist []AdminGradeDay) []GradeChange {
	out := []GradeChange{}
	for i := 1; i < len(hist); i++ {
		p, c := hist[i-1], hist[i]
		if p.Grade == c.Grade {
			continue
		}
		ch := GradeChange{Day: c.Day, From: p.Grade, To: c.Grade, Manual: c.Manual, Reasons: []string{}}
		switch {
		case c.Manual || p.Manual && c.Grade == c.FormulaGrade:
			ch.Reasons = append(ch.Reasons, "manual")
		case c.Suspend != "":
			ch.Reasons = append(ch.Reasons, c.Suspend)
		default:
			ch.Reasons = append(ch.Reasons, c.Hits...)
		}
		out = append(out, ch)
	}
	return out
}

// POST /api/admin/seller-grades/{seller_id}/recompute（运营；只重算这个卖家，写当天历史）
func (h *handlers) adminRecomputeSeller(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	sid, err := httpx.PathID(r, "seller_id", ids.User)
	if err != nil {
		return err
	}
	now := h.now()
	var g *SellerGrade
	var changed bool
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var err error
		changed, g, err = RecomputeSeller(ctx, tx, LoadGradeRules(ctx, h.d.Settings), now, sid)
		if err != nil {
			return err
		}
		if g == nil {
			return httpx.Conflict("这个卖家不在等级计算范围（没有开通卖出或没有挂牌）")
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "seller_grade.recompute_one", ObjectType: "seller_grade", ObjectID: ids.Format(ids.User, sid),
			After: map[string]any{"grade": g.Grade, "formula_grade": g.FormulaGrade, "changed": changed}})
	})
	if err != nil {
		return err
	}
	if changed {
		h.cache.InvalidateSeller(ctx, h.d.DB, sid)
	}
	httpx.OK(w, map[string]any{"grade": g, "changed": changed})
	return nil
}

// POST /api/admin/seller-grades/recompute（运营；立即按当前数据重算全部卖家并写库，当天的历史行被覆盖）
func (h *handlers) adminRecomputeGrades(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	a := h.agg
	if a == nil {
		a = New(h.d)
	}
	n, changed, err := a.RecomputeGrades(ctx, true)
	if err != nil {
		return err
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "seller_grade.recompute", ObjectType: "seller_grade", ObjectID: GradeDay(h.now()),
		After: map[string]any{"sellers": n, "changed": changed}}); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"sellers": n, "changed": changed, "grade_day": GradeDay(h.now())})
	return nil
}

// 运营只能核对卖家选择和实际展示的差异，店铺推荐不改变平台评定。
type adminStorefront struct {
	SellerRef string           `json:"seller_ref"`
	Visible   bool             `json:"visible"`
	Picks     []adminStorePick `json:"picks"`
}

type adminStorePick struct {
	PublicListing
	Active bool `json:"active"`
}

func storeSummary(s sellerStoreView) adminStorefront {
	out := adminStorefront{SellerRef: s.SellerRef, Visible: s.Visible, Picks: []adminStorePick{}}
	for _, code := range s.Codes {
		for _, item := range s.Items {
			if item.ShortCode == code {
				out.Picks = append(out.Picks, adminStorePick{PublicListing: item.PublicListing, Active: s.Visible && item.Eligible})
				break
			}
		}
	}
	return out
}
