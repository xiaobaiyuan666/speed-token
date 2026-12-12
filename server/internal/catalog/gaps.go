package catalog

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 目录缺口与上新向导。
//
//	缺口：卖家检测接口时（asset.discovery）上游列出、目录里没有的模型名，以及卖家主动「申请加入目录」的模型名，
//	  按涉及卖家数、出现次数排成「目录缺口」待办。只读汇总，不影响上架；系统不自动建模型（采集官方价格与基线会调用真实接口、要花钱，
//	  仍由运营手动触发）。建了同名模型或别名的缺口自动标「已加入目录」。
//	上新向导：一个模型从建目录条目到能上架的步骤清单（GET /api/admin/models/{code}/onboarding），每步写明做没做、缺什么。

// 缺口状态（catalog_gaps.status）。
const (
	GapOpen    int16 = 1
	GapAdded   int16 = 2
	GapIgnored int16 = 3
)

var gapStatusCode = map[int16]string{GapOpen: "open", GapAdded: "added", GapIgnored: "ignored"}

// gapName 规范化模型名：去空白、小写；超过 200 字或含空白的不记。
func gapName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > 200 || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	return s
}

// inCatalog：名字是目录里某个模型的 model_code 或别名。
func inCatalog(ctx context.Context, q db.Querier, name string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM models_catalog WHERE model_code = $1 OR $1 = ANY (aliases))`, name).Scan(&ok)
	return ok, err
}

// RecordGaps 记下一次检测里目录没有的模型名（asset.discovery 调用；names 是上游列出的、没匹配上的模型名）。
// 同一卖家同一名字只累加次数；已忽略的缺口照样计数（运营可随时恢复），已加入目录的不再计。
func RecordGaps(ctx context.Context, q db.Querier, sellerID int64, names []string, now time.Time) error {
	seen := map[string]bool{}
	var mt *Matcher
	for _, raw := range names {
		n := gapName(raw)
		if n == "" || seen[n] || len(seen) >= 200 {
			continue
		}
		seen[n] = true
		if mt == nil {
			var err error
			if mt, err = LoadMatcher(ctx, q); err != nil {
				return err
			}
		}
		if code, _ := mt.Match(n); code != "" {
			continue // 写法不同但能唯一对上目录模型：不算缺口
		}
		if err := upsertGap(ctx, q, sellerID, n, false, "", now); err != nil {
			return err
		}
	}
	return nil
}

func upsertGap(ctx context.Context, q db.Querier, sellerID int64, n string, requested bool, note string, now time.Time) error {
	if _, err := q.Exec(ctx, `INSERT INTO catalog_gaps (name, status, occurrences, requested, first_seen_at, last_seen_at)
		VALUES ($1, $2, 1, $3, $4, $4)
		ON CONFLICT (name) DO UPDATE SET occurrences = catalog_gaps.occurrences + 1, requested = catalog_gaps.requested OR EXCLUDED.requested,
		  last_seen_at = EXCLUDED.last_seen_at,
		  status = CASE WHEN catalog_gaps.status = $5 THEN $6 ELSE catalog_gaps.status END`,
		n, GapOpen, requested, now, GapAdded, GapOpen); err != nil {
		return err
	}
	var rn any
	if note != "" {
		rn = note
	}
	_, err := q.Exec(ctx, `INSERT INTO catalog_gap_sellers (name, seller_id, occurrences, requested, request_note, first_seen_at, last_seen_at)
		VALUES ($1, $2, 1, $3, $4, $5, $5)
		ON CONFLICT (name, seller_id) DO UPDATE SET occurrences = catalog_gap_sellers.occurrences + 1,
		  requested = catalog_gap_sellers.requested OR EXCLUDED.requested,
		  request_note = COALESCE(EXCLUDED.request_note, catalog_gap_sellers.request_note), last_seen_at = EXCLUDED.last_seen_at`,
		n, sellerID, requested, rn, now)
	return err
}

// CloseAddedGaps 是 closeAdded 的导出版：数据导入（init-import、引擎价格表收录）建完模型后在同一事务里调用。
func CloseAddedGaps(ctx context.Context, q db.Querier, now time.Time) error {
	return closeAdded(ctx, q, now)
}

// closeAdded 把已经在目录里（同名模型或别名）的待处理 / 已忽略缺口标为「已加入目录」，并给申请过这个模型的卖家发站内信。
// 建模型、改别名时在同一事务里调用，运营打开缺口页签时也补跑一次（防漏）。
func closeAdded(ctx context.Context, q db.Querier, now time.Time) error {
	rows, err := q.Query(ctx, `UPDATE catalog_gaps g SET status = $1, model_code = m.model_code, handled_at = $2
		FROM models_catalog m WHERE g.status <> $1 AND (m.model_code = g.name OR g.name = ANY (m.aliases)) RETURNING g.name, m.model_code`, GapAdded, now)
	if err != nil {
		return err
	}
	type closed struct{ name, code string }
	var done []closed
	for rows.Next() {
		var c closed
		if err := rows.Scan(&c.name, &c.code); err != nil {
			rows.Close()
			return err
		}
		done = append(done, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// 写法不同但去掉差异后唯一对上的（claude-opus-4.8 → claude-opus-4-8；网关同样按它匹配）也算已在目录里
	more, err := closeByKey(ctx, q, now)
	if err != nil {
		return err
	}
	for _, m := range more {
		done = append(done, closed{m[0], m[1]})
	}
	for _, c := range done {
		body := "你申请加入目录的模型 " + c.name + " 已加入平台目录"
		if c.code != c.name {
			body += "（统一模型名 " + c.code + "）"
		}
		body += "。模型启用后即可在上架时选择。"
		if err := notifyRequesters(ctx, q, c.name, "模型已加入目录："+c.name, body, "/sell/new", "added"); err != nil {
			return err
		}
	}
	return nil
}

// notifyRequesters 给主动申请过这个模型名的卖家发站内信（只发 requested = true 的；检测里顺带发现的不发）。
func notifyRequesters(ctx context.Context, q db.Querier, name, title, body, target, result string) error {
	rows, err := q.Query(ctx, `SELECT seller_id FROM catalog_gap_sellers WHERE name = $1 AND requested ORDER BY seller_id`, name)
	if err != nil {
		return err
	}
	var sellers []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		sellers = append(sellers, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range sellers {
		if _, err := notify.Send(ctx, q, notify.Message{UserID: id, Kind: notify.KindSystemNotice, Title: title, Body: body, Target: target,
			DedupeKey: "catalog_gap:" + result + ":" + name}); err != nil {
			return err
		}
	}
	return nil
}

// OpenGapCount 是「目录缺口」待办：待处理且仍不在目录里的缺口数与最早出现时间（report 统一待办调用）。
func OpenGapCount(ctx context.Context, q db.Querier) (int64, *time.Time, error) {
	var n int64
	var oldest *time.Time
	err := q.QueryRow(ctx, `SELECT count(*), min(g.first_seen_at) FROM catalog_gaps g WHERE g.status = $1
		AND NOT EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code = g.name OR g.name = ANY (m.aliases))`, GapOpen).Scan(&n, &oldest)
	return n, oldest, err
}

type modelRequestReq struct {
	ModelName string `json:"model_name"`
	Note      string `json:"note"`
}

// GapDTO 是管理端目录缺口的一行。
type GapDTO struct {
	Name        string     `json:"name"`
	Status      string     `json:"status"` // open / added / ignored
	Sellers     int64      `json:"sellers"`
	Occurrences int64      `json:"occurrences"`
	Requested   bool       `json:"requested"` // 有卖家主动申请
	Notes       []string   `json:"notes"`     // 卖家申请时写的说明（最多 3 条）
	FirstSeenAt time.Time  `json:"first_seen_at"`
	LastSeenAt  time.Time  `json:"last_seen_at"`
	ModelCode   *string    `json:"model_code"`
	Note        *string    `json:"note"`
	HandledAt   *time.Time `json:"handled_at"`
	// Suggestions：待处理缺口去掉前缀等写法差异后像目录里的哪个模型（如 mock-gpt-4o → gpt-4o）；运营可一键「设为别名」
	Suggestions []MatchCandidate `json:"suggestions"`
}

func (m *adminModels) gaps(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if err := closeAdded(ctx, m.d.DB, nowOf(m.d)); err != nil {
		return err
	}
	st := GapOpen
	switch r.URL.Query().Get("status") {
	case "", "open":
	case "added":
		st = GapAdded
	case "ignored":
		st = GapIgnored
	default:
		return httpx.BadRequest("状态不正确")
	}
	var total int64
	if err := m.d.DB.QueryRow(ctx, `SELECT count(*) FROM catalog_gaps WHERE status = $1`, st).Scan(&total); err != nil {
		return err
	}
	rows, err := m.d.DB.Query(ctx, `SELECT g.name, g.status, (SELECT count(*) FROM catalog_gap_sellers s WHERE s.name = g.name), g.occurrences, g.requested,
			COALESCE((SELECT array_agg(x.request_note) FROM (SELECT request_note FROM catalog_gap_sellers s WHERE s.name = g.name AND request_note IS NOT NULL
			  ORDER BY last_seen_at DESC LIMIT 3) x), '{}'),
			g.first_seen_at, g.last_seen_at, g.model_code, g.note, g.handled_at
		FROM catalog_gaps g WHERE g.status = $1
		ORDER BY g.requested DESC, 3 DESC, g.occurrences DESC, g.last_seen_at DESC LIMIT $2 OFFSET $3`, st, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []GapDTO{}
	for rows.Next() {
		var x GapDTO
		var s int16
		if err := rows.Scan(&x.Name, &s, &x.Sellers, &x.Occurrences, &x.Requested, &x.Notes, &x.FirstSeenAt, &x.LastSeenAt, &x.ModelCode, &x.Note, &x.HandledAt); err != nil {
			return err
		}
		x.Status = gapStatusCode[s]
		x.Suggestions = []MatchCandidate{}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if st == GapOpen && len(out) > 0 {
		mt, err := LoadMatcher(ctx, m.d.DB)
		if err != nil {
			return err
		}
		for i := range out {
			if c := mt.Suggest(out[i].Name, 3); len(c) > 0 {
				out[i].Suggestions = c
			}
		}
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

type gapDecideReq struct {
	Note string `json:"note"`
}

// POST /api/admin/catalog-gaps/{name}/ignore、/reopen
func (m *adminModels) gapDecide(to int16) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		me, err := staffID(r)
		if err != nil {
			return err
		}
		name := gapName(r.PathValue("name"))
		if name == "" {
			return httpx.BadRequest("模型名不正确")
		}
		var req gapDecideReq
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
				return err
			}
		}
		note := strings.TrimSpace(req.Note)
		if to == GapIgnored && note == "" {
			return httpx.BadRequest("请填写不收录的原因")
		}
		now := nowOf(m.d)
		err = db.InTx(r.Context(), m.d.DB, func(tx pgx.Tx) error {
			from := GapOpen
			if to == GapOpen {
				from = GapIgnored
			}
			tag, err := tx.Exec(r.Context(), `UPDATE catalog_gaps SET status = $2, note = $3, handled_by = $4, handled_at = $5 WHERE name = $1 AND status = $6`,
				name, to, nullIfEmpty(note), me, now, from)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpx.Conflict("缺口不存在或状态已变")
			}
			if to == GapIgnored {
				if err := notifyRequesters(r.Context(), tx, name, "模型暂不加入目录："+name,
					"你申请加入目录的模型 "+name+" 平台暂不收录，原因："+note+"。有疑问可以在「联系平台」留言。", "/sell/new",
					"ignored:"+now.UTC().Format(time.RFC3339)); err != nil {
					return err
				}
			}
			return audit.Write(r.Context(), tx, audit.Entry{Action: "catalog_gap." + gapStatusCode[to], ObjectType: "catalog_gap", ObjectID: name,
				After: map[string]any{"status": gapStatusCode[to], "note": note}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"name": name, "status": gapStatusCode[to]})
		return nil
	}
}

type gapAliasReq struct {
	ModelCode string `json:"model_code"`
}

// POST /api/admin/catalog-gaps/{name}/alias：把待处理缺口的上游模型名设为目录里某个模型的别名（体验走查）。
// 买家照旧用统一模型名或别名调用；缺口随即标为「已加入目录」，申请过的卖家收到站内信（closeAdded）。
func (m *adminModels) gapAlias(w http.ResponseWriter, r *http.Request) error {
	if _, err := staffID(r); err != nil {
		return err
	}
	name := gapName(r.PathValue("name"))
	if name == "" {
		return httpx.BadRequest("模型名不正确")
	}
	var req gapAliasReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	code := strings.TrimSpace(req.ModelCode)
	if code == "" {
		return httpx.BadRequest("请选择目录里的模型")
	}
	if !validAlias(name) {
		return httpx.BadRequest("这个上游模型名不能用作别名（只能包含小写字母、数字和 . _ : -，以字母或数字开头），请在模型目录里手工处理")
	}
	ctx := r.Context()
	now := nowOf(m.d)
	err := db.InTx(ctx, m.d.DB, func(tx pgx.Tx) error {
		var st int16
		if err := tx.QueryRow(ctx, `SELECT status FROM catalog_gaps WHERE name = $1 FOR UPDATE`, name).Scan(&st); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("缺口不存在")
			}
			return err
		}
		if st != GapOpen {
			return httpx.Conflict("缺口不是待处理状态")
		}
		var aliases []string
		if err := tx.QueryRow(ctx, `SELECT aliases FROM models_catalog WHERE model_code = $1 FOR UPDATE`, code).Scan(&aliases); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("目录里没有这个模型")
			}
			return err
		}
		if len(aliases) >= 32 {
			return httpx.BadRequest("这个模型的别名已满 32 个，请先在模型目录里整理")
		}
		if _, err := tx.Exec(ctx, `UPDATE models_catalog SET aliases = array_append(aliases, $2) WHERE model_code = $1`, code, name); err != nil {
			return mapModelErr(err)
		}
		if err := closeAdded(ctx, tx, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "catalog_gap.alias", ObjectType: "catalog_gap", ObjectID: name,
			Before: map[string]any{"aliases": aliases}, After: map[string]any{"model_code": code, "alias": name}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"name": name, "status": gapStatusCode[GapAdded], "model_code": code})
	return nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type sellerRequests struct{ m *adminModels }

// POST /api/console/sell/model-requests
func (s *sellerRequests) create(w http.ResponseWriter, r *http.Request) error {
	var req modelRequestReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	name := gapName(req.ModelName)
	if name == "" {
		return httpx.BadRequest("请填上游接口里的模型名（不能有空格，200 字以内）")
	}
	note := strings.TrimSpace(req.Note)
	if len([]rune(note)) > 300 {
		return httpx.BadRequest("说明最多 300 字")
	}
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	now := nowOf(s.m.d)
	err := db.InTx(r.Context(), s.m.d.DB, func(tx pgx.Tx) error {
		in, err := inCatalog(r.Context(), tx, name)
		if err != nil {
			return err
		}
		if in {
			return httpx.Conflict("该模型已在目录中，请在上架时直接选择")
		}
		if err := upsertGap(r.Context(), tx, uid, name, true, note, now); err != nil {
			return err
		}
		return audit.Write(r.Context(), tx, audit.Entry{Action: "catalog_gap.request", ObjectType: "catalog_gap", ObjectID: name,
			After: map[string]any{"note": note}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"model_name": name, "status": "open",
		"message": "已提交收录申请，处理结果将通过站内信通知。"})
	return nil
}

// OnboardingStep 是上新向导的一步。
type OnboardingStep struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Done   bool   `json:"done"`
	Detail string `json:"detail"`
	Action string `json:"action,omitempty"` // 前端打开哪个操作：edit（编辑模型）/ endpoint（官方端点）/ register_baseline（登记基线）/ baseline（选用基线）/ enable（启用）
	Cost   bool   `json:"cost,omitempty"`   // 这一步要调用真实接口、会花钱（由运营手动触发，系统不自动做）
}

// GET /api/admin/models/{code}/onboarding：上新向导的步骤清单（只读）。
func (m *adminModels) onboarding(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	code := strings.ToLower(strings.TrimSpace(r.PathValue("code")))
	var vendor string
	var refIn, refOut int64
	var refDate *time.Time
	var baseline *string
	var status int16
	err := m.d.DB.QueryRow(ctx, `SELECT vendor, ref_price_in, ref_price_out, ref_date, baseline_version, status FROM models_catalog WHERE model_code = $1`, code).
		Scan(&vendor, &refIn, &refOut, &refDate, &baseline, &status)
	if db.IsNoRows(err) {
		return httpx.NotFound("模型不在目录里")
	}
	if err != nil {
		return err
	}
	var endpoints, baselines, gapSellers int64
	if err := m.d.DB.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM official_endpoints WHERE status = $2 AND ($1 = ANY (model_codes) OR lower(vendor) = lower($3))),
			(SELECT count(*) FROM verification_baselines WHERE model_code = $1),
			(SELECT count(*) FROM catalog_gap_sellers s JOIN catalog_gaps g ON g.name = s.name
			  WHERE g.name = $1 OR g.name = ANY ((SELECT aliases FROM models_catalog WHERE model_code = $1)::text[]))`,
		code, enum.EndpointEnabled, vendor).Scan(&endpoints, &baselines, &gapSellers); err != nil {
		return err
	}
	steps := []OnboardingStep{
		{Key: "created", Title: "创建模型", Done: true, Detail: "已完成"},
		{Key: "ref_price", Title: "填写官方参考价", Done: refIn > 0 && refOut > 0 && refDate != nil, Action: "edit",
			Detail: pick(refIn > 0 && refOut > 0 && refDate != nil, "已完成", "需填写官方参考价与采集日期，用于计算限价")},
		{Key: "endpoint", Title: "登记官方端点", Done: endpoints > 0, Action: "endpoint",
			Detail: pick(endpoints > 0, "已完成", "需有启用中的官方端点，用于采集验真基线")},
		// 采集工具产出基线 JSON 后，运营在向导里粘贴或上传登记（POST /admin/baselines），不用再调接口
		{Key: "baseline_collected", Title: "登记验真基线", Done: baselines > 0, Cost: true, Action: "register_baseline",
			Detail: pick(baselines > 0, "已完成", "需登记验真基线（采集会产生调用费用）；对话模型也可沿用同族基线，或在首个卖家上架时自动采集")},
		{Key: "baseline_selected", Title: "选用验真基线", Done: baseline != nil && *baseline != "", Action: "baseline",
			Detail: pick(baseline != nil && *baseline != "", "已完成", "需选用一个验真基线")},
		{Key: "enabled", Title: "启用模型", Done: status == enum.CatalogEnabled, Action: "enable",
			Detail: pick(status == enum.CatalogEnabled, "已完成", "模型已停用，启用后方可上架")},
	}
	listable := status == enum.CatalogEnabled && baseline != nil && *baseline != ""
	missing := []string{}
	for _, s := range steps {
		if !s.Done {
			missing = append(missing, s.Title)
		}
	}
	httpx.OK(w, map[string]any{"model_code": code, "steps": steps, "listable": listable, "missing": missing, "gap_sellers": gapSellers})
	return nil
}

func pick(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// closeByKey 把按 NameKey 唯一对上目录模型的未关闭缺口标为「已加入目录」，返回 (缺口名, 模型代码)。
func closeByKey(ctx context.Context, q db.Querier, now time.Time) ([][2]string, error) {
	rows, err := q.Query(ctx, `SELECT name FROM catalog_gaps WHERE status <> $1`, GapAdded)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(names) == 0 {
		return nil, err
	}
	mt, err := LoadMatcher(ctx, q)
	if err != nil {
		return nil, err
	}
	var out [][2]string
	for _, n := range names {
		code, how := mt.Match(n)
		if code == "" || how != "normalized" {
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE catalog_gaps SET status = $2, model_code = $3, handled_at = $4 WHERE name = $1 AND status <> $2`,
			n, GapAdded, code, now); err != nil {
			return nil, err
		}
		out = append(out, [2]string{n, code})
	}
	return out, nil
}
