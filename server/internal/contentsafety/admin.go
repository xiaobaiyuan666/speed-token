package contentsafety

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 管理端命中记录接口（路由与 JSON 见 api.go）。列表与详情只给元数据和标签代码；正文只有 reveal 在两人审批通过后返回一次，
// 解密在 api 进程（d.Opener 允许 content_hit 用途），同一事务写 viewed_at 与审计 kms.decrypt、content_hit.view，
// 明文不进日志、不进 audit_logs，响应 Cache-Control: no-store。

type handler struct {
	d   *app.Deps
	st  *Store
	now func() time.Time
}

func newHandler(d *app.Deps) *handler {
	h := &handler{d: d, st: NewStore(d.DB, d.Settings), now: time.Now}
	if d.Clock != nil {
		h.now = d.Clock.Now
	}
	h.st.now = h.now
	return h
}

func (h *handler) cs(ctx context.Context) settings.ContentSafety {
	if h.d.Settings == nil {
		return settings.DefaultContentSafety()
	}
	return h.d.Settings.ContentSafety(ctx)
}

// staffID 返回当前后台账号 ID。
func staffID(r *http.Request) (int64, error) {
	s := auth.StaffSession(r.Context())
	if s == nil {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return s.SubjectID, nil
}

// staffNameSQL 是后台账号显示名子查询（与 risk、settlement 同口径）。
func staffNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

// userLabelSQL 是用户显示名（昵称，没有时脱敏手机号；与其他后台列表同口径）。
const userLabelSQL = `(SELECT COALESCE(NULLIF(u.nickname, ''), left(u.phone, 3) || '****' || right(u.phone, 4)) FROM users u WHERE u.id = h.user_id)`

// cleanText 校验必填文字（1～max 字）。
func cleanText(s, name string, max int) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", httpx.BadRequest("必须填写" + name)
	}
	if utf8.RuneCountInString(s) > max {
		return "", httpx.BadRequest(fmt.Sprintf("%s 不超过 %d 字", name, max))
	}
	return s, nil
}

func codeOf(m map[int16]string, v int16) string {
	if s, ok := m[v]; ok {
		return s
	}
	return ""
}

func parseCode(m map[int16]string, s string) (int16, bool) {
	for k, v := range m {
		if v == s {
			return k, true
		}
	}
	return 0, false
}

// parseTimeParam 解析 RFC3339 或 YYYY-MM-DD（北京日期零点；与 settlement.ParseTimeParam 同口径）。
func parseTimeParam(r *http.Request, name string) (*time.Time, error) {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return &t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, clock.Shanghai); err == nil {
		return &t, nil
	}
	return nil, httpx.BadRequest(name + " 格式为 RFC3339 或 YYYY-MM-DD")
}

type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, arg any) {
	w.args = append(w.args, arg)
	w.conds = append(w.conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(w.args))))
}

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

// ---- 列表与详情 ----

const itemCols = `h.id, h.request_id, h.created_at, h.user_id, ` + userLabelSQL + `, h.direction, h.stage, h.model_code, h.labels,
	COALESCE(h.risk_level, ''), h.action, h.status, h.legal_hold_until, h.body_enc IS NOT NULL`

func scanItem(row pgx.Row, now time.Time, extra ...any) (HitItem, *time.Time, error) {
	var it HitItem
	var id, uid int64
	var dir, stage, act, status int16
	var label *string
	var labels []byte
	var hold *time.Time
	dst := append([]any{&id, &it.RequestID, &it.CreatedAt, &uid, &label, &dir, &stage, &it.ModelCode, &labels, &it.RiskLevel, &act, &status,
		&hold, &it.BodyAvailable}, extra...)
	if err := row.Scan(dst...); err != nil {
		return it, nil, err
	}
	it.ID, it.UserID = ids.Format(ids.ContentHit, id), ids.Format(ids.User, uid)
	if label != nil {
		it.UserLabel = *label
	}
	it.Direction, it.Stage, it.Action, it.Status = codeOf(DirectionCodes, dir), codeOf(StageCodes, stage), codeOf(ActionCodes, act), codeOf(StatusCodes, status)
	it.Labels = []string{}
	_ = json.Unmarshal(labels, &it.Labels)
	it.LegalHold = hold != nil && hold.After(now)
	return it, hold, nil
}

var phoneRe = regexp.MustCompile(`^1\d{10}$`)

// hitFilters 解析列表筛选：status、direction、provider（keyword / aliyun / fake）、from、to、q、hold=1。
func (h *handler) hitFilters(r *http.Request) (*where, error) {
	q := r.URL.Query()
	f := &where{}
	if v := q.Get("status"); v != "" {
		st, ok := parseCode(StatusCodes, v)
		if !ok {
			return nil, httpx.BadParam("status 取 pending、confirmed 或 false_positive")
		}
		f.add("h.status = ?", st)
	}
	if v := q.Get("direction"); v != "" {
		d, ok := parseCode(DirectionCodes, v)
		if !ok {
			return nil, httpx.BadRequest("direction 取 input 或 output")
		}
		f.add("h.direction = ?", d)
	}
	if v := strings.TrimSpace(q.Get("provider")); v != "" {
		f.add("h.provider = ?", v)
	}
	if t, err := parseTimeParam(r, "from"); err != nil {
		return nil, err
	} else if t != nil {
		f.add("h.created_at >= ?", *t)
	}
	if t, err := parseTimeParam(r, "to"); err != nil {
		return nil, err
	} else if t != nil {
		f.add("h.created_at < ?", *t)
	}
	if q.Get("hold") == "1" {
		f.add("h.legal_hold_until > ?", h.now())
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		switch {
		case strings.HasPrefix(v, string(ids.User)+"_"):
			id, err := ids.Parse(ids.User, v)
			if err != nil {
				return nil, httpx.BadRequest("用户 ID 格式错误")
			}
			f.add("h.user_id = ?", id)
		case strings.HasPrefix(v, string(ids.APIKey)+"_"):
			id, err := ids.Parse(ids.APIKey, v)
			if err != nil {
				return nil, httpx.BadRequest("API Key 编号格式错误")
			}
			f.add("h.api_key_id = ?", id)
		case strings.HasPrefix(v, string(ids.ContentHit)+"_"):
			id, err := ids.Parse(ids.ContentHit, v)
			if err != nil {
				return nil, httpx.BadRequest("命中记录编号格式错误")
			}
			f.add("h.id = ?", id)
		case phoneRe.MatchString(v):
			f.add("h.user_id IN (SELECT id FROM users WHERE phone = ?)", v)
		default:
			f.add("h.request_id = ?", v)
		}
	}
	return f, nil
}

// GET /api/admin/content-hits
func (h *handler) list(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f, err := h.hitFilters(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM content_hits h`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	args := append(append([]any{}, f.args...), p.PageSize, p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+itemCols+` FROM content_hits h`+f.sql()+
		fmt.Sprintf(` ORDER BY h.created_at DESC, h.id DESC LIMIT $%d OFFSET $%d`, len(f.args)+1, len(f.args)+2), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	now := h.now()
	var items []HitItem
	for rows.Next() {
		it, _, err := scanItem(rows, now)
		if err != nil {
			return err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

var detailCols = itemCols + `, COALESCE(h.call_id, ''), h.api_key_id, k.name, k.status, COALESCE(k.platform_locked_at IS NOT NULL, false), h.project_id, (SELECT pj.name FROM projects pj WHERE pj.id = h.project_id), h.listing_id, l.short_code, h.seller_id,
	` + market.AdminSellerNameSQL("h.seller_id") + `, h.call_type, h.is_stream, h.provider, COALESCE(h.provider_request_id, ''), h.suggestion,
	host(h.client_ip), h.body_chars, h.body_truncated, h.body_purge_at, h.body_purged_at, h.hold_reason, ` + staffNameSQL("h.hold_by") + `,
	` + staffNameSQL("h.reviewed_by") + `, h.reviewed_at, COALESCE(h.note, ''), h.risk_event_id,
	(SELECT count(DISTINCT x.request_id) FROM content_hits x WHERE x.user_id = h.user_id AND x.created_at > $2)`

const detailFrom = ` FROM content_hits h LEFT JOIN api_keys k ON k.id = h.api_key_id LEFT JOIN listings l ON l.id = h.listing_id`

// loadDetail 读详情（不含正文）与该记录的查看申请；me 是当前员工（算 can_review / can_reveal）。
func (h *handler) loadDetail(ctx context.Context, q db.Querier, id, me int64) (*HitDetail, error) {
	var d HitDetail
	var keyID, projectID, listingID, sellerID, riskID *int64
	var keyName, projectName, shortCode, sellerLabel, clientIP, holdReason, holdBy, reviewedBy *string
	var keyStatus *int16
	var callType int16
	now := h.now()
	// 该用户近期命中：与重复命中升级同口径（content_safety_repeat_window_hours 窗口、按买家请求 ID 去重，截至现在）
	cs := h.cs(ctx)
	d.UserHitsWindowHours, d.RepeatMax = int(cs.RepeatWindow/time.Hour), cs.RepeatMax
	it, hold, err := scanItem(q.QueryRow(ctx, `SELECT `+detailCols+detailFrom+` WHERE h.id = $1`, id, now.Add(-cs.RepeatWindow)), now,
		&d.CallID, &keyID, &keyName, &keyStatus, &d.APIKeyPlatformLocked, &projectID, &projectName, &listingID, &shortCode, &sellerID, &sellerLabel, &callType, &d.IsStream,
		&d.Provider, &d.ProviderRequestID, &d.Suggestion, &clientIP, &d.BodyChars, &d.BodyTruncated, &d.BodyPurgeAt, &d.BodyPurgedAt,
		&holdReason, &holdBy, &reviewedBy, &d.ReviewedAt, &d.Note, &riskID, &d.UserHits24h)
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("命中记录不存在")
	}
	if err != nil {
		return nil, err
	}
	d.HitItem = it
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	ext := func(k ids.Kind, p *int64) string {
		if p == nil {
			return ""
		}
		return ids.Format(k, *p)
	}
	d.APIKeyID, d.APIKeyName, d.ProjectID, d.ListingID, d.ListingShortCode = ext(ids.APIKey, keyID), str(keyName), ext(ids.Project, projectID),
		ext(ids.Listing, listingID), str(shortCode)
	if keyStatus != nil {
		d.APIKeyStatus = enum.KeyStatus(*keyStatus).Code()
	}
	d.SellerID, d.SellerLabel, d.ClientIP, d.HoldReason, d.HoldBy, d.ReviewedBy = ext(ids.User, sellerID), str(sellerLabel), str(clientIP),
		str(holdReason), str(holdBy), str(reviewedBy)
	d.RiskEventID = ext(ids.RiskEvent, riskID)
	d.ProjectName = str(projectName)
	d.CallType = enum.CallType(callType).Code()
	d.LegalHoldUntil = hold
	if d.ViewRequests, err = h.viewRequests(ctx, q, `v.hit_id = $1`, []any{id}, me, 0, 0); err != nil {
		return nil, err
	}
	return &d, nil
}

// GET /api/admin/content-hits/{id}
func (h *handler) detail(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.ContentHit)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	d, err := h.loadDetail(r.Context(), h.d.DB, id, me)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

// ---- 查看正文的两人审批 ----

var viewCols = `v.id, v.hit_id, v.applicant, ` + staffNameSQL("v.applicant") + `, v.reason, v.status, v.reviewer, ` + staffNameSQL("v.reviewer") + `,
	COALESCE(v.review_note, ''), v.reviewed_at, v.expires_at, v.viewed_at, v.created_at, h.body_enc IS NOT NULL`

// viewRequests 读查看申请（新的在前）。limit 为 0 时不分页。
func (h *handler) viewRequests(ctx context.Context, q db.Querier, cond string, args []any, me int64, limit, offset int) ([]ViewRequest, error) {
	sql := `SELECT ` + viewCols + ` FROM content_hit_view_requests v JOIN content_hits h ON h.id = v.hit_id WHERE ` + cond +
		` ORDER BY v.created_at DESC, v.id DESC`
	if limit > 0 {
		sql += fmt.Sprintf(` LIMIT %d OFFSET %d`, limit, offset)
	}
	single := approval.SingleAdmin(ctx, q) // 单管理员模式下申请人也可以审批自己的申请（先读，免得与下面的游标抢连接）
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := h.now()
	out := []ViewRequest{}
	for rows.Next() {
		v, err := scanView(rows, me, single, now)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanView(row pgx.Row, me int64, singleAdmin bool, now time.Time) (ViewRequest, error) {
	var v ViewRequest
	var id, hitID, applicant int64
	var reviewer *int64
	var applicantName, reviewerName *string
	var status int16
	var bodyOK bool
	if err := row.Scan(&id, &hitID, &applicant, &applicantName, &v.Reason, &status, &reviewer, &reviewerName, &v.ReviewNote, &v.ReviewedAt,
		&v.ExpiresAt, &v.ViewedAt, &v.CreatedAt, &bodyOK); err != nil {
		return v, err
	}
	v.ID, v.HitID, v.ApplicantID, v.Status = ids.Format(ids.ContentHitView, id), ids.Format(ids.ContentHit, hitID), ids.Format(ids.Staff, applicant),
		codeOf(ViewStatusCodes, status)
	if applicantName != nil {
		v.Applicant = *applicantName
	}
	if reviewer != nil {
		v.ReviewerID = ids.Format(ids.Staff, *reviewer)
	}
	if reviewerName != nil {
		v.Reviewer = *reviewerName
	}
	v.CanReview = status == enum.ApprovalPending && (applicant != me || singleAdmin)
	v.CanReveal = applicant == me && status == enum.ApprovalApproved && v.ExpiresAt != nil && now.Before(*v.ExpiresAt) && v.ViewedAt == nil && bodyOK
	return v, nil
}

func (h *handler) loadView(ctx context.Context, q db.Querier, id, me int64) (ViewRequest, error) {
	vs, err := h.viewRequests(ctx, q, `v.id = $1`, []any{id}, me, 0, 0)
	if err != nil {
		return ViewRequest{}, err
	}
	if len(vs) == 0 {
		return ViewRequest{}, httpx.NotFound("查看申请不存在")
	}
	return vs[0], nil
}

// POST /api/admin/content-hits/{id}/view-requests：申请查看命中正文（必填理由）。单管理员模式下直接批准，可立即查看一次。
func (h *handler) createView(w http.ResponseWriter, r *http.Request) error {
	hitID, err := httpx.PathID(r, "id", ids.ContentHit)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b ViewRequestBody
	if err := httpx.ReadJSON(w, r, &b, 16<<10); err != nil {
		return err
	}
	reason, err := cleanText(b.Reason, "查看理由", 500)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out ViewRequest
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var bodyOK bool
		if err := tx.QueryRow(ctx, `SELECT body_enc IS NOT NULL FROM content_hits WHERE id = $1 FOR SHARE`, hitID).Scan(&bodyOK); db.IsNoRows(err) {
			return httpx.NotFound("命中记录不存在")
		} else if err != nil {
			return err
		}
		if !bodyOK {
			return httpx.Conflict("正文已清除（满 6 个月）或未留存，不能申请查看")
		}
		id := ids.New()
		now := h.now()
		_, err := tx.Exec(ctx, `INSERT INTO content_hit_view_requests (id, hit_id, applicant, reason, status, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, hitID, me, reason, enum.ApprovalPending, now)
		if db.IsUniqueViolation(err, "content_hit_view_requests_pending_uq") {
			return httpx.Conflict("你对这条记录已有待审批的查看申请")
		}
		if err != nil {
			return err
		}
		viewExt := ids.Format(ids.ContentHitView, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "content_hit.view_request", ObjectType: "content_hit_view_request",
			ObjectID: viewExt, After: map[string]any{"hit_id": ids.Format(ids.ContentHit, hitID), "reason": reason}}); err != nil {
			return err
		}
		// 单管理员模式下填写理由即批准（审批人记为申请人），有效期、只能看一次、审计照旧；关掉该模式时恢复两人审批
		if _, err := approval.Submit(ctx, tx, "content_hit.view_review", "content_hit_view_request", viewExt, func() error {
			expires := now.Add(h.cs(ctx).ViewTTL)
			if _, err := tx.Exec(ctx, `UPDATE content_hit_view_requests SET status = $2, reviewer = $3, reviewed_at = $4, expires_at = $5 WHERE id = $1`,
				id, enum.ApprovalApproved, me, now, expires); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "content_hit.view_review", ObjectType: "content_hit_view_request", ObjectID: viewExt,
				Before: map[string]any{"status": "pending"}, After: map[string]any{"status": codeOf(ViewStatusCodes, enum.ApprovalApproved),
					"hit_id": ids.Format(ids.ContentHit, hitID), "expires_at": expires, "single_admin": true, "one_step": true}})
		}); err != nil {
			return err
		}
		out, err = h.loadView(ctx, tx, id, me)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// GET /api/admin/content-hits/view-requests?status=pending|approved|rejected
func (h *handler) listViews(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	cond, args := `true`, []any{}
	if v := r.URL.Query().Get("status"); v != "" {
		st, ok := parseCode(ViewStatusCodes, v)
		if !ok {
			return httpx.BadParam("status 取 pending、approved 或 rejected")
		}
		cond, args = `v.status = $1`, []any{st}
	}
	// reviewable=1：审批人用（「查看申请」页签与它的计数），不含自己发起的（申请人不能自批）；单管理员模式下含自己发起的
	if r.URL.Query().Get("reviewable") == "1" && !approval.SingleAdmin(r.Context(), h.d.DB) {
		args = append(args, me)
		cond += ` AND v.applicant <> $` + strconv.Itoa(len(args))
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM content_hit_view_requests v WHERE `+cond, args...).Scan(&total); err != nil {
		return err
	}
	items, err := h.viewRequests(ctx, h.d.DB, cond, args, me, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

// POST /api/admin/content-hits/view-requests/{id}/review：审批人必须是另一位员工（否则 403）。
func (h *handler) reviewView(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.ContentHitView)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b ViewReviewBody
	if err := httpx.ReadJSON(w, r, &b, 16<<10); err != nil {
		return err
	}
	note := strings.TrimSpace(b.Note)
	if utf8.RuneCountInString(note) > 500 {
		return httpx.BadRequest("审批意见不超过 500 字")
	}
	var to int16
	switch b.Decision {
	case "approve":
		to = enum.ApprovalApproved
	case "reject":
		to = enum.ApprovalRejected
		if note == "" {
			return httpx.BadRequest("驳回须填写审批意见")
		}
	default:
		return httpx.BadRequest("decision 取 approve 或 reject")
	}
	ctx := r.Context()
	ttl := h.cs(ctx).ViewTTL
	var out ViewRequest
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var applicant, hitID int64
		var status int16
		var bodyOK bool
		if err := tx.QueryRow(ctx, `SELECT v.applicant, v.hit_id, v.status, h.body_enc IS NOT NULL FROM content_hit_view_requests v
			JOIN content_hits h ON h.id = v.hit_id WHERE v.id = $1 FOR UPDATE OF v`, id).Scan(&applicant, &hitID, &status, &bodyOK); db.IsNoRows(err) {
			return httpx.NotFound("查看申请不存在")
		} else if err != nil {
			return err
		}
		if status != enum.ApprovalPending {
			return httpx.Conflict("该申请已审批")
		}
		self := applicant == me
		if self {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "不能审批自己的查看申请，须由另一位运营批准"),
				"content_hit.view_review", "content_hit_view_request", ids.Format(ids.ContentHitView, id)); err != nil {
				return err
			}
		}
		if to == enum.ApprovalApproved && !bodyOK {
			return httpx.Conflict("正文已清除（满 6 个月），不能批准查看")
		}
		now := h.now()
		var expires any
		if to == enum.ApprovalApproved {
			expires = now.Add(ttl)
		}
		if _, err := tx.Exec(ctx, `UPDATE content_hit_view_requests SET status = $2, reviewer = $3, review_note = $4, reviewed_at = $5, expires_at = $6
			WHERE id = $1`, id, to, me, nullText(note), now, expires); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "content_hit.view_review", ObjectType: "content_hit_view_request",
			ObjectID: ids.Format(ids.ContentHitView, id), Before: map[string]any{"status": "pending"},
			After: map[string]any{"status": codeOf(ViewStatusCodes, to), "note": note, "hit_id": ids.Format(ids.ContentHit, hitID), "expires_at": expires,
				"single_admin": self}}); err != nil {
			return err
		}
		out, err = h.loadView(ctx, tx, id, me)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// POST /api/admin/content-hits/{id}/reveal：只有申请人本人、已批准、未过期、未看过、正文未清除时能看一次。
// 同一事务：锁申请 → 校验 → 解密（失败整笔回滚，不消耗这次查看）→ 写 viewed_at → 审计 kms.decrypt 与 content_hit.view（只记 ID 与用途）。
func (h *handler) reveal(w http.ResponseWriter, r *http.Request) error {
	hitID, err := httpx.PathID(r, "id", ids.ContentHit)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b RevealBody
	if err := httpx.ReadJSON(w, r, &b, 4<<10); err != nil {
		return err
	}
	vid, err := ids.Parse(ids.ContentHitView, strings.TrimSpace(b.ViewRequestID))
	if err != nil {
		return httpx.BadParam("view_request_id 格式不对")
	}
	ctx := r.Context()
	var out RevealResponse
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var applicant, vHit int64
		var status int16
		var expires, viewed *time.Time
		if err := tx.QueryRow(ctx, `SELECT applicant, hit_id, status, expires_at, viewed_at FROM content_hit_view_requests WHERE id = $1 FOR UPDATE`, vid).
			Scan(&applicant, &vHit, &status, &expires, &viewed); db.IsNoRows(err) || (err == nil && vHit != hitID) {
			return httpx.NotFound("查看申请不存在")
		} else if err != nil {
			return err
		}
		now := h.now()
		switch {
		case applicant != me:
			return httpx.E(httpx.CodeForbidden, "只有申请人本人可以查看")
		case status == enum.ApprovalPending:
			return httpx.Conflict("查看申请还没有批准")
		case status != enum.ApprovalApproved:
			return httpx.Conflict("查看申请已被驳回")
		case viewed != nil:
			return httpx.Conflict("这张申请已经查看过一次；如需再看请重新申请")
		case expires == nil || !now.Before(*expires):
			return httpx.Conflict("批准已过期，请重新申请")
		}
		var enc []byte
		var truncated bool
		if err := tx.QueryRow(ctx, `SELECT body_enc, body_truncated FROM content_hits WHERE id = $1 FOR UPDATE`, hitID).Scan(&enc, &truncated); err != nil {
			return err
		}
		if len(enc) == 0 {
			return httpx.Conflict("正文已清除（满 6 个月）或未留存，无法查看")
		}
		body, err := OpenBody(ctx, h.d.Opener, hitID, enc)
		if errors.Is(err, ErrBodyPurged) {
			return httpx.Conflict("正文已清除（满 6 个月）或未留存，无法查看")
		}
		if err != nil {
			return err // 解密失败只返回 500，原因进日志（不含明文）
		}
		if _, err := tx.Exec(ctx, `UPDATE content_hit_view_requests SET viewed_at = $2 WHERE id = $1`, vid, now); err != nil {
			return err
		}
		hitExt, viewExt := ids.Format(ids.ContentHit, hitID), ids.Format(ids.ContentHitView, vid)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "kms.decrypt", ObjectType: "content_hit", ObjectID: hitExt,
			After: map[string]any{"purpose": "content_hit", "view_request_id": viewExt}}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "content_hit.view", ObjectType: "content_hit_view_request", ObjectID: viewExt,
			After: map[string]any{"hit_id": hitExt, "viewed_at": now}}); err != nil {
			return err
		}
		out = RevealResponse{Input: body.Input, Output: body.Output, BodyTruncated: truncated, ViewedAt: now}
		return nil
	})
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	httpx.OK(w, out)
	return nil
}

// ---- 复核结论与快捷处置 ----

// POST /api/admin/content-hits/{id}/review：待复核 → 确认违规 / 误判（必填备注）；确认违规时可同一事务停用该 Key、冻结用户。
func (h *handler) review(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.ContentHit)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b ReviewBody
	if err := httpx.ReadJSON(w, r, &b, 16<<10); err != nil {
		return err
	}
	note, err := cleanText(b.Note, "复核备注", 500)
	if err != nil {
		return err
	}
	to, ok := parseCode(StatusCodes, b.Status)
	if !ok || to == StatusPending {
		return httpx.BadParam("status 取 confirmed 或 false_positive")
	}
	ops := []string{}
	for _, op := range b.Ops {
		if op != OpDisableKey && op != OpDisableUser {
			return httpx.BadRequest("ops 只能是 disable_key、disable_user")
		}
		if !slices.Contains(ops, op) {
			ops = append(ops, op)
		}
	}
	if len(ops) > 0 && to != StatusConfirmed {
		return httpx.BadRequest("只有确认违规时才能做快捷处置")
	}
	ctx := r.Context()
	var out *HitDetail
	var pausedListings int
	var disabledUser int64
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		pausedListings, disabledUser = 0, 0
		var cur int16
		var uid int64
		var keyID *int64
		if err := tx.QueryRow(ctx, `SELECT status, user_id, api_key_id FROM content_hits WHERE id = $1 FOR UPDATE`, id).Scan(&cur, &uid, &keyID); db.IsNoRows(err) {
			return httpx.NotFound("命中记录不存在")
		} else if err != nil {
			return err
		}
		if cur != StatusPending {
			return httpx.Conflict("这条命中记录已复核")
		}
		hitExt := ids.Format(ids.ContentHit, id)
		// 给买家的原因只写记录号，不写复核备注与命中内容
		reason := "内容安全复核确认违规（命中记录 " + hitExt + "）"
		now := h.now()
		res := map[string]any{}
		for _, op := range ops {
			switch op {
			case OpDisableKey:
				if keyID == nil {
					return httpx.BadRequest("这条命中记录没有关联 Key，不能停用 Key")
				}
				kuid, name, prefix, tail, changed, err := apikey.PlatformLock(ctx, tx, *keyID, reason)
				if err != nil {
					return err
				}
				res[OpDisableKey] = map[string]any{"key_id": ids.Format(ids.APIKey, *keyID), "changed": changed}
				if changed {
					if _, err := notify.Send(ctx, tx, notify.Message{UserID: kuid, Kind: notify.KindContentSafety, Title: "API Key 已因内容安全违规被停用",
						Body: fmt.Sprintf("您的 API Key「%s」（%s…%s）有请求经平台内容安全人工复核确认违规（命中记录 %s），该 API Key 已被平台停用，不可自行重新启用。"+
							"命中内容不在消息里展示；如有异议，请通过「联系平台」说明情况，平台将再次人工复核。", name, prefix, tail, hitExt),
						Target: "/buy/keys", DedupeKey: "cs_review:" + hitExt + ":key"}); err != nil {
						return err
					}
				}
			case OpDisableUser:
				from, err := account.SetStatus(ctx, tx, uid, enum.UserDisabled, reason+"。如有异议，请通过「联系平台」说明情况，平台将再次人工复核", now)
				if err != nil {
					return err
				}
				changed := from != enum.UserDisabled
				n := 0
				if changed {
					if n, err = asset.PauseSellerListings(ctx, tx, uid, enum.PauseAccountDisabled); err != nil {
						return err
					}
					disabledUser, pausedListings = uid, n
				}
				res[OpDisableUser] = map[string]any{"user_id": ids.Format(ids.User, uid), "changed": changed, "listings_paused": n}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE content_hits SET status = $2, reviewed_by = $3, reviewed_at = $4, note = $5 WHERE id = $1`,
			id, to, me, now, note); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "content_hit.review", ObjectType: "content_hit", ObjectID: hitExt,
			Before: map[string]any{"status": "pending"}, After: map[string]any{"status": b.Status, "note": note, "ops": ops, "op_result": res}}); err != nil {
			return err
		}
		out, err = h.loadDetail(ctx, tx, id, me)
		return err
	})
	if err != nil {
		return err
	}
	if disabledUser != 0 {
		h.afterUserDisabled(ctx, disabledUser, pausedListings)
	}
	httpx.OK(w, out)
	return nil
}

// afterUserDisabled 在冻结用户的事务提交后注销其全部会话、重算被暂停挂牌的行情（与 admin 禁用账号同一做法）；失败只记日志。
func (h *handler) afterUserDisabled(ctx context.Context, uid int64, paused int) {
	if h.d.Sessions != nil {
		if err := account.DestroySessions(ctx, h.d, uid); err != nil && h.d.Log != nil {
			h.d.Log.Error("contentsafety: destroy user sessions failed", "user", ids.Format(ids.User, uid), "err", err)
		}
	}
	if paused <= 0 {
		return
	}
	rows, err := h.d.DB.Query(ctx, `SELECT DISTINCT model_code FROM listings WHERE seller_id = $1`, uid)
	if err != nil {
		return
	}
	codes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err == nil && len(codes) > 0 {
		listingsync.RefreshMarket(ctx, h.d, codes...)
	}
}

// ---- 法律保全 ----

// POST /api/admin/content-hits/{id}/hold：设置（until 晚于现在 + 原因）或解除（release=true + 原因）。保全期间正文与元数据都不清除。
func (h *handler) hold(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.ContentHit)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b HoldBody
	if err := httpx.ReadJSON(w, r, &b, 16<<10); err != nil {
		return err
	}
	reason, err := cleanText(b.Reason, "保全原因", 500)
	if err != nil {
		return err
	}
	now := h.now()
	if !b.Release && (b.Until == nil || !b.Until.After(now)) {
		return httpx.BadRequest("保全截止时间必须晚于现在")
	}
	ctx := r.Context()
	var out *HitDetail
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var cur *time.Time
		var curReason *string
		if err := tx.QueryRow(ctx, `SELECT legal_hold_until, hold_reason FROM content_hits WHERE id = $1 FOR UPDATE`, id).Scan(&cur, &curReason); db.IsNoRows(err) {
			return httpx.NotFound("命中记录不存在")
		} else if err != nil {
			return err
		}
		hitExt := ids.Format(ids.ContentHit, id)
		if b.Release {
			if cur == nil {
				return httpx.Conflict("这条记录不在法律保全中")
			}
			if _, err := tx.Exec(ctx, `UPDATE content_hits SET legal_hold_until = NULL, hold_reason = NULL, hold_by = NULL WHERE id = $1`, id); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "content_hit.release", ObjectType: "content_hit", ObjectID: hitExt,
				Before: map[string]any{"legal_hold_until": cur, "hold_reason": curReason}, After: map[string]any{"reason": reason}}); err != nil {
				return err
			}
		} else {
			until := b.Until.UTC()
			if _, err := tx.Exec(ctx, `UPDATE content_hits SET legal_hold_until = $2, hold_reason = $3, hold_by = $4 WHERE id = $1`,
				id, until, reason, me); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "content_hit.hold", ObjectType: "content_hit", ObjectID: hitExt,
				Before: map[string]any{"legal_hold_until": cur}, After: map[string]any{"legal_hold_until": until, "hold_reason": reason}}); err != nil {
				return err
			}
		}
		var err error
		out, err = h.loadDetail(ctx, tx, id, me)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// POST /api/admin/content-hits/{id}/unlock-key：解除这条记录关联 Key 的平台停用（买家经「联系平台」申请人工复核后，运营操作）。
// 只去掉锁，Key 仍是停用状态，由买家自己决定是否重新启用；站内信告知买家。没加锁的 409。
func (h *handler) unlockKey(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.ContentHit)
	if err != nil {
		return err
	}
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b UnlockKeyBody
	if err := httpx.ReadJSON(w, r, &b, 16<<10); err != nil {
		return err
	}
	note, err := cleanText(b.Note, "复核说明", 500)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out *HitDetail
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var keyID *int64
		if err := tx.QueryRow(ctx, `SELECT api_key_id FROM content_hits WHERE id = $1`, id).Scan(&keyID); db.IsNoRows(err) {
			return httpx.NotFound("命中记录不存在")
		} else if err != nil {
			return err
		}
		if keyID == nil {
			return httpx.BadRequest("这条命中记录没有关联 Key")
		}
		uid, changed, err := apikey.PlatformUnlock(ctx, tx, *keyID, note)
		if err != nil {
			return err
		}
		if !changed {
			return httpx.Conflict("该 API Key 未被平台停用")
		}
		keyExt := ids.Format(ids.APIKey, *keyID)
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindContentSafety, Title: "API Key 的平台停用已解除",
			Body:   "经人工复核，平台已解除对您的 API Key（" + keyExt + "）的停用限制。该 API Key 当前仍为停用状态，如需使用可在「API Key」页面重新启用。",
			Target: "/buy/keys", DedupeKey: "cs_unlock:" + keyExt + ":" + ids.Format(ids.ContentHit, id)}); err != nil {
			return err
		}
		out, err = h.loadDetail(ctx, tx, id, me)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
