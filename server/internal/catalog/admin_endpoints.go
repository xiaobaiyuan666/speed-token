package catalog

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 待复核动作（official_endpoints.pending_action）。
const (
	PendingCreate = "create"
	PendingUpdate = "update"
)

// EndpointStateDTO 是端点可变字段的对外形式（也用于 pending.payload）。
type EndpointStateDTO struct {
	Vendor         string              `json:"vendor"`
	Host           string              `json:"host"`
	Protocol       enum.Protocol       `json:"protocol"`
	APIBase        string              `json:"api_base"`
	ProviderPrefix string              `json:"provider_prefix"`
	ModelCodes     []string            `json:"model_codes"`
	Status         enum.EndpointStatus `json:"status"`
}

func stateDTO(s EndpointState) EndpointStateDTO {
	return EndpointStateDTO{Vendor: s.Vendor, Host: s.Host, Protocol: enum.Protocol(s.Protocol), APIBase: s.APIBase,
		ProviderPrefix: s.ProviderPrefix, ModelCodes: s.ModelCodes, Status: enum.EndpointStatus(s.Status)}
}

// PendingDTO 是待复核的变更。
type PendingDTO struct {
	Action      string           `json:"action"`
	Payload     EndpointStateDTO `json:"payload"`
	Changes     []string         `json:"changes"` // 与当前值不同的字段名
	RequestedBy string           `json:"requested_by"`
	// RequestedByName 是发起人显示名（display_name，未设时 username）
	RequestedByName *string   `json:"requested_by_name"`
	RequestedAt     time.Time `json:"requested_at"`
}

// EndpointDTO 是管理端官方端点表的一行。
type EndpointDTO struct {
	ID string `json:"id"`
	EndpointStateDTO
	Pending    *PendingDTO `json:"pending"`
	CreatedBy  *string     `json:"created_by"`
	ReviewedBy *string     `json:"reviewed_by"`
	// CreatedByName、ReviewedByName 是后台账号显示名
	CreatedByName  *string    `json:"created_by_name"`
	ReviewedByName *string    `json:"reviewed_by_name"`
	ReviewedAt     *time.Time `json:"reviewed_at"`
	ReviewNote     *string    `json:"review_note"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func staffRef(id *int64) *string {
	if id == nil {
		return nil
	}
	s := ids.Format(ids.Staff, *id)
	return &s
}

func changedFields(a, b EndpointState) []string {
	var out []string
	if a.Vendor != b.Vendor {
		out = append(out, "vendor")
	}
	if a.Host != b.Host {
		out = append(out, "host")
	}
	if a.Protocol != b.Protocol {
		out = append(out, "protocol")
	}
	if a.APIBase != b.APIBase {
		out = append(out, "api_base")
	}
	if a.ProviderPrefix != b.ProviderPrefix {
		out = append(out, "provider_prefix")
	}
	if strings.Join(a.ModelCodes, ",") != strings.Join(b.ModelCodes, ",") {
		out = append(out, "model_codes")
	}
	if a.Status != b.Status {
		out = append(out, "status")
	}
	return out
}

func endpointDTO(e *Endpoint) EndpointDTO {
	d := EndpointDTO{ID: ids.Format(ids.Endpoint, e.ID), EndpointStateDTO: stateDTO(e.state()),
		CreatedBy: staffRef(e.CreatedBy), ReviewedBy: staffRef(e.ReviewedBy), ReviewedAt: e.ReviewedAt, ReviewNote: e.ReviewNote,
		CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt}
	if e.PendingAction != nil && e.PendingPayload != nil && e.RequestedBy != nil && e.RequestedAt != nil {
		changes := changedFields(e.state(), *e.PendingPayload)
		if *e.PendingAction == PendingCreate {
			changes = []string{}
		}
		if changes == nil {
			changes = []string{}
		}
		d.Pending = &PendingDTO{Action: *e.PendingAction, Payload: stateDTO(*e.PendingPayload), Changes: changes,
			RequestedBy: ids.Format(ids.Staff, *e.RequestedBy), RequestedAt: *e.RequestedAt}
	}
	return d
}

type adminEndpoints struct{ d *app.Deps }

// named 是单条响应：endpointDTO 加显示名（查名失败只少名字，不影响已提交的写操作的响应）。
func (h *adminEndpoints) named(r *http.Request, e *Endpoint) EndpointDTO {
	one := []EndpointDTO{endpointDTO(e)}
	_ = fillEndpointStaffNames(r.Context(), h.d.DB, one)
	return one[0]
}

func staffID(r *http.Request) (int64, error) {
	s := auth.StaffSession(r.Context())
	if s == nil {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return s.SubjectID, nil
}

func (h *adminEndpoints) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	var status int16
	if s := q.Get("status"); s != "" {
		v, err := enum.ParseEndpointStatus(s)
		if err != nil {
			return httpx.BadRequest("status 取 pending_review、enabled 或 disabled")
		}
		status = v
	}
	pendingOnly := q.Get("pending") == "true"
	host := escapeLike(strings.ToLower(q.Get("q")))
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	where := `($1 = 0 OR status = $1) AND (NOT $2 OR pending_action IS NOT NULL)
		AND ($3 = '' OR host LIKE '%' || $3 || '%' OR vendor ILIKE '%' || $3 || '%')`
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM official_endpoints WHERE `+where, status, pendingOnly, host).Scan(&total); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE `+where+`
		ORDER BY (pending_action IS NOT NULL) DESC, vendor, host, protocol LIMIT $4 OFFSET $5`,
		status, pendingOnly, host, page.PageSize, page.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []EndpointDTO{}
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return err
		}
		items = append(items, endpointDTO(e))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := fillEndpointStaffNames(ctx, h.d.DB, items); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, page))
	return nil
}

// endpointInput 是 POST / PATCH 的请求体；PATCH 只合并出现的字段。
type endpointInput struct {
	Vendor         opt[string]              `json:"vendor"`
	Host           opt[string]              `json:"host"`
	Protocol       opt[enum.Protocol]       `json:"protocol"`
	APIBase        opt[string]              `json:"api_base"`
	ProviderPrefix opt[string]              `json:"provider_prefix"`
	ModelCodes     opt[[]string]            `json:"model_codes"`
	Status         opt[enum.EndpointStatus] `json:"status"`
	Reason         opt[string]              `json:"reason"`
}

func (in *endpointInput) apply(s *EndpointState) error {
	str := func(o opt[string], dst *string, name string) error {
		if !o.Set {
			return nil
		}
		if o.Null {
			return httpx.BadRequest(name + " 不能为空")
		}
		*dst = o.V
		return nil
	}
	if err := str(in.Vendor, &s.Vendor, "vendor"); err != nil {
		return err
	}
	if err := str(in.Host, &s.Host, "host"); err != nil {
		return err
	}
	if err := str(in.APIBase, &s.APIBase, "api_base"); err != nil {
		return err
	}
	if in.ProviderPrefix.Set {
		s.ProviderPrefix = ""
		if !in.ProviderPrefix.Null {
			s.ProviderPrefix = in.ProviderPrefix.V
		}
	}
	if in.Protocol.Set {
		if in.Protocol.Null {
			return httpx.BadRequest("protocol 不能为空")
		}
		s.Protocol = int16(in.Protocol.V)
	}
	if in.ModelCodes.Set {
		s.ModelCodes = []string{}
		if !in.ModelCodes.Null {
			s.ModelCodes = in.ModelCodes.V
		}
	}
	if in.Status.Set {
		if in.Status.Null {
			return httpx.BadRequest("status 不能为空")
		}
		// 待复核只能由系统设置；运营只能申请启用或停用
		if int16(in.Status.V) == enum.EndpointPendingReview {
			return httpx.BadRequest("status 只能申请改为 enabled 或 disabled")
		}
		s.Status = int16(in.Status.V)
	}
	return nil
}

// checkEndpointState 做依赖库的校验：模型存在、(host, protocol) 不与其他行冲突。
func (h *adminEndpoints) checkEndpointState(r *http.Request, q db.Querier, selfID int64, s *EndpointState) error {
	if msg := validateEndpoint(s); msg != "" {
		return httpx.BadRequest(msg)
	}
	unknown, err := unknownModels(r.Context(), q, s.ModelCodes)
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		return httpx.BadRequest("模型目录里没有：" + strings.Join(unknown, "、"))
	}
	var dup bool
	if err := q.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM official_endpoints WHERE host = $1 AND protocol = $2 AND id <> $3)`,
		s.Host, s.Protocol, selfID).Scan(&dup); err != nil {
		return err
	}
	if dup {
		return httpx.Conflict("同一主机、同一协议的端点已存在")
	}
	return nil
}

// create：运营发起新增。落一行「待复核」，pending_action = create，超管复核通过后才启用。
// 单管理员模式下发起即生效（同一事务直接启用，见 oneStep）。
func (h *adminEndpoints) create(w http.ResponseWriter, r *http.Request) error {
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var in endpointInput
	if err := httpx.ReadJSON(w, r, &in, 0); err != nil {
		return err
	}
	for _, f := range []struct {
		set  bool
		name string
	}{{in.Vendor.Set, "vendor"}, {in.Host.Set, "host"}, {in.Protocol.Set, "protocol"}, {in.APIBase.Set, "api_base"}} {
		if !f.set {
			return httpx.BadRequest(f.name + " 必填")
		}
	}
	if in.Status.Set {
		return httpx.BadRequest("新增端点不能指定 status：复核通过后自动启用")
	}
	s := EndpointState{ModelCodes: []string{}, Status: enum.EndpointEnabled}
	if err := in.apply(&s); err != nil {
		return err
	}
	ctx := r.Context()
	id := ids.New()
	var out *Endpoint
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if err := h.checkEndpointState(r, tx, id, &s); err != nil {
			return err
		}
		payload, _ := json.Marshal(s)
		now := nowOf(h.d)
		if _, err := tx.Exec(ctx, `
			INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, model_codes, status, created_by,
				pending_action, pending_payload, requested_by, requested_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $9, $12)`,
			id, s.Vendor, s.Host, s.Protocol, s.APIBase, s.ProviderPrefix, s.ModelCodes, enum.EndpointPendingReview, me,
			PendingCreate, payload, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "catalog.endpoint_request", ObjectType: "official_endpoint",
			ObjectID: ids.Format(ids.Endpoint, id), After: map[string]any{"action": PendingCreate, "payload": stateDTO(s), "reason": in.Reason.V}}); err != nil {
			return err
		}
		if _, err := h.oneStep(r, tx, id, me, PendingCreate, s, in.Reason.V); err != nil {
			return err
		}
		var e error
		out, e = scanEndpoint(tx.QueryRow(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE id = $1`, id))
		return e
	})
	if err != nil {
		if db.IsUniqueViolation(err, "official_endpoints_host_protocol_key") {
			return httpx.Conflict("同一主机、同一协议的端点已存在")
		}
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, h.named(r, out))
	return nil
}

// patch：运营发起修改（含启用 / 停用）。只写 pending，不改业务列；同一端点同时只能有一个待复核变更。
// 单管理员模式下发起即生效（同一事务落到业务列，见 oneStep）。
func (h *adminEndpoints) patch(w http.ResponseWriter, r *http.Request) error {
	me, err := staffID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Endpoint)
	if err != nil {
		return err
	}
	var in endpointInput
	if err := httpx.ReadJSON(w, r, &in, 0); err != nil {
		return err
	}
	ctx := r.Context()
	var out *Endpoint
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		cur, err := scanEndpoint(tx.QueryRow(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("端点不存在")
		}
		if err != nil {
			return err
		}
		if cur.PendingAction != nil {
			return httpx.Conflict("该端点已有待复核的变更，复核完成后再提交")
		}
		next := cur.state()
		if err := in.apply(&next); err != nil {
			return err
		}
		if err := h.checkEndpointState(r, tx, id, &next); err != nil {
			return err
		}
		if len(changedFields(cur.state(), next)) == 0 {
			return httpx.BadRequest("没有任何变更")
		}
		payload, _ := json.Marshal(next)
		if _, err := tx.Exec(ctx, `UPDATE official_endpoints SET pending_action = $2, pending_payload = $3, requested_by = $4, requested_at = $5
			WHERE id = $1`, id, PendingUpdate, payload, me, nowOf(h.d)); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "catalog.endpoint_request", ObjectType: "official_endpoint",
			ObjectID: ids.Format(ids.Endpoint, id), Before: stateDTO(cur.state()),
			After: map[string]any{"action": PendingUpdate, "payload": stateDTO(next), "reason": in.Reason.V}}); err != nil {
			return err
		}
		if _, err := h.oneStep(r, tx, id, me, PendingUpdate, next, in.Reason.V); err != nil {
			return err
		}
		out, err = scanEndpoint(tx.QueryRow(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE id = $1`, id))
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, h.named(r, out))
	return nil
}

type reviewInput struct {
	Decision string `json:"decision"` // approve | reject
	Note     string `json:"note"`
}

// review：超管复核。通过：新增 → 启用、修改 → 落到业务列；驳回：新增 → 停用、修改 → 丢弃。复核人不得是发起人。
func (h *adminEndpoints) review(w http.ResponseWriter, r *http.Request) error {
	me, err := staffID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Endpoint)
	if err != nil {
		return err
	}
	var in reviewInput
	if err := httpx.ReadJSON(w, r, &in, 0); err != nil {
		return err
	}
	in.Note = strings.TrimSpace(in.Note)
	if in.Decision != "approve" && in.Decision != "reject" {
		return httpx.BadRequest("decision 取 approve 或 reject")
	}
	if in.Decision == "reject" && in.Note == "" {
		return httpx.BadRequest("驳回必须填写 note")
	}
	if len([]rune(in.Note)) > 500 {
		return httpx.BadRequest("note 最长 500 字")
	}
	ctx := r.Context()
	var out *Endpoint
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		cur, err := scanEndpoint(tx.QueryRow(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("端点不存在")
		}
		if err != nil {
			return err
		}
		if cur.PendingAction == nil || cur.PendingPayload == nil {
			return httpx.Conflict("该端点没有待复核的变更")
		}
		if *cur.RequestedBy == me {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "不能复核自己发起的变更"), "catalog.endpoint_review", "official_endpoint", ids.Format(ids.Endpoint, id)); err != nil {
				return err
			}
		}
		action, target := *cur.PendingAction, *cur.PendingPayload
		now := nowOf(h.d)
		switch {
		case in.Decision == "approve":
			err = h.applyPending(r, tx, id, action, target, me, now, in.Note)
		case action == PendingCreate:
			_, err = tx.Exec(ctx, `UPDATE official_endpoints SET status = $2, reviewed_by = $3, reviewed_at = $4, review_note = $5,
					last_requested_by = requested_by, pending_action = NULL, pending_payload = NULL, requested_by = NULL, requested_at = NULL
				WHERE id = $1`, id, enum.EndpointDisabled, me, now, in.Note)
		default:
			_, err = tx.Exec(ctx, `UPDATE official_endpoints SET reviewed_by = $2, reviewed_at = $3, review_note = $4,
					last_requested_by = requested_by, pending_action = NULL, pending_payload = NULL, requested_by = NULL, requested_at = NULL
				WHERE id = $1`, id, me, now, in.Note)
		}
		if err != nil {
			return err
		}
		if out, err = scanEndpoint(tx.QueryRow(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE id = $1`, id)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "catalog.endpoint_review", ObjectType: "official_endpoint",
			ObjectID: ids.Format(ids.Endpoint, id), Before: stateDTO(cur.state()),
			After: map[string]any{"decision": in.Decision, "action": action, "requested_by": ids.Format(ids.Staff, *cur.RequestedBy),
				"result": stateDTO(out.state()), "note": in.Note}})
	})
	if err != nil {
		if db.IsUniqueViolation(err, "official_endpoints_host_protocol_key") {
			return httpx.Conflict("同一主机、同一协议的端点已存在")
		}
		if db.IsCheckViolation(err) {
			return httpx.Wrap(httpx.CodeForbidden, "不能复核自己发起的变更", err)
		}
		return fmt.Errorf("endpoint review: %w", err)
	}
	httpx.OK(w, h.named(r, out))
	return nil
}

// applyPending 把待复核的变更落到业务列（复核通过，或单管理员模式下发起即生效）：新增 → 启用、修改 → 落到业务列。
// 落之前再查一次冲突（发起后可能有别的端点占用了同一主机与协议）。
func (h *adminEndpoints) applyPending(r *http.Request, tx pgx.Tx, id int64, action string, target EndpointState, me int64, now time.Time, note string) error {
	if action == PendingCreate {
		target.Status = enum.EndpointEnabled
	}
	if err := h.checkEndpointState(r, tx, id, &target); err != nil {
		return err
	}
	_, err := tx.Exec(r.Context(), `UPDATE official_endpoints SET vendor = $2, host = $3, protocol = $4, api_base = $5, provider_prefix = $6,
			model_codes = $7, status = $8, reviewed_by = $9, reviewed_at = $10, review_note = $11, last_requested_by = requested_by,
			pending_action = NULL, pending_payload = NULL, requested_by = NULL, requested_at = NULL
		WHERE id = $1`, id, target.Vendor, target.Host, target.Protocol, target.APIBase, target.ProviderPrefix,
		target.ModelCodes, target.Status, me, now, nullStr(note))
	return err
}

// oneStep 在发起（新增、修改）写完待复核之后调用（同一事务）：单管理员模式下直接生效（一个人只点一次），
// 复核人记为发起人，写复核审计与 approval.one_step；否则什么都不做，等超管复核。返回是否已生效。
func (h *adminEndpoints) oneStep(r *http.Request, tx pgx.Tx, id, me int64, action string, target EndpointState, reason string) (bool, error) {
	ctx := r.Context()
	ext := ids.Format(ids.Endpoint, id)
	return approval.Submit(ctx, tx, "catalog.endpoint_review", "official_endpoint", ext, func() error {
		if err := h.applyPending(r, tx, id, action, target, me, nowOf(h.d), ""); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "catalog.endpoint_review", ObjectType: "official_endpoint", ObjectID: ext,
			After: map[string]any{"decision": "approve", "action": action, "requested_by": ids.Format(ids.Staff, me), "result": stateDTO(target),
				"note": reason, "one_step": true}})
	})
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
