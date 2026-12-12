package kyc

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 管理端「实名审核」。证件号只显示脱敏值（api 进程没有 id_no 用途的解密权限）。

type adminUserDTO struct {
	ID           string    `json:"id"`
	PhoneMasked  string    `json:"phone_masked"`
	RegisteredAt time.Time `json:"registered_at"`
}

type adminItemDTO struct {
	ID              string              `json:"id"` // 申请单号
	User            adminUserDTO        `json:"user"`
	UserID          string              `json:"user_id"`
	Kind            enum.IdentityKind   `json:"kind"`
	RealName        string              `json:"real_name"` // 列表里个人姓名脱敏（张*），详情给全名
	IDNoMasked      string              `json:"id_no_masked"`
	ValidUntil      *string             `json:"valid_until"`
	LegalPersonName *string             `json:"legal_person_name"`
	OperatorName    *string             `json:"operator_name"`
	OperatorPhone   *string             `json:"operator_phone"`
	OperatorEmail   *string             `json:"operator_email"`
	Status          enum.KYCStatus      `json:"status"`
	Provider        *string             `json:"provider"`
	ProviderResult  enum.ProviderResult `json:"provider_result"`
	ManualReason    *string             `json:"manual_reason"`
	AutoApproved    bool                `json:"auto_approved"`
	ExpireReason    *string             `json:"expire_reason"`
	Materials       []materialDTO       `json:"materials"`
	RelatedHits     []RelatedHit        `json:"related_hits"`
	SupplementNote  *string             `json:"supplement_note"`
	SubmittedAt     time.Time           `json:"submitted_at"`
	SupplementedAt  *time.Time          `json:"supplemented_at"`
	WaitingSeconds  int64               `json:"waiting_seconds"` // 待审核的已等待时长（从提交或补交起算）
	Overdue         bool                `json:"overdue"`         // 待审核超过 24 小时（标红）
	DecidedAt       *time.Time          `json:"decided_at"`
	Opinion         *string             `json:"opinion"`
	ReviewerID      *string             `json:"reviewer_id"`
	// VerifyDetail 是自动核验的逐项比对、经办人是否法定代表人本人与转人工原因（没调过渠道的老记录为 null）
	VerifyDetail json.RawMessage `json:"verify_detail" ts:"KycVerifyDetail | null"`
	// Audit 是事后抽查：没被抽中为 null
	Audit *auditBrief `json:"audit"`
}

type auditBrief struct {
	Reason string     `json:"reason"`
	DueAt  time.Time  `json:"due_at"`
	Result *string    `json:"result"`
	At     *time.Time `json:"handled_at"`
}

type timelineDTO struct {
	Action     string          `json:"action"`
	FromStatus *enum.KYCStatus `json:"from_status"`
	ToStatus   enum.KYCStatus  `json:"to_status"`
	ActorType  enum.ActorType  `json:"actor_type"`
	ActorID    *string         `json:"actor_id"`
	Opinion    *string         `json:"opinion"`
	At         time.Time       `json:"at"`
}

type userSummaryDTO struct {
	RegisteredDays      int64             `json:"registered_days"`
	TotalConsumedMicros money.Micros      `json:"total_consumed_micros"` // 已有买入消费
	SellStatus          enum.SellerStatus `json:"sell_status"`
	CanSell             bool              `json:"can_sell"`
	ListedCount         int64             `json:"listed_count"`
	AgreementSigned     bool              `json:"agreement_signed"`
}

type adminDetailDTO struct {
	adminItemDTO
	UserSummary      userSummaryDTO    `json:"user_summary"`
	ReferenceSignals []ReferenceSignal `json:"reference_signals"` // 设备、IP 只供参考
	Timeline         []timelineDTO     `json:"timeline"`
	History          []recordBrief     `json:"history"` // 该用户的其他实名记录
}

type recordBrief struct {
	ID          string            `json:"id"`
	Kind        enum.IdentityKind `json:"kind"`
	Status      enum.KYCStatus    `json:"status"`
	SubmittedAt time.Time         `json:"submitted_at"`
	DecidedAt   *time.Time        `json:"decided_at"`
}

func (h *handlers) adminItem(ctx context.Context, q db.Querier, r record, phone string, registered time.Time, full bool) (adminItemDTO, error) {
	mats, err := materialsOf(ctx, q, r.Materials, true)
	if err != nil {
		return adminItemDTO{}, err
	}
	hits, err := relatedHits(ctx, q, r.UserID, r.IDNoHash, r.LegalPersonHash)
	if err != nil {
		return adminItemDTO{}, err
	}
	name := r.RealName
	if !full && r.Kind == enum.IdentityIndividual {
		name = MaskName(name)
	}
	it := adminItemDTO{
		ID: ids.Format(ids.IdentityVerify, r.ID), UserID: ids.Format(ids.User, r.UserID),
		User: adminUserDTO{ID: ids.Format(ids.User, r.UserID), PhoneMasked: auth.MaskPhone(phone), RegisteredAt: registered},
		Kind: enum.IdentityKind(r.Kind), RealName: name, IDNoMasked: MaskIDTail(r.IDNoTail), ValidUntil: dateStr(r.ValidUntil),
		LegalPersonName: r.LegalPersonName, OperatorName: r.OperatorName, OperatorPhone: maskPhonePtr(r.OperatorPhone),
		OperatorEmail: r.OperatorEmail, Status: enum.KYCStatus(r.Status), Provider: r.Provider,
		ProviderResult: enum.ProviderResult(r.ProviderResult), ManualReason: r.ManualReason, AutoApproved: r.AutoApproved,
		ExpireReason: r.ExpireReason, Materials: mats, RelatedHits: hits, SupplementNote: r.SupplementNote,
		SubmittedAt: r.SubmittedAt, SupplementedAt: r.SupplementedAt, DecidedAt: r.DecidedAt, Opinion: r.Opinion,
	}
	if r.ReviewerID != nil {
		s := ids.Format(ids.Staff, *r.ReviewerID)
		it.ReviewerID = &s
	}
	var detail []byte
	var ar, ares *int16
	var adue, aat *time.Time
	if err := q.QueryRow(ctx, `SELECT iv.provider_detail, a.reason, a.due_at, a.result, a.handled_at FROM identity_verifications iv
		LEFT JOIN kyc_audits a ON a.verification_id = iv.id WHERE iv.id = $1`, r.ID).Scan(&detail, &ar, &adue, &ares, &aat); err != nil {
		return adminItemDTO{}, err
	}
	if len(detail) > 0 {
		it.VerifyDetail = detail
	}
	if ar != nil && adue != nil {
		it.Audit = &auditBrief{Reason: auditReasonCode(*ar), DueAt: *adue, At: aat}
		if ares != nil {
			s := auditResultCode(*ares)
			it.Audit.Result = &s
		}
	}
	if r.Status == enum.KYCPending {
		since := r.SubmittedAt
		if r.SupplementedAt != nil {
			since = *r.SupplementedAt
		}
		it.WaitingSeconds = int64(h.now().Sub(since) / time.Second)
		it.Overdue = it.WaitingSeconds > 24*3600
	}
	return it, nil
}

type adminList struct {
	httpx.List[adminItemDTO]
	Counts map[string]int64 `json:"counts"` // 各状态的条数（页签角标）
	// ReasonCounts 是待审核按转人工原因的条数（人工队列按原因分组）
	ReasonCounts map[string]int64 `json:"reason_counts"`
}

// GET /api/admin/kyc?status=pending&kind=&reason=&keyword=&submitted_from=&submitted_to=&page=
// status 缺省为 pending；keyword 匹配名称或证件号后四位；reason 按转人工原因筛。
func (h *handlers) adminList(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	status := enum.KYCPending
	if s := q.Get("status"); s != "" {
		if status, err = enum.ParseKYCStatus(s); err != nil {
			return httpx.BadParam("status 取 pending、need_more、approved、rejected、expired")
		}
	}
	var kind *int16
	if s := q.Get("kind"); s != "" {
		k, err := enum.ParseIdentityKind(s)
		if err != nil {
			return httpx.BadRequest("kind 取 individual 或 enterprise")
		}
		kind = &k
	}
	var from, to *time.Time
	for name, dst := range map[string]**time.Time{"submitted_from": &from, "submitted_to": &to} {
		if s := q.Get(name); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return httpx.BadRequest(name + " 用 RFC3339 时间")
			}
			*dst = &t
		}
	}
	kw := strings.TrimSpace(q.Get("keyword"))
	var kwArg *string
	if kw != "" {
		kwArg = &kw
	}
	var reasonArg *string
	if s := strings.TrimSpace(q.Get("reason")); s != "" {
		if !manualReasons[s] {
			return httpx.BadRequest("reason 不是已知的转人工原因")
		}
		reasonArg = &s
	}
	ctx := r.Context()
	const where = `iv.status = $1 AND ($2::smallint IS NULL OR iv.kind = $2) AND ($3::timestamptz IS NULL OR iv.submitted_at >= $3)
		AND ($4::timestamptz IS NULL OR iv.submitted_at < $4)
		AND ($5::text IS NULL OR iv.real_name ILIKE '%' || $5 || '%' OR iv.id_no_tail = $5)
		AND ($8::text IS NULL OR iv.manual_reason = $8)
		AND (iv.face_state IS DISTINCT FROM 1)` // 刷脸中的（用户还在支付宝里做）不进管理端列表
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM identity_verifications iv WHERE `+strings.ReplaceAll(where, "$8", "$6"), status, kind, from, to, kwArg, reasonArg).Scan(&total); err != nil {
		return err
	}
	order := `iv.submitted_at DESC, iv.id DESC`
	if status == enum.KYCPending {
		order = `COALESCE(iv.supplemented_at, iv.submitted_at) ASC, iv.id ASC` // 待审核：等得最久的在前
	}
	cols := prefixed(recordCols, "iv")
	rows, err := h.d.DB.Query(ctx, `SELECT `+cols+`, u.phone, u.created_at FROM identity_verifications iv JOIN users u ON u.id = iv.user_id
		WHERE `+where+` ORDER BY `+order+` LIMIT $6 OFFSET $7`, status, kind, from, to, kwArg, pg.PageSize, pg.Offset(), reasonArg)
	if err != nil {
		return err
	}
	type row struct {
		rec   record
		phone string
		reg   time.Time
	}
	var list []row
	for rows.Next() {
		var x row
		var phone string
		var reg time.Time
		rec, err := scanRecord(scanWithExtra{rows, []any{&phone, &reg}})
		if err != nil {
			rows.Close()
			return err
		}
		x.rec, x.phone, x.reg = rec, phone, reg
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	items := make([]adminItemDTO, 0, len(list))
	for _, x := range list {
		it, err := h.adminItem(ctx, h.d.DB, x.rec, x.phone, x.reg, false)
		if err != nil {
			return err
		}
		items = append(items, it)
	}
	counts := map[string]int64{}
	for _, c := range enum.KYCStatusCodes() {
		counts[c] = 0
	}
	crows, err := h.d.DB.Query(ctx, `SELECT status, count(*) FROM identity_verifications WHERE face_state IS DISTINCT FROM 1 GROUP BY status`)
	if err != nil {
		return err
	}
	defer crows.Close()
	for crows.Next() {
		var s int16
		var n int64
		if err := crows.Scan(&s, &n); err != nil {
			return err
		}
		counts[enum.KYCStatus(s).Code()] = n
	}
	if err := crows.Err(); err != nil {
		return err
	}
	crows.Close()
	out := adminList{List: httpx.NewList(items, total, pg), Counts: counts, ReasonCounts: map[string]int64{}}
	rrows, err := h.d.DB.Query(ctx, `SELECT COALESCE(manual_reason, ''), count(*) FROM identity_verifications WHERE status = $1 AND face_state IS DISTINCT FROM 1 GROUP BY 1`, enum.KYCPending)
	if err != nil {
		return err
	}
	defer rrows.Close()
	for rrows.Next() {
		var k string
		var n int64
		if err := rrows.Scan(&k, &n); err != nil {
			return err
		}
		if k != "" {
			out.ReasonCounts[k] = n
		}
	}
	if err := rrows.Err(); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// manualReasons 是全部转人工原因（列表筛选用）。
var manualReasons = map[string]bool{ManualEnterprise: true, ManualNotCalled: true, ManualFailed: true, ManualRelatedHit: true,
	ManualAutoPassOff: true, ManualUnavailable: true, ManualOperatorNotLegal: true, ManualDuplicate: true}

// scanWithExtra 让 scanRecord 在记录列之后再读几列。
type scanWithExtra struct {
	s     scanner
	extra []any
}

func (x scanWithExtra) Scan(dest ...any) error { return x.s.Scan(append(dest, x.extra...)...) }

// GET /api/admin/kyc/{id}：审核抽屉（底座未登记 需要时间线、用户概况、关联检查与参考信号）。
func (h *handlers) adminDetail(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.IdentityVerify)
	if err != nil {
		return err
	}
	d, err := h.detail(r.Context(), h.d.DB, id)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

func (h *handlers) detail(ctx context.Context, q db.Querier, id int64) (adminDetailDTO, error) {
	rec, err := getRecord(ctx, q, id, false)
	if db.IsNoRows(err) {
		return adminDetailDTO{}, httpx.NotFound("实名记录不存在")
	}
	if err != nil {
		return adminDetailDTO{}, err
	}
	var phone string
	var reg time.Time
	var canSell bool
	if err := q.QueryRow(ctx, `SELECT phone, created_at, can_sell FROM users WHERE id = $1`, rec.UserID).Scan(&phone, &reg, &canSell); err != nil {
		return adminDetailDTO{}, err
	}
	it, err := h.adminItem(ctx, q, rec, phone, reg, true)
	if err != nil {
		return adminDetailDTO{}, err
	}
	out := adminDetailDTO{adminItemDTO: it, Timeline: []timelineDTO{}, History: []recordBrief{}}
	out.UserSummary.CanSell = canSell
	out.UserSummary.RegisteredDays = int64(h.now().Sub(reg).Hours() / 24)
	var consumed *int64
	var sp *int16
	if err := q.QueryRow(ctx, `SELECT (SELECT total_consumed FROM wallets WHERE user_id = $1),
		(SELECT status FROM seller_profiles WHERE user_id = $1),
		(SELECT count(*) FROM listings WHERE seller_id = $1 AND status = $2)`, rec.UserID, enum.ListingListed).
		Scan(&consumed, &sp, &out.UserSummary.ListedCount); err != nil {
		return out, err
	}
	if consumed != nil {
		out.UserSummary.TotalConsumedMicros = money.Micros(*consumed)
	}
	if sp != nil {
		out.UserSummary.SellStatus = enum.SellerStatus(*sp)
	}
	if out.UserSummary.AgreementSigned, err = sellerSignedAny(ctx, q, rec.UserID); err != nil {
		return out, err
	}
	if out.ReferenceSignals, err = referenceSignals(ctx, q, rec.UserID); err != nil {
		return out, err
	}
	rows, err := q.Query(ctx, `SELECT action, from_status, to_status, actor_type, actor_id, opinion, created_at
		FROM identity_verification_events WHERE verification_id = $1 ORDER BY created_at, id`, id)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var t timelineDTO
		var from *int16
		var to, at int16
		var actor *int64
		if err := rows.Scan(&t.Action, &from, &to, &at, &actor, &t.Opinion, &t.At); err != nil {
			rows.Close()
			return out, err
		}
		if from != nil {
			f := enum.KYCStatus(*from)
			t.FromStatus = &f
		}
		t.ToStatus, t.ActorType = enum.KYCStatus(to), enum.ActorType(at)
		if actor != nil {
			kind := ids.User
			if at == enum.ActorStaff {
				kind = ids.Staff
			}
			s := ids.Format(kind, *actor)
			t.ActorID = &s
		}
		out.Timeline = append(out.Timeline, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	hrows, err := q.Query(ctx, `SELECT id, kind, status, submitted_at, decided_at FROM identity_verifications
		WHERE user_id = $1 AND id <> $2 ORDER BY submitted_at DESC LIMIT 20`, rec.UserID, id)
	if err != nil {
		return out, err
	}
	defer hrows.Close()
	for hrows.Next() {
		var b recordBrief
		var rid int64
		var k, s int16
		if err := hrows.Scan(&rid, &k, &s, &b.SubmittedAt, &b.DecidedAt); err != nil {
			return out, err
		}
		b.ID, b.Kind, b.Status = ids.Format(ids.IdentityVerify, rid), enum.IdentityKind(k), enum.KYCStatus(s)
		out.History = append(out.History, b)
	}
	return out, hrows.Err()
}

type decideReq struct {
	Opinion string `json:"opinion"`
}

func (h *handlers) adminApprove(w http.ResponseWriter, r *http.Request) error {
	return h.decide(w, r, "approve")
}
func (h *handlers) adminReject(w http.ResponseWriter, r *http.Request) error {
	return h.decide(w, r, "reject")
}
func (h *handlers) adminRequestInfo(w http.ResponseWriter, r *http.Request) error {
	return h.decide(w, r, "request_info")
}

// approveDefaultOpinion 是人工通过且没填意见时记下的意见。
const approveDefaultOpinion = "通过"

// decide 执行运营审核：只对 PENDING 记录；驳回、要求补充意见必填（「必填意见」，要求补充时为补充说明），
// 通过意见选填；写时间线、审计、站内信。
func (h *handlers) decide(w http.ResponseWriter, r *http.Request, action string) error {
	staff := auth.StaffSession(r.Context())
	if staff == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	id, err := httpx.PathID(r, "id", ids.IdentityVerify)
	if err != nil {
		return err
	}
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	req.Opinion = strings.TrimSpace(req.Opinion)
	// 通过的理由就是「资料齐全」，意见选填，空时记「通过」（记录、时间线、审计一致）；驳回、要求补充仍必填
	if req.Opinion == "" && action == "approve" {
		req.Opinion = approveDefaultOpinion
	}
	if req.Opinion == "" {
		return httpx.BadRequest("审核意见必填")
	}
	if utf8.RuneCountInString(req.Opinion) > 500 {
		return httpx.BadRequest("审核意见最多 500 字")
	}
	ctx := r.Context()
	now := h.now()
	var uid int64
	if err := h.d.DB.QueryRow(ctx, `SELECT user_id FROM identity_verifications WHERE id = $1`, id).Scan(&uid); db.IsNoRows(err) {
		return httpx.NotFound("实名记录不存在")
	} else if err != nil {
		return err
	}
	ext := ids.Format(ids.IdentityVerify, id)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, uid); err != nil {
			return err
		}
		rec, err := getRecord(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if rec.Status != enum.KYCPending {
			return httpx.Conflict("该实名申请当前状态为 " + enum.KYCStatus(rec.Status).Code() + "，不能审核")
		}
		var to int16
		switch action {
		case "approve":
			to = enum.KYCApproved
			if dup, err := otherApprovedSameSubject(ctx, tx, rec.UserID, rec.Kind, rec.IDNoHash); err != nil {
				return err
			} else if dup {
				return httpx.Conflict("该主体已在其他账号完成实名，不能通过")
			}
			// 人工通过只点一次，不再进事后抽查
			if err := markApproved(ctx, tx, rec, staff.SubjectID, req.Opinion, false, now); err != nil {
				return err
			}
		case "reject":
			to = enum.KYCRejected
			if _, err := tx.Exec(ctx, `UPDATE identity_verifications SET status = $2, reviewer_id = $3, opinion = $4, decided_at = $5,
				updated_at = $5 WHERE id = $1`, id, to, staff.SubjectID, req.Opinion, now); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: rec.UserID, Kind: notify.KindKYCRejected, Title: "实名认证未通过",
				Body: "驳回意见：" + req.Opinion + "。修改后可重新提交。", Target: "/account?tab=kyc"}); err != nil {
				return err
			}
		case "request_info":
			to = enum.KYCNeedMore
			if _, err := tx.Exec(ctx, `UPDATE identity_verifications SET status = $2, reviewer_id = $3, opinion = $4, updated_at = $5
				WHERE id = $1`, id, to, staff.SubjectID, req.Opinion, now); err != nil {
				return err
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: rec.UserID, Kind: notify.KindKYCNeedMore, Title: "实名认证需要补充资料",
				Body: "补充说明：" + req.Opinion, Target: "/account?tab=kyc"}); err != nil {
				return err
			}
		}
		if err := event(ctx, tx, id, action, ptr16(enum.KYCPending), to, enum.ActorStaff, staff.SubjectID, req.Opinion, now); err != nil {
			return err
		}
		if _, err := syncSeller(ctx, tx, rec.UserID, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "kyc." + action, ObjectType: "identity_verification", ObjectID: ext,
			Before: map[string]any{"status": enum.KYCStatus(rec.Status).Code()},
			After:  map[string]any{"status": enum.KYCStatus(to).Code(), "opinion": req.Opinion, "user_id": ids.Format(ids.User, rec.UserID)}})
	})
	if err != nil {
		if db.IsUniqueViolation(err, "identity_verifications_approved_uq") {
			return httpx.Conflict("该主体已在其他账号完成实名，不能通过")
		}
		return err
	}
	d, err := h.detail(ctx, h.d.DB, id)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

// prefixed 给逗号分隔的列名加表别名前缀。
func prefixed(cols, alias string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}
