package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := &service{d: d, now: time.Now}
	if d.Clock != nil {
		s.now = d.Clock.Now
	}
	r.Console("GET /api/console/buy/projects", httpx.Handle(s.list))
	r.Console("POST /api/console/buy/projects", httpx.Handle(s.create))
	r.Console("GET /api/console/buy/projects/{id}", httpx.Handle(s.detail))
	r.Console("PATCH /api/console/buy/projects/{id}", httpx.Handle(s.patch))
	r.Console("POST /api/console/buy/projects/{id}/archive", httpx.Handle(s.archive))
	r.Console("POST /api/console/buy/projects/{id}/unarchive", httpx.Handle(s.unarchive))
	r.Console("POST /api/console/buy/projects/{id}/keys", httpx.Handle(s.addKeys))
	r.Console("PUT /api/console/buy/keys/{id}/project", httpx.Handle(s.setKeyProject))
}

// Jobs 返回本模块的定时任务：project.budget_alerts（项目预算预警，每分钟）。
func Jobs(d *app.Deps) []app.Job { return []app.Job{budgetJob(d)} }

// SyncHandlers：本模块没有引擎同步任务。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

type service struct {
	d   *app.Deps
	now func() time.Time
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

// keyCounts 返回项目里未删除 / 启用中的 Key 数。
func keyCounts(ctx context.Context, q db.Querier, userID int64) (map[int64][2]int64, error) {
	rows, err := q.Query(ctx, `SELECT COALESCE(project_id, 0), count(*), count(*) FILTER (WHERE status = $3)
		FROM api_keys WHERE user_id = $1 AND status <> $2 GROUP BY 1`, userID, enum.KeyDeleted, enum.KeyEnabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][2]int64{}
	for rows.Next() {
		var id, n, en int64
		if err := rows.Scan(&id, &n, &en); err != nil {
			return nil, err
		}
		out[id] = [2]int64{n, en}
	}
	return out, rows.Err()
}

// usage7d 返回近 7 个北京时间自然日各项目（0 = 未分组）的请求数与已计费金额。走 usage_records_user_idx。
func usage7d(ctx context.Context, q db.Querier, userID int64, now time.Time) (map[int64]UsageSummary, error) {
	rows, err := q.Query(ctx, `SELECT COALESCE(project_id, 0), count(*), COALESCE(sum(buyer_cost) FILTER (WHERE billing_state = $4), 0)::bigint
		FROM usage_records WHERE user_id = $1 AND request_time >= $2 AND request_time <= $3 AND billing_state <> $5 GROUP BY 1`,
		userID, usage7dStart(now), now, enum.BillingCharged, enum.BillingPlatformPaid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]UsageSummary{}
	for rows.Next() {
		var id int64
		var u UsageSummary
		if err := rows.Scan(&id, &u.Requests, &u.CostMicros); err != nil {
			return nil, err
		}
		out[id] = u
	}
	return out, rows.Err()
}

// enrich 给一组项目补上预算已用、Key 数、近 7 天用量。
func (s *service) enrich(ctx context.Context, uid int64, ps []*Project) ([]DTO, map[int64][2]int64, map[int64]UsageSummary, error) {
	now := s.now()
	used, err := projectUsed(ctx, s.d.DB, ps, now)
	if err != nil {
		return nil, nil, nil, err
	}
	kc, err := keyCounts(ctx, s.d.DB, uid)
	if err != nil {
		return nil, nil, nil, err
	}
	us, err := usage7d(ctx, s.d.DB, uid, now)
	if err != nil {
		return nil, nil, nil, err
	}
	out := make([]DTO, 0, len(ps))
	for _, p := range ps {
		d := toDTO(p, used[p.ID], now)
		d.KeyCount, d.EnabledKeyCount = kc[p.ID][0], kc[p.ID][1]
		d.Usage7d = us[p.ID]
		out = append(out, d)
	}
	return out, kc, us, nil
}

type listDTO struct {
	Items []DTO `json:"items"`
	Limit int   `json:"limit"`
	// Unassigned 是未分组（默认）Key 的汇总
	Unassigned struct {
		KeyCount int64        `json:"key_count"`
		Usage7d  UsageSummary `json:"usage_7d"`
	} `json:"unassigned"`
}

func (s *service) list(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	where := `user_id = $1 AND archived_at IS NULL`
	if v := r.URL.Query().Get("include_archived"); v == "true" || v == "1" {
		where = `user_id = $1`
	}
	rows, err := s.d.DB.Query(ctx, `SELECT `+cols+` FROM projects WHERE `+where+` ORDER BY archived_at NULLS FIRST, created_at, id`, uid)
	if err != nil {
		return err
	}
	var ps []*Project
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			rows.Close()
			return err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	items, kc, us, err := s.enrich(ctx, uid, ps)
	if err != nil {
		return err
	}
	out := listDTO{Items: items, Limit: MaxPerUser}
	out.Unassigned.KeyCount, out.Unassigned.Usage7d = kc[0][0], us[0]
	httpx.OK(w, out)
	return nil
}

// KeyBrief 是项目详情里的一把 Key。
type KeyBrief struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	KeyMasked string         `json:"key_masked"`
	Status    enum.KeyStatus `json:"status"`
}

func (s *service) detail(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Project)
	if err != nil {
		return err
	}
	ctx := r.Context()
	p, err := get(ctx, s.d.DB, uid, id, false)
	if err != nil {
		return err
	}
	items, _, _, err := s.enrich(ctx, uid, []*Project{p})
	if err != nil {
		return err
	}
	rows, err := s.d.DB.Query(ctx, `SELECT id, name, key_prefix, key_tail, status FROM api_keys
		WHERE user_id = $1 AND project_id = $2 AND status <> $3 ORDER BY created_at DESC, id DESC`, uid, id, enum.KeyDeleted)
	if err != nil {
		return err
	}
	defer rows.Close()
	keys := []KeyBrief{}
	for rows.Next() {
		var kid int64
		var k KeyBrief
		var prefix, tail string
		var st int16
		if err := rows.Scan(&kid, &k.Name, &prefix, &tail, &st); err != nil {
			return err
		}
		k.ID, k.KeyMasked, k.Status = ids.Format(ids.APIKey, kid), prefix+"****…"+tail, enum.KeyStatus(st)
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, struct {
		DTO
		Keys []KeyBrief `json:"keys"`
	}{items[0], keys})
	return nil
}

// input 是新建 / 修改的请求体。PATCH 时没出现的字段不改（用 raw 判断是否出现）。
type input struct {
	Name            *string  `json:"name"`
	Note            *string  `json:"note"`
	BudgetPeriod    *string  `json:"budget_period"`
	BudgetLimit     *int64   `json:"budget_limit_micros"`
	AlertThresholds []int32  `json:"alert_thresholds_ppm"`
	OfficialOnly    *bool    `json:"official_only"`
	SelfOnly        *bool    `json:"self_only"`
	ModelScope      []string `json:"model_scope"`
}

// readInput 读请求体，并返回出现了哪些字段。
func readInput(w http.ResponseWriter, r *http.Request) (input, map[string]bool, error) {
	var raw map[string]json.RawMessage
	if err := httpx.ReadJSON(w, r, &raw, 64<<10); err != nil {
		return input{}, nil, err
	}
	known := map[string]bool{"name": true, "note": true, "budget_period": true, "budget_limit_micros": true, "alert_thresholds_ppm": true,
		"official_only": true, "self_only": true, "model_scope": true}
	present := map[string]bool{}
	for k := range raw {
		if !known[k] {
			return input{}, nil, httpx.BadRequest("未知字段 " + k)
		}
		present[k] = true
	}
	b, _ := json.Marshal(raw)
	var in input
	if err := json.Unmarshal(b, &in); err != nil {
		return input{}, nil, httpx.BadRequest("请求体字段类型不对：" + err.Error())
	}
	return in, present, nil
}

// apply 把请求体合并进 p（present 里没出现的字段不改）并校验。
func apply(ctx context.Context, q db.Querier, p *Project, in input, present map[string]bool) error {
	var err error
	if present["name"] {
		if in.Name == nil {
			return httpx.BadRequest("项目名称不能为空")
		}
		if p.Name, err = validName(*in.Name); err != nil {
			return err
		}
	}
	if present["note"] {
		if p.Note, err = validNote(in.Note); err != nil {
			return err
		}
	}
	if present["budget_period"] {
		code := ""
		if in.BudgetPeriod != nil {
			code = *in.BudgetPeriod
		}
		per, ok := keyquota.ParsePeriod(code)
		if !ok {
			return httpx.BadRequest("budget_period 取 none、day、week 或 month")
		}
		p.Period = per
		if per == keyquota.PeriodNone && !present["budget_limit_micros"] {
			p.Limit = nil // 改成不设周期时一并清掉预算金额
		}
	}
	if present["budget_limit_micros"] {
		p.Limit = in.BudgetLimit
	}
	if err := validBudget(p.Period, p.Limit); err != nil {
		return err
	}
	if present["alert_thresholds_ppm"] {
		th := in.AlertThresholds
		if th == nil {
			th = []int32{} // 显式 null = 不预警
		}
		if p.Thresholds, err = NormalizeThresholds(th); err != nil {
			return err
		}
	}
	if present["official_only"] && in.OfficialOnly != nil {
		p.OfficialOnly = *in.OfficialOnly
	}
	if present["self_only"] && in.SelfOnly != nil {
		p.SelfOnly = *in.SelfOnly
	}
	if present["model_scope"] {
		if p.ModelScope, err = normalizeScope(ctx, q, in.ModelScope); err != nil {
			return err
		}
	}
	return nil
}

var errDupName = httpx.Conflict("已有同名的项目，请换一个名称")

func auditOf(p *Project) map[string]any {
	return map[string]any{"name": p.Name, "note": p.Note, "budget_period": keyquota.PeriodCode(p.Period), "budget_limit_micros": p.Limit,
		"alert_thresholds_ppm": p.Thresholds, "official_only": p.OfficialOnly, "self_only": p.SelfOnly, "model_scope": p.ModelScope,
		"archived": p.ArchivedAt != nil, "version": p.Version}
}

func writeAudit(ctx context.Context, tx pgx.Tx, action string, p *Project, before any) error {
	return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "project", ObjectID: ids.Format(ids.Project, p.ID), Before: before, After: auditOf(p)})
}

func (s *service) respond(w http.ResponseWriter, r *http.Request, status int, uid int64, p *Project) error {
	items, _, _, err := s.enrich(r.Context(), uid, []*Project{p})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, status, items[0])
	return nil
}

func (s *service) create(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	in, present, err := readInput(w, r)
	if err != nil {
		return err
	}
	if !present["name"] {
		return httpx.BadRequest("项目名称不能为空")
	}
	ctx := r.Context()
	p := &Project{UserID: uid, Thresholds: append([]int32(nil), DefaultAlertThresholds...)}
	if err := apply(ctx, s.d.DB, p, in, present); err != nil {
		return err
	}
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, uid); err != nil { // 串行化同一用户的新建，保证上限
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM projects WHERE user_id = $1 AND archived_at IS NULL`, uid).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerUser {
			return httpx.Conflict(fmt.Sprintf("每个账号最多 %d 个未归档的项目，请先归档不用的项目", MaxPerUser))
		}
		np, err := scan(tx.QueryRow(ctx, `INSERT INTO projects (id, user_id, name, note, budget_period, budget_limit_micros, alert_thresholds_ppm,
				official_only, self_only, model_scope) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING `+cols,
			ids.New(), uid, p.Name, p.Note, p.Period, p.Limit, p.Thresholds, p.OfficialOnly, p.SelfOnly, p.ModelScope))
		if db.IsUniqueViolation(err, "projects_user_name_uq") {
			return errDupName
		}
		if err != nil {
			return err
		}
		p = np
		return writeAudit(ctx, tx, "project.create", p, nil)
	})
	if err != nil {
		return err
	}
	return s.respond(w, r, http.StatusCreated, uid, p)
}

func (s *service) patch(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Project)
	if err != nil {
		return err
	}
	in, present, err := readInput(w, r)
	if err != nil {
		return err
	}
	if len(present) == 0 {
		return httpx.BadRequest("至少修改一项")
	}
	ctx := r.Context()
	var out *Project
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := get(ctx, tx, uid, id, true)
		if err != nil {
			return err
		}
		if p.ArchivedAt != nil {
			return httpx.Conflict("项目已归档，取消归档后才能修改")
		}
		before := auditOf(p)
		if err := apply(ctx, tx, p, in, present); err != nil {
			return err
		}
		np, err := scan(tx.QueryRow(ctx, `UPDATE projects SET name = $2, note = $3, budget_period = $4, budget_limit_micros = $5,
				alert_thresholds_ppm = $6, official_only = $7, self_only = $8, model_scope = $9, version = version + 1, updated_at = now()
			WHERE id = $1 RETURNING `+cols, id, p.Name, p.Note, p.Period, p.Limit, p.Thresholds, p.OfficialOnly, p.SelfOnly, p.ModelScope))
		if db.IsUniqueViolation(err, "projects_user_name_uq") {
			return errDupName
		}
		if err != nil {
			return err
		}
		out = np
		return writeAudit(ctx, tx, "project.update", np, before)
	})
	if err != nil {
		return err
	}
	return s.respond(w, r, http.StatusOK, uid, out)
}

func (s *service) archive(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Project)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out *Project
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := get(ctx, tx, uid, id, true)
		if err != nil {
			return err
		}
		if p.ArchivedAt != nil {
			out = p
			return nil // 幂等
		}
		// 锁住项目里的 Key 行再数，防止同时有人把启用中的 Key 移进来
		var n int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM api_keys WHERE project_id = $1 AND status = $2 FOR UPDATE) k`,
			id, enum.KeyEnabled).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return httpx.Conflict(fmt.Sprintf("项目「%s」里还有 %d 把启用中的 API Key：请先把它们移到其他项目或停用，再归档", p.Name, n))
		}
		before := auditOf(p)
		np, err := scan(tx.QueryRow(ctx, `UPDATE projects SET archived_at = now(), version = version + 1, updated_at = now()
			WHERE id = $1 RETURNING `+cols, id))
		if err != nil {
			return err
		}
		out = np
		return writeAudit(ctx, tx, "project.archive", np, before)
	})
	if err != nil {
		return err
	}
	return s.respond(w, r, http.StatusOK, uid, out)
}

func (s *service) unarchive(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Project)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out *Project
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, uid); err != nil {
			return err
		}
		p, err := get(ctx, tx, uid, id, true)
		if err != nil {
			return err
		}
		if p.ArchivedAt == nil {
			out = p
			return nil
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM projects WHERE user_id = $1 AND archived_at IS NULL`, uid).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerUser {
			return httpx.Conflict(fmt.Sprintf("每个账号最多 %d 个未归档的项目，请先归档不用的项目", MaxPerUser))
		}
		before := auditOf(p)
		np, err := scan(tx.QueryRow(ctx, `UPDATE projects SET archived_at = NULL, version = version + 1, updated_at = now()
			WHERE id = $1 RETURNING `+cols, id))
		if db.IsUniqueViolation(err, "projects_user_name_uq") {
			return httpx.Conflict("已有同名的未归档项目，请先改名再取消归档")
		}
		if err != nil {
			return err
		}
		out = np
		return writeAudit(ctx, tx, "project.unarchive", np, before)
	})
	if err != nil {
		return err
	}
	return s.respond(w, r, http.StatusOK, uid, out)
}

// moveKeys 在事务里把本人的若干 Key 移到项目 to（nil = 移出，回到未分组）。目标项目必须是本人的、未归档的。
// 不改 api_keys.version（项目归属不影响 Key 的其他设置；网关每次请求按 project_id 现读项目策略）。
func moveKeys(ctx context.Context, tx pgx.Tx, uid int64, keyIDs []int64, to *int64) (int, error) {
	var toName any
	if to != nil {
		// 与归档互斥：先给项目行加共享锁再查归档（归档时先锁项目再数启用中的 Key）；先查后锁会在并发归档时读到旧状态
		p, err := getShared(ctx, tx, uid, *to)
		if err != nil {
			return 0, err
		}
		if p.ArchivedAt != nil {
			return 0, httpx.Conflict("项目「" + p.Name + "」已归档，不能再放 Key 进来")
		}
		toName = p.Name
	}
	moved := 0
	for _, kid := range keyIDs {
		var from *int64
		var name string
		err := tx.QueryRow(ctx, `SELECT project_id, name FROM api_keys WHERE id = $1 AND user_id = $2 AND status <> $3 FOR UPDATE`,
			kid, uid, enum.KeyDeleted).Scan(&from, &name)
		if db.IsNoRows(err) {
			return 0, httpx.NotFound("API Key 不存在")
		}
		if err != nil {
			return 0, err
		}
		if (from == nil && to == nil) || (from != nil && to != nil && *from == *to) {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE api_keys SET project_id = $2, updated_at = now() WHERE id = $1`, kid, to); err != nil {
			return 0, err
		}
		fmtP := func(p *int64) any {
			if p == nil {
				return nil
			}
			return ids.Format(ids.Project, *p)
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "api_key.move_project", ObjectType: "api_key", ObjectID: ids.Format(ids.APIKey, kid),
			Before: map[string]any{"project_id": fmtP(from)}, After: map[string]any{"project_id": fmtP(to), "project_name": toName, "key_name": name}}); err != nil {
			return 0, err
		}
		moved++
	}
	return moved, nil
}

func (s *service) setKeyProject(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	kid, err := httpx.PathID(r, "id", ids.APIKey)
	if err != nil {
		return err
	}
	var req struct {
		ProjectID *string `json:"project_id"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	var to *int64
	if req.ProjectID != nil && *req.ProjectID != "" {
		v, err := ids.Parse(ids.Project, *req.ProjectID)
		if err != nil {
			return httpx.BadRequest("project_id 格式不对")
		}
		to = &v
	}
	ctx := r.Context()
	if err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		_, err := moveKeys(ctx, tx, uid, []int64{kid}, to)
		return err
	}); err != nil {
		return err
	}
	var pid *string
	if to != nil {
		v := ids.Format(ids.Project, *to)
		pid = &v
	}
	httpx.OK(w, map[string]any{"key_id": ids.Format(ids.APIKey, kid), "project_id": pid})
	return nil
}

func (s *service) addKeys(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Project)
	if err != nil {
		return err
	}
	var req struct {
		KeyIDs []string `json:"key_ids"`
	}
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	if len(req.KeyIDs) == 0 {
		return httpx.BadRequest("请选择要移入的 API Key")
	}
	if len(req.KeyIDs) > MaxMoveKeys {
		return httpx.BadRequest(fmt.Sprintf("一次最多移入 %d 把 Key", MaxMoveKeys))
	}
	kids := make([]int64, 0, len(req.KeyIDs))
	seen := map[int64]bool{}
	for _, s := range req.KeyIDs {
		v, err := ids.Parse(ids.APIKey, s)
		if err != nil {
			return httpx.BadRequest("key_ids 里有格式不对的 Key ID")
		}
		if !seen[v] {
			seen[v] = true
			kids = append(kids, v)
		}
	}
	ctx := r.Context()
	var moved int
	if err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var err error
		moved, err = moveKeys(ctx, tx, uid, kids, &id)
		return err
	}); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"project_id": ids.Format(ids.Project, id), "moved": moved})
	return nil
}
