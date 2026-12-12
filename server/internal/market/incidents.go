package market

// 运营可发布事故公告，记录开始时间、影响范围与恢复情况。
//
//	表：status_incidents、status_incident_updates（迁移 20261121000501）
//	管理端（运营、超管；每个写操作同事务写审计，写完清状态页缓存）：
//	  GET    /api/admin/status-incidents                 列表（含已撤下），带进展更新
//	  POST   /api/admin/status-incidents                 发布 {title, impact, models, body, started_at?}
//	  PUT    /api/admin/status-incidents/{id}            修改标题、影响、模型、说明、开始时间
//	  POST   /api/admin/status-incidents/{id}/updates    追加进展 {body, resolve?}（resolve = 同时标记恢复）
//	  POST   /api/admin/status-incidents/{id}/resolve    标记恢复 {resolved_at?, note?}
//	  DELETE /api/admin/status-incidents/{id}            撤下（发错了；前台不再显示，留档不删）
//	前台：进行中（未恢复）与近 14 天恢复的、没撤下的公告。

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// IncidentKind 是事故公告的对外 ID 前缀（inc_…）。
const IncidentKind ids.Kind = "inc"

// IncidentUpdateKind 是事故进展更新的对外 ID 前缀（inu_…）。
const IncidentUpdateKind ids.Kind = "inu"

// 影响程度。
const (
	ImpactMinor  = "minor"  // 部分请求受影响
	ImpactMajor  = "major"  // 大面积失败或明显变慢
	ImpactOutage = "outage" // 完全不可用
)

// IncidentRecentDays 是前台展示已恢复事故的天数。
const IncidentRecentDays = 14

// 字段上限。
const (
	maxIncidentTitle  = 100
	maxIncidentBody   = 2000
	maxIncidentUpdate = 1000
	maxIncidentModels = 20
)

// IncidentUpdate 是一条进展更新。
type IncidentUpdate struct {
	ID        string    `json:"id"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// Incident 是一条事故公告。
type Incident struct {
	ID         string           `json:"id"`
	Title      string           `json:"title"`
	Impact     string           `json:"impact"`
	Models     []string         `json:"models"` // 空 = 全站
	Body       string           `json:"body"`
	StartedAt  time.Time        `json:"started_at"`
	ResolvedAt *time.Time       `json:"resolved_at"`
	Active     bool             `json:"active"`
	Hidden     bool             `json:"hidden,omitempty"` // 只在管理端有意义
	UpdatedAt  time.Time        `json:"updated_at"`
	Updates    []IncidentUpdate `json:"updates"`
}

const incidentCols = `id, title, impact, models, body, started_at, resolved_at, hidden, updated_at`

func scanIncidents(ctx context.Context, q db.Querier, where string, args ...any) ([]Incident, error) {
	rows, err := q.Query(ctx, `SELECT `+incidentCols+` FROM status_incidents WHERE `+where+` ORDER BY (resolved_at IS NULL) DESC, started_at DESC, id DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	out := []Incident{}
	var idList []int64
	for rows.Next() {
		var x Incident
		var id int64
		if err := rows.Scan(&id, &x.Title, &x.Impact, &x.Models, &x.Body, &x.StartedAt, &x.ResolvedAt, &x.Hidden, &x.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		x.ID = ids.Format(IncidentKind, id)
		x.Active = x.ResolvedAt == nil && !x.Hidden
		if x.Models == nil {
			x.Models = []string{}
		}
		x.Updates = []IncidentUpdate{}
		out = append(out, x)
		idList = append(idList, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(idList) == 0 {
		return out, nil
	}
	pos := map[string]int{}
	for i, x := range out {
		pos[x.ID] = i
	}
	rows, err = q.Query(ctx, `SELECT id, incident_id, body, created_at FROM status_incident_updates WHERE incident_id = ANY ($1) ORDER BY created_at DESC, id DESC`, idList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, iid int64
		var u IncidentUpdate
		if err := rows.Scan(&id, &iid, &u.Body, &u.CreatedAt); err != nil {
			return nil, err
		}
		u.ID = ids.Format(IncidentUpdateKind, id)
		if i, ok := pos[ids.Format(IncidentKind, iid)]; ok {
			out[i].Updates = append(out[i].Updates, u)
		}
	}
	return out, rows.Err()
}

// PublicIncidents 是前台可见的事故：没撤下，且进行中或近 14 天内恢复。
func PublicIncidents(ctx context.Context, q db.Querier, now time.Time) ([]Incident, error) {
	return scanIncidents(ctx, q, `NOT hidden AND (resolved_at IS NULL OR resolved_at >= $1)`, now.Add(-IncidentRecentDays*24*time.Hour))
}

type incidentReq struct {
	Title     string     `json:"title"`
	Impact    string     `json:"impact"`
	Models    []string   `json:"models"`
	Body      string     `json:"body"`
	StartedAt *time.Time `json:"started_at"`
}

// normalizeIncident 校验并规范化发布 / 修改请求；模型须在目录里。
func normalizeIncident(ctx context.Context, q db.Querier, req *incidentReq, now time.Time) error {
	req.Title = strings.TrimSpace(req.Title)
	if n := utf8.RuneCountInString(req.Title); n < 1 || n > maxIncidentTitle {
		return httpx.BadRequest("标题 1～100 字")
	}
	req.Impact = strings.TrimSpace(req.Impact)
	if req.Impact != ImpactMinor && req.Impact != ImpactMajor && req.Impact != ImpactOutage {
		return httpx.BadRequest("impact 取 minor（部分受影响）/ major（大面积失败或变慢）/ outage（完全不可用）")
	}
	req.Body = strings.TrimSpace(req.Body)
	if utf8.RuneCountInString(req.Body) > maxIncidentBody {
		return httpx.BadRequest("说明最多 2000 字")
	}
	models := []string{}
	for _, m := range req.Models {
		if m = strings.TrimSpace(m); m != "" && !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	if len(models) > maxIncidentModels {
		return httpx.BadRequest("受影响模型最多 20 个；影响全站时不选模型")
	}
	if len(models) > 0 {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM models_catalog WHERE model_code = ANY ($1)`, models).Scan(&n); err != nil {
			return err
		}
		if n != len(models) {
			return httpx.BadRequest("有模型不在目录里")
		}
	}
	req.Models = models
	if req.StartedAt == nil {
		t := now
		req.StartedAt = &t
	}
	if req.StartedAt.After(now.Add(5 * time.Minute)) {
		return httpx.BadRequest("开始时间不能晚于现在")
	}
	if req.StartedAt.Before(now.Add(-30 * 24 * time.Hour)) {
		return httpx.BadRequest("开始时间不能早于 30 天前")
	}
	return nil
}

func (h *handlers) loadIncident(ctx context.Context, q db.Querier, id int64) (Incident, error) {
	xs, err := scanIncidents(ctx, q, `id = $1`, id)
	if err != nil {
		return Incident{}, err
	}
	if len(xs) == 0 {
		return Incident{}, httpx.NotFound("公告不存在")
	}
	return xs[0], nil
}

// GET /api/admin/status-incidents
func (h *handlers) adminIncidents(w http.ResponseWriter, r *http.Request) error {
	items, err := scanIncidents(r.Context(), h.d.DB, `true`)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

// POST /api/admin/status-incidents
func (h *handlers) createIncident(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	var req incidentReq
	if err := httpx.ReadJSON(w, r, &req, 32<<10); err != nil {
		return err
	}
	now := h.now()
	if err := normalizeIncident(ctx, h.d.DB, &req, now); err != nil {
		return err
	}
	me, err := staffOf(ctx)
	if err != nil {
		return err
	}
	var out Incident
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		id := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO status_incidents (id, title, impact, models, body, started_at, created_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`, id, req.Title, req.Impact, req.Models, req.Body, *req.StartedAt, me, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "status_incident.create", ObjectType: "status_incident", ObjectID: ids.Format(IncidentKind, id),
			After: map[string]any{"title": req.Title, "impact": req.Impact, "models": req.Models, "started_at": req.StartedAt}}); err != nil {
			return err
		}
		out, err = h.loadIncident(ctx, tx, id)
		return err
	})
	if err != nil {
		return err
	}
	h.cache.InvalidateStatus(ctx)
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

// lockIncident 锁一条公告。
func lockIncident(ctx context.Context, tx pgx.Tx, id int64) (resolved *time.Time, hidden bool, started time.Time, err error) {
	err = tx.QueryRow(ctx, `SELECT resolved_at, hidden, started_at FROM status_incidents WHERE id = $1 FOR UPDATE`, id).Scan(&resolved, &hidden, &started)
	if db.IsNoRows(err) {
		err = httpx.NotFound("公告不存在")
	}
	return
}

// PUT /api/admin/status-incidents/{id}
func (h *handlers) updateIncident(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", IncidentKind)
	if err != nil {
		return err
	}
	var req incidentReq
	if err := httpx.ReadJSON(w, r, &req, 32<<10); err != nil {
		return err
	}
	now := h.now()
	var out Incident
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		resolved, hidden, started, err := lockIncident(ctx, tx, id)
		if err != nil {
			return err
		}
		if hidden {
			return httpx.Conflict("公告已撤下，不能再改")
		}
		if req.StartedAt == nil {
			req.StartedAt = &started
		}
		if err := normalizeIncident(ctx, tx, &req, now); err != nil {
			return err
		}
		if resolved != nil && req.StartedAt.After(*resolved) {
			return httpx.BadRequest("开始时间不能晚于恢复时间")
		}
		before, err := h.loadIncident(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE status_incidents SET title = $2, impact = $3, models = $4, body = $5, started_at = $6, updated_at = $7 WHERE id = $1`,
			id, req.Title, req.Impact, req.Models, req.Body, *req.StartedAt, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "status_incident.update", ObjectType: "status_incident", ObjectID: ids.Format(IncidentKind, id),
			Before: map[string]any{"title": before.Title, "impact": before.Impact, "models": before.Models, "started_at": before.StartedAt},
			After:  map[string]any{"title": req.Title, "impact": req.Impact, "models": req.Models, "started_at": req.StartedAt}}); err != nil {
			return err
		}
		out, err = h.loadIncident(ctx, tx, id)
		return err
	})
	if err != nil {
		return err
	}
	h.cache.InvalidateStatus(ctx)
	httpx.OK(w, out)
	return nil
}

type incidentUpdateReq struct {
	Body    string `json:"body"`
	Resolve bool   `json:"resolve"`
}

// POST /api/admin/status-incidents/{id}/updates
func (h *handlers) addIncidentUpdate(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", IncidentKind)
	if err != nil {
		return err
	}
	var req incidentUpdateReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	req.Body = strings.TrimSpace(req.Body)
	if n := utf8.RuneCountInString(req.Body); n < 1 || n > maxIncidentUpdate {
		return httpx.BadRequest("进展 1～1000 字")
	}
	h2, err := h.appendUpdate(ctx, id, req.Body, req.Resolve, nil)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, h2)
	return nil
}

type incidentResolveReq struct {
	ResolvedAt *time.Time `json:"resolved_at"`
	Note       string     `json:"note"`
}

// POST /api/admin/status-incidents/{id}/resolve
func (h *handlers) resolveIncident(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", IncidentKind)
	if err != nil {
		return err
	}
	var req incidentResolveReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	req.Note = strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(req.Note) > maxIncidentUpdate {
		return httpx.BadRequest("说明最多 1000 字")
	}
	if req.Note == "" {
		req.Note = "已恢复。"
	}
	out, err := h.appendUpdate(ctx, id, req.Note, true, req.ResolvedAt)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// appendUpdate 追加一条进展；resolve 为真时同时标记恢复（resolvedAt 为空取现在）。
func (h *handlers) appendUpdate(ctx context.Context, id int64, body string, resolve bool, resolvedAt *time.Time) (Incident, error) {
	me, err := staffOf(ctx)
	if err != nil {
		return Incident{}, err
	}
	now := h.now()
	var out Incident
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		resolved, hidden, started, err := lockIncident(ctx, tx, id)
		if err != nil {
			return err
		}
		if hidden {
			return httpx.Conflict("公告已撤下")
		}
		if resolve && resolved != nil {
			return httpx.Conflict("这条事故已标记恢复")
		}
		uid := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO status_incident_updates (id, incident_id, body, created_by, created_at) VALUES ($1, $2, $3, $4, $5)`,
			uid, id, body, me, now); err != nil {
			return err
		}
		action, after := "status_incident.add_update", map[string]any{"body": body}
		if resolve {
			at := now
			if resolvedAt != nil {
				at = *resolvedAt
			}
			if at.Before(started) || at.After(now.Add(5*time.Minute)) {
				return httpx.BadRequest("恢复时间要在开始时间与现在之间")
			}
			if _, err := tx.Exec(ctx, `UPDATE status_incidents SET resolved_at = $2, updated_at = $3 WHERE id = $1`, id, at, now); err != nil {
				return err
			}
			action, after["resolved_at"] = "status_incident.resolve", at
		} else if _, err := tx.Exec(ctx, `UPDATE status_incidents SET updated_at = $2 WHERE id = $1`, id, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "status_incident", ObjectID: ids.Format(IncidentKind, id), After: after}); err != nil {
			return err
		}
		out, err = h.loadIncident(ctx, tx, id)
		return err
	})
	if err != nil {
		return Incident{}, err
	}
	h.cache.InvalidateStatus(ctx)
	return out, nil
}

// DELETE /api/admin/status-incidents/{id}（撤下，留档）
func (h *handlers) hideIncident(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", IncidentKind)
	if err != nil {
		return err
	}
	now := h.now()
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		_, hidden, _, err := lockIncident(ctx, tx, id)
		if err != nil {
			return err
		}
		if hidden {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE status_incidents SET hidden = true, updated_at = $2 WHERE id = $1`, id, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "status_incident.hide", ObjectType: "status_incident", ObjectID: ids.Format(IncidentKind, id)})
	})
	if err != nil {
		return err
	}
	h.cache.InvalidateStatus(ctx)
	httpx.OK(w, map[string]any{"ok": true})
	return nil
}
