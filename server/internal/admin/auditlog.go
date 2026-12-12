package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type auditDTO struct {
	ID         string          `json:"id"`
	CreatedAt  time.Time       `json:"created_at"`
	ActorType  enum.ActorType  `json:"actor_type"`
	ActorID    *string         `json:"actor_id"`
	ActorName  *string         `json:"actor_name"` // 后台账号显示名（用户和系统为空）
	Action     string          `json:"action"`
	ObjectType string          `json:"object_type"`
	ObjectID   string          `json:"object_id"`
	Reason     *string         `json:"reason"` // after.reason 或 after.opinion，便于列表展示
	Before     json.RawMessage `json:"before"`
	After      json.RawMessage `json:"after"`
	IP         *string         `json:"ip"`
	UserAgent  *string         `json:"user_agent"`
	RequestID  *string         `json:"request_id"`
	// 系统自动动作的规则名、中文名、版本与命中依据（为空 = 人工或非规则动作）；列表据此显示「系统自动」标签
	AutoRule        *string         `json:"auto_rule"`
	AutoRuleLabel   *string         `json:"auto_rule_label"`
	AutoRuleVersion *int            `json:"auto_rule_version"`
	AutoBasis       json.RawMessage `json:"auto_basis"`
}

// parseActor 解析 actor 查询参数：stf_… / usr_… / system。
func parseActor(v string) (int16, *int64, error) {
	switch {
	case v == "system":
		return enum.ActorSystem, nil, nil
	case strings.HasPrefix(v, string(ids.Staff)+"_"):
		id, err := ids.Parse(ids.Staff, v)
		if err != nil {
			return 0, nil, httpx.BadRequest("actor 格式不对")
		}
		return enum.ActorStaff, &id, nil
	case strings.HasPrefix(v, string(ids.User)+"_"):
		id, err := ids.Parse(ids.User, v)
		if err != nil {
			return 0, nil, httpx.BadRequest("actor 格式不对")
		}
		return enum.ActorUser, &id, nil
	}
	return 0, nil, httpx.BadRequest("actor 取 stf_…、usr_… 或 system")
}

// GET /api/admin/audit?actor=&actor_type=&action=&object_type=&object_id=&from=&to=&page=&page_size=
// action 以 * 结尾时按前缀匹配（如 staff.*）。按时间倒序。
func (h *handler) listAudit(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	var a sqlArgs
	if v := strings.TrimSpace(q.Get("actor")); v != "" {
		t, id, err := parseActor(v)
		if err != nil {
			return err
		}
		a.add(`l.actor_type = ?`, t)
		if id != nil {
			a.add(`l.actor_id = ?`, *id)
		}
	} else if v, ok, err := parseEnumQuery(r, "actor_type", enum.ParseActorType); err != nil {
		return err
	} else if ok {
		a.add(`l.actor_type = ?`, v)
	}
	if v := strings.TrimSpace(q.Get("action")); v != "" {
		if strings.HasSuffix(v, "*") {
			prefix := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.TrimSuffix(v, "*"))
			a.add(`l.action LIKE ?`, prefix+"%")
		} else {
			a.add(`l.action = ?`, v)
		}
	}
	if v := strings.TrimSpace(q.Get("object_type")); v != "" {
		a.add(`l.object_type = ?`, v)
	}
	switch q.Get("auto") {
	case "true":
		a.add(`l.auto_rule IS NOT NULL`)
	case "false":
		a.add(`l.auto_rule IS NULL`)
	}
	if v := strings.TrimSpace(q.Get("object_id")); v != "" {
		a.add(`l.object_id = ?`, v)
	}
	from, err := parseTimeQuery(r, "from")
	if err != nil {
		return err
	}
	to, err := parseTimeQuery(r, "to")
	if err != nil {
		return err
	}
	if from != nil && to != nil && !from.Before(*to) {
		return httpx.BadRequest("from 必须早于 to")
	}
	if from != nil {
		a.add(`l.created_at >= ?`, *from)
	}
	if to != nil {
		a.add(`l.created_at < ?`, *to)
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs l`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, `
		SELECT l.id, l.created_at, l.actor_type, l.actor_id, COALESCE(NULLIF(s.display_name, ''), s.username),
		       l.action, l.object_type, l.object_id, l.before, l.after, host(l.ip), l.user_agent, l.request_id,
		       COALESCE(l.after->>'reason', l.after->>'opinion'), l.auto_rule, l.auto_rule_version, l.auto_basis
		FROM audit_logs l
		LEFT JOIN staff s ON l.actor_type = `+itoa(int(enum.ActorStaff))+` AND s.id = l.actor_id`+a.where()+`
		ORDER BY l.created_at DESC, l.id DESC LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (auditDTO, error) {
		var d auditDTO
		var id int64
		var actorType int16
		var actorID *int64
		var before, after, basis []byte
		err := row.Scan(&id, &d.CreatedAt, &actorType, &actorID, &d.ActorName, &d.Action, &d.ObjectType, &d.ObjectID,
			&before, &after, &d.IP, &d.UserAgent, &d.RequestID, &d.Reason, &d.AutoRule, &d.AutoRuleVersion, &basis)
		if d.AutoRule != nil {
			l := automation.Label(*d.AutoRule)
			d.AutoRuleLabel = &l
			d.AutoBasis = rawOrNull(basis)
		}
		utc(&d.CreatedAt)
		d.ID = ids.Format(ids.Audit, id)
		d.ActorType = enum.ActorType(actorType)
		d.ActorID = actorRef(actorType, actorID)
		d.Before, d.After = rawOrNull(before), rawOrNull(after)
		return d, err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}
