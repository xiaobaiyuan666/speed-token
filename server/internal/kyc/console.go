package kyc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/signing"
)

// MaxMaterials 是一条实名记录最多引用的材料数。
const MaxMaterials = 10

type materialDTO struct {
	Key         string  `json:"key"`
	Name        string  `json:"name"`
	ContentType string  `json:"content_type"`
	PreviewURL  *string `json:"preview_url"`
}

// recordDTO 是用户看到的实名记录（证件号只给后四位与脱敏值）。
type recordDTO struct {
	ID              string              `json:"id"`
	Kind            enum.IdentityKind   `json:"kind"`
	RealName        string              `json:"real_name"`
	IDNoTail        string              `json:"id_no_tail"`
	IDNoMasked      string              `json:"id_no_masked"`
	ValidUntil      *string             `json:"valid_until"`
	LegalPersonName *string             `json:"legal_person_name"`
	OperatorName    *string             `json:"operator_name"`
	OperatorPhone   *string             `json:"operator_phone"`
	OperatorEmail   *string             `json:"operator_email"`
	Materials       []materialDTO       `json:"materials"`
	Status          enum.KYCStatus      `json:"status"`
	ProviderResult  enum.ProviderResult `json:"provider_result"`
	AutoApproved    bool                `json:"auto_approved"`
	Opinion         *string             `json:"opinion"`
	ExpireReason    *string             `json:"expire_reason"`
	SupplementNote  *string             `json:"supplement_note"`
	SubmittedAt     time.Time           `json:"submitted_at"`
	SupplementedAt  *time.Time          `json:"supplemented_at"`
	DecidedAt       *time.Time          `json:"decided_at"`
	// Face 是支付宝刷脸信息（没走刷脸为 null）；FaceURL 只在提交成功、刷脸刚发起时给（之后查 GET /kyc/face）
	Face    *faceDTO `json:"face"`
	FaceURL string   `json:"face_url,omitempty"`
}

func dateStr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(time.DateOnly)
	return &s
}

func materialsOf(ctx context.Context, q db.Querier, keys []string, admin bool) ([]materialDTO, error) {
	m, err := file.ByKeys(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	out := make([]materialDTO, 0, len(keys))
	for _, k := range keys {
		d := materialDTO{Key: k}
		if f, ok := m[k]; ok {
			u := file.ConsoleURL(f.ID)
			if admin {
				u = file.AdminURL(f.ID)
			}
			d.Name, d.ContentType, d.PreviewURL = f.Name, f.Mime, &u
		}
		out = append(out, d)
	}
	return out, nil
}

func toRecordDTO(ctx context.Context, q db.Querier, r record) (recordDTO, error) {
	mats, err := materialsOf(ctx, q, r.Materials, false)
	if err != nil {
		return recordDTO{}, err
	}
	return recordDTO{
		ID: ids.Format(ids.IdentityVerify, r.ID), Kind: enum.IdentityKind(r.Kind), RealName: r.RealName, IDNoTail: r.IDNoTail,
		IDNoMasked: MaskIDTail(r.IDNoTail), ValidUntil: dateStr(r.ValidUntil), LegalPersonName: r.LegalPersonName,
		OperatorName: r.OperatorName, OperatorPhone: maskPhonePtr(r.OperatorPhone), OperatorEmail: r.OperatorEmail,
		Materials: mats, Status: enum.KYCStatus(r.Status), ProviderResult: enum.ProviderResult(r.ProviderResult),
		AutoApproved: r.AutoApproved, Opinion: r.Opinion, ExpireReason: r.ExpireReason, SupplementNote: r.SupplementNote,
		SubmittedAt: r.SubmittedAt, SupplementedAt: r.SupplementedAt, DecidedAt: r.DecidedAt, Face: faceOf(r),
	}, nil
}

func maskPhonePtr(p *string) *string {
	if p == nil {
		return nil
	}
	s := auth.MaskPhone(*p)
	return &s
}

// stateDTO 是 GET /api/console/account/kyc 的响应。
type stateDTO struct {
	Status          string            `json:"status"` // none / pending / need_more / approved / rejected / expired
	KYCType         enum.KYCType      `json:"kyc_type"`
	VerifiedAt      *time.Time        `json:"verified_at"`
	Latest          *recordDTO        `json:"latest"`
	CanSubmit       bool              `json:"can_submit"`     // 首次提交、驳回后重新提交、失效后重新认证、已通过后变更（升级企业）
	CanSupplement   bool              `json:"can_supplement"` // NEED_MORE
	SellStatus      enum.SellerStatus `json:"sell_status"`
	CanSell         bool              `json:"can_sell"`
	AgreementSigned bool              `json:"agreement_signed"`
	FrozenReason    *string           `json:"frozen_reason"`
	// Active 是仍然有效的实名记录：最新一条不是 APPROVED、但还有一条 APPROVED（同一主体换证审核中或被驳回）时给出，其余为 null
	Active *recordDTO `json:"active"`
	// ExpiringOn 是当前有效实名的证件有效期（30 天内到期时给，界面提示换证）
	ExpiringOn *string `json:"expiring_on"`
	// RenewWindowDays 是换证无缝衔接的窗口（天）
	RenewWindowDays int `json:"renew_window_days"`
	// IndividualAuto：个人实名此刻能否系统自动核验通过（接了核验渠道即可，没有开关）。
	// 界面据此写等待时间：true 写「约 1 分钟」，false 写「人工审核约 1 个工作日」（评估报告第八节第 1 条）。
	IndividualAuto bool `json:"individual_auto"`
	// IndividualFace：个人实名此刻走支付宝刷脸
	IndividualFace bool `json:"individual_face"`
}

func (h *handlers) getState(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	st, err := h.state(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, st)
	return nil
}

func (h *handlers) state(ctx context.Context, q db.Querier, uid int64) (stateDTO, error) {
	var st stateDTO
	var kycType int16
	var sp *int16
	err := q.QueryRow(ctx, `SELECT u.kyc_type, u.kyc_verified_at, u.can_sell, u.sell_frozen_reason, sp.status
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = $1`, uid).
		Scan(&kycType, &st.VerifiedAt, &st.CanSell, &st.FrozenReason, &sp)
	if err != nil {
		return st, err
	}
	st.KYCType = enum.KYCType(kycType)
	if sp != nil {
		st.SellStatus = enum.SellerStatus(*sp)
	}
	if st.SellStatus != enum.SellerStatus(enum.SellerFrozen) {
		st.FrozenReason = nil
	}
	latest, has, err := latestRecord(ctx, q, uid, false)
	if err != nil {
		return st, err
	}
	st.Status, st.CanSubmit = "none", true
	if has {
		d, err := toRecordDTO(ctx, q, latest)
		if err != nil {
			return st, err
		}
		st.Latest, st.Status = &d, enum.KYCStatus(latest.Status).Code()
		st.CanSubmit = latest.Status != enum.KYCPending && latest.Status != enum.KYCNeedMore
		st.CanSupplement = latest.Status == enum.KYCNeedMore
	}
	st.RenewWindowDays = RenewWindowDays
	st.IndividualAuto = h.individualAuto(ctx)
	st.IndividualFace = h.faceLive(ctx)
	cur := latest
	if has && latest.Status != enum.KYCApproved && kycType != 0 {
		var a record
		a, err = scanRecord(q.QueryRow(ctx, `SELECT `+recordCols+` FROM identity_verifications WHERE user_id = $1 AND status = $2
			ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 1`, uid, enum.KYCApproved))
		if err == nil {
			d, err := toRecordDTO(ctx, q, a)
			if err != nil {
				return st, err
			}
			st.Active, cur = &d, a
		} else if !db.IsNoRows(err) {
			return st, err
		}
	}
	if has && cur.Status == enum.KYCApproved && cur.ValidUntil != nil && cur.ValidUntil.Before(today(h.now()).AddDate(0, 0, RenewWindowDays)) {
		st.ExpiringOn = dateStr(cur.ValidUntil)
	}
	if st.AgreementSigned, err = sellerSignedAny(ctx, q, uid); err != nil {
		return st, err
	}
	return st, nil
}

type submitReq struct {
	Kind            string   `json:"kind"` // individual / enterprise（兼容 personal）
	RealName        string   `json:"real_name"`
	IDNo            string   `json:"id_no"`
	ValidUntil      *string  `json:"valid_until"` // 证件有效期截止 "2030-01-01"；空或 null 表示长期
	LegalPersonName string   `json:"legal_person_name"`
	LegalPersonIDNo string   `json:"legal_person_id_no"`
	OperatorName    string   `json:"operator_name"`
	OperatorPhone   string   `json:"operator_phone"`
	OperatorEmail   string   `json:"operator_email"`
	Materials       []string `json:"materials"`
	Authorized      *bool    `json:"authorized"` // 《个人信息处理授权书》勾选；传 false 拒绝
	// SignSellerAgreementID：实名抽屉提交时一起签卖家协议
	SignSellerAgreementID string `json:"sign_seller_agreement_id"`
	SummaryVersion        string `json:"summary_version"` // 页面展示的卖家协议摘要版本（可选）
}

// validated 是校验、规范化后的提交。
type validated struct {
	kind            int16
	realName        string
	idNo            string
	validUntil      *time.Time
	legalName       *string
	legalIDNo       string
	operatorName    *string
	operatorPhone   *string
	operatorEmail   *string
	materials       []string
	sellerAgreement int64
	summaryVersion  *string
}

func optStr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func (req *submitReq) validate(today time.Time) (validated, error) {
	var v validated
	switch strings.TrimSpace(req.Kind) {
	case "individual", "personal":
		v.kind = enum.IdentityIndividual
	case "enterprise":
		v.kind = enum.IdentityEnterprise
	default:
		return v, httpx.BadRequest("kind 取 individual 或 enterprise")
	}
	if req.Authorized != nil && !*req.Authorized {
		return v, httpx.BadRequest("需要同意《个人信息处理授权书》")
	}
	v.realName = strings.TrimSpace(req.RealName)
	v.idNo = NormalizeIDNo(req.IDNo)
	if req.ValidUntil != nil && strings.TrimSpace(*req.ValidUntil) != "" {
		d, err := ParseDate(strings.TrimSpace(*req.ValidUntil))
		if err != nil {
			return v, httpx.BadRequest("valid_until 格式为 YYYY-MM-DD")
		}
		if d.Before(today) {
			return v, httpx.BadRequest("证件已过期，请使用有效证件")
		}
		v.validUntil = &d
	}
	if v.kind == enum.IdentityIndividual {
		if err := ValidPersonName(v.realName); err != nil {
			return v, httpx.BadRequest(err.Error())
		}
		if err := ValidResidentID(v.idNo, today); err != nil {
			return v, httpx.BadRequest(err.Error())
		}
		if req.LegalPersonName != "" || req.LegalPersonIDNo != "" {
			return v, httpx.BadRequest("个人实名不填法定代表人")
		}
	} else {
		if err := ValidOrgName(v.realName); err != nil {
			return v, httpx.BadRequest(err.Error())
		}
		if err := ValidUSCC(v.idNo); err != nil {
			return v, httpx.BadRequest(err.Error())
		}
		if err := DomesticEntity(v.realName, v.idNo); err != nil { // 不接受境外主体（含关联的香港公司）
			return v, httpx.BadRequest(err.Error())
		}
		ln := strings.TrimSpace(req.LegalPersonName)
		if err := ValidPersonName(ln); err != nil {
			return v, httpx.BadRequest("法定代表人" + err.Error())
		}
		v.legalName = &ln
		if s := NormalizeIDNo(req.LegalPersonIDNo); s != "" {
			if err := ValidResidentID(s, today); err != nil {
				return v, httpx.BadRequest("法定代表人" + err.Error())
			}
			v.legalIDNo = s
		}
		on := strings.TrimSpace(req.OperatorName)
		if err := ValidPersonName(on); err != nil {
			return v, httpx.BadRequest("经办人" + err.Error())
		}
		ph, err := auth.NormalizePhone(req.OperatorPhone)
		if err != nil {
			return v, httpx.BadRequest("经办人" + err.Error())
		}
		em := strings.ToLower(strings.TrimSpace(req.OperatorEmail))
		if err := ValidEmail(em); err != nil {
			return v, httpx.BadRequest("经办人" + err.Error())
		}
		v.operatorName, v.operatorPhone, v.operatorEmail = &on, &ph, &em
		if len(req.Materials) == 0 {
			return v, httpx.BadRequest("企业实名需要上传营业执照")
		}
	}
	if len(req.Materials) > MaxMaterials {
		return v, httpx.BadRequest("材料最多 10 个")
	}
	v.materials = req.Materials
	if req.SignSellerAgreementID != "" {
		id, err := ids.Parse(ids.Agreement, req.SignSellerAgreementID)
		if err != nil {
			return v, httpx.BadRequest("sign_seller_agreement_id 不对")
		}
		v.sellerAgreement = id
		sv, err := signing.SummaryVersion(req.SummaryVersion)
		if err != nil {
			return v, err
		}
		v.summaryVersion = sv
	}
	return v, nil
}

func requestHash(req submitReq) string {
	b, _ := json.Marshal(req)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func today(now time.Time) time.Time {
	y, m, d := now.In(clock.Shanghai).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// POST /api/console/account/kyc：首次提交、REJECTED 后重新提交、EXPIRED 后重新认证、APPROVED 后变更主体（原记录立即 EXPIRED）。
// 已有 PENDING / NEED_MORE 时 409。支持 Idempotency-Key（同键同体返回原记录，同键不同体 409 idempotency_conflict）。
// isRenewal 是「同一主体续期或补材料」：原记录 APPROVED，新提交的类型与证件号哈希
// （个人身份证号、企业统一社会信用代码）都相同。不再限「原证件 30 天内到期」（放宽）：
// 原实名保持有效，新记录审核通过时 markApproved 才让原记录失效；新记录被驳回的，原记录保留到原证件到期。
// 只有更换主体（类型或证件号不同）才按「信息变更」让原记录立即失效。
func isRenewal(old record, kind int16, idHash string, _ time.Time) bool {
	return old.Status == enum.KYCApproved && old.Kind == kind && old.IDNoHash == idHash
}

func (h *handlers) submit(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	idem, err := httpx.IdempotencyKey(r, false)
	if err != nil {
		return err
	}
	var req submitReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now()
	v, err := req.validate(today(now))
	if err != nil {
		return err
	}
	if h.d.Hasher == nil || h.d.Encrypter == nil {
		return httpx.E(httpx.CodeUnavailable, "实名服务未配置")
	}
	rh := requestHash(req)
	if idem != "" {
		if rec, ok, err := h.byIdem(ctx, uid, idem); err != nil {
			return err
		} else if ok {
			if rec.IdemHash == nil || *rec.IdemHash != rh {
				return httpx.E(httpx.CodeIdempotencyConflict, "同一 Idempotency-Key 的请求内容不同")
			}
			d, err := toRecordDTO(ctx, h.d.DB, rec)
			if err != nil {
				return err
			}
			httpx.OK(w, d)
			return nil
		}
	}
	// 证件号码、证件影像是敏感个人信息，须有提交前的单独同意（未撤回、当前版本、30 分钟内；同一 Idempotency-Key 的重放在上面已返回）
	if err := signing.RequireSensitiveConsent(ctx, h.d.DB, uid, signing.ConsentSceneKYC, now); err != nil {
		return err
	}
	if _, err := file.RequireOwned(ctx, h.d.DB, uid, enum.FileKYC, v.materials); err != nil {
		return err
	}
	if v.sellerAgreement != 0 {
		if err := checkSellerAgreement(ctx, h.d.DB, v.sellerAgreement, now); err != nil {
			return err
		}
	}
	hashLabel := "id_no"
	if v.kind == enum.IdentityEnterprise {
		hashLabel = "uscc"
	}
	idHash := h.d.Hasher.Hash(hashLabel, v.idNo)
	var legalHash *string
	if v.legalIDNo != "" {
		s := h.d.Hasher.Hash("id_no", v.legalIDNo)
		legalHash = &s
	}
	// 事务外的预检：避免为必然失败的提交调用第三方核验
	if latest, has, err := latestRecord(ctx, h.d.DB, uid, false); err != nil {
		return err
	} else if has && (latest.Status == enum.KYCPending || latest.Status == enum.KYCNeedMore) {
		return httpx.Conflict("已有审核中的实名申请，请等待审核结果")
	}
	if dup, err := otherApprovedSameSubject(ctx, h.d.DB, uid, v.kind, idHash); err != nil {
		return err
	} else if dup {
		return httpx.Conflict("该主体已在其他账号完成实名")
	}
	// 个人实名在「支付宝身份验证」可用时走刷脸（不调二要素渠道），每个账号每天最多发起 3 次
	face := v.kind == enum.IdentityIndividual && h.faceLive(ctx)
	if face {
		if n, err := faceAttemptsToday(ctx, h.d.DB, uid, now); err != nil {
			return err
		} else if n >= FaceDailyMax {
			return httpx.E(httpx.CodeTooManyRequests, "今天已发起 3 次支付宝刷脸验证，请明天再试")
		}
	}

	recID := ids.New()
	ext := ids.Format(ids.IdentityVerify, recID)
	sealed, err := h.d.Encrypter.SealFor(ctx, crypto.PurposeIDNo, []byte(v.idNo), "id_no:"+ext)
	if err != nil {
		return err
	}
	// 第三方核验在事务外调用（事务会重试，里面不能有外部请求）。没接核验渠道时不调（没有开关）；
	// 渠道出错、超时、未接入按「服务不可用」转人工，不让用户卡住
	var call verifyCall
	if face {
		// 刷脸：事务提交后再发起（要先有记录），这里只记「刷脸中」
		call = verifyCall{res: kycprovider.Result{Provider: h.d.KYCFace.Name(), Outcome: enum.ProviderNotCalled}}
	} else {
		call = h.callProvider(ctx, kycprovider.Request{Kind: v.kind, RealName: v.realName, IDNo: v.idNo, LegalPerson: deref(v.legalName),
			LegalPersonIDNo: v.legalIDNo, Ref: ext})
	}
	res := call.res

	var out record
	expired := false
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		expired = false
		ustatus, err := lockUser(ctx, tx, uid)
		if err != nil {
			return err
		}
		if ustatus != enum.UserActive {
			return httpx.E(httpx.CodeForbidden, "账号不可用")
		}
		latest, has, err := latestRecord(ctx, tx, uid, true)
		if err != nil {
			return err
		}
		if has && (latest.Status == enum.KYCPending || latest.Status == enum.KYCNeedMore) {
			return httpx.Conflict("已有审核中的实名申请，请等待审核结果")
		}
		if dup, err := otherApprovedSameSubject(ctx, tx, uid, v.kind, idHash); err != nil {
			return err
		} else if dup {
			return httpx.Conflict("该主体已在其他账号完成实名")
		}
		// 看当前生效的 APPROVED，不只看最新一条：同一主体换证被驳回后最新一条是 REJECTED，但原实名仍生效
		active, hasActive, err := activeRecord(ctx, tx, uid, true)
		if err != nil {
			return err
		}
		if hasActive && !isRenewal(active, v.kind, idHash, now) {
			// 实名信息变更：原记录立即失效，can_sell 置 false，新记录进入审核
			if err := expireRecord(ctx, tx, active, ExpireChanged, enum.ActorUser, uid, "", now); err != nil {
				return err
			}
			expired = true
		}
		hits, err := relatedHits(ctx, tx, uid, idHash, legalHash)
		if err != nil {
			return err
		}
		manual, detail, err := route(ctx, tx, routeIn{kind: v.kind, uid: uid, submittedAt: now, legalName: deref(v.legalName),
			operatorName: deref(v.operatorName), legalHash: legalHash, call: call, hits: len(hits)}, now)
		if err != nil {
			return err
		}
		status := enum.KYCPending
		var faceState, faceAt any
		if face {
			manual, detail.Route, detail.Reason = "", "face", ""
			faceState, faceAt = FacePending, now
		}
		if manual == "" && !face {
			status = enum.KYCApproved // 核验一致、无关联命中（企业另要经办人是法定代表人本人）：自动通过
		}
		mats, _ := json.Marshal(nonNil(v.materials))
		var idemKey, idemHash, manualReason any
		if idem != "" {
			idemKey, idemHash = idem, rh
		}
		if manual != "" {
			manualReason = manual
		}
		if _, err := tx.Exec(ctx, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash,
			legal_person_hash, materials, provider, provider_ref, provider_result, status, submitted_at, valid_until, legal_person_name,
			operator_name, operator_phone, operator_email, manual_reason, idem_key, idem_hash, created_at, updated_at, org_code, provider_detail,
			face_state, face_started_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $14, $14, $23, $24, $25, $26)`,
			recID, uid, v.kind, v.realName, sealed.Pack(), crypto.Tail(v.idNo, 4), idHash, legalHash, mats, res.Provider,
			optStr(res.ProviderRef), res.Outcome, enum.KYCPending, now, v.validUntil, v.legalName, v.operatorName, v.operatorPhone,
			v.operatorEmail, manualReason, idemKey, idemHash, orgCode(v.kind, v.idNo), detail.json(), faceState, faceAt); err != nil {
			return err
		}
		if err := event(ctx, tx, recID, "submit", nil, enum.KYCPending, enum.ActorUser, uid, "", now); err != nil {
			return err
		}
		if v.sellerAgreement != 0 {
			if err := signSeller(ctx, tx, v.sellerAgreement, uid, v.summaryVersion, now); err != nil {
				return err
			}
		}
		if status == enum.KYCApproved {
			rec, err := getRecord(ctx, tx, recID, true)
			if err != nil {
				return err
			}
			if err := markApproved(ctx, tx, rec, 0, autoOpinion(v.kind), true, now); err != nil {
				return err
			}
			if err := event(ctx, tx, recID, "approve", ptr16(enum.KYCPending), enum.KYCApproved, enum.ActorSystem, 0, "auto", now); err != nil {
				return err
			}
			if err := h.autoApproved(ctx, tx, rec, detail, now); err != nil {
				return err
			}
		}
		if _, err := syncSeller(ctx, tx, uid, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "kyc.submit", ObjectType: "identity_verification", ObjectID: ext,
			After: map[string]any{"kind": enum.IdentityKind(v.kind).Code(), "real_name": maskForAudit(v.kind, v.realName),
				"id_no": audit.Mask(v.idNo, 4), "materials": len(v.materials), "seller_agreement_signed": v.sellerAgreement != 0,
				"provider_result": enum.ProviderResult(res.Outcome).Code(), "related_hits": len(hits)}}); err != nil {
			return err
		}
		out, err = getRecord(ctx, tx, recID, false)
		return err
	})
	if err != nil {
		switch {
		case db.IsUniqueViolation(err, "identity_verifications_idem_uq"):
			return httpx.E(httpx.CodeIdempotencyConflict, "同一 Idempotency-Key 的请求正在处理，请稍后查询")
		case db.IsUniqueViolation(err, "identity_verifications_open_uq"):
			return httpx.Conflict("已有审核中的实名申请，请等待审核结果")
		case db.IsUniqueViolation(err, "identity_verifications_approved_uq"):
			return httpx.Conflict("该主体已在其他账号完成实名")
		}
		return err
	}
	if expired {
		refreshSellerMarket(ctx, h.d, uid)
	}
	faceURL := ""
	if face {
		faceURL = h.startFace(ctx, out, v.realName, v.idNo)
		if out, err = getRecord(ctx, h.d.DB, out.ID, false); err != nil {
			return err
		}
	}
	d, err := toRecordDTO(ctx, h.d.DB, out)
	if err != nil {
		return err
	}
	d.FaceURL = faceURL
	httpx.WriteJSON(w, http.StatusCreated, d)
	return nil
}

// autoOpinion 是系统自动通过时写的审核意见。
func autoOpinion(kind int16) string {
	if kind == enum.IdentityEnterprise {
		return "工商信息核验一致、经办人是法定代表人本人，系统自动通过"
	}
	return "第三方核验通过，系统自动通过"
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nonNil(s []string) []string {
	out := make([]string, 0, len(s))
	seen := map[string]bool{}
	for _, k := range s {
		k = strings.TrimSpace(k)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func maskForAudit(kind int16, name string) string {
	if kind == enum.IdentityEnterprise {
		return name
	}
	return MaskName(name)
}

func (h *handlers) byIdem(ctx context.Context, uid int64, key string) (record, bool, error) {
	rec, err := scanRecord(h.d.DB.QueryRow(ctx, `SELECT `+recordCols+` FROM identity_verifications WHERE user_id = $1 AND idem_key = $2`, uid, key))
	if db.IsNoRows(err) {
		return record{}, false, nil
	}
	return rec, err == nil, err
}

type supplementReq struct {
	Materials []string `json:"materials"`
	Note      string   `json:"note"`
}

// POST /api/console/account/kyc/{id}/supplement：只允许 NEED_MORE；追加材料（去重）、记补充说明，回到 PENDING，同一条记录。
func (h *handlers) supplement(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.IdentityVerify)
	if err != nil {
		return err
	}
	var req supplementReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	req.Note = strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(req.Note) > 500 {
		return httpx.BadRequest("补充说明最多 500 字")
	}
	if len(nonNil(req.Materials)) == 0 && req.Note == "" {
		return httpx.BadRequest("请上传补充材料或填写补充说明")
	}
	ctx := r.Context()
	if _, err := file.RequireOwned(ctx, h.d.DB, uid, enum.FileKYC, req.Materials); err != nil {
		return err
	}
	now := h.now()
	var out record
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, uid); err != nil {
			return err
		}
		rec, err := getRecord(ctx, tx, id, true)
		if db.IsNoRows(err) || (err == nil && rec.UserID != uid) {
			return httpx.NotFound("实名记录不存在")
		}
		if err != nil {
			return err
		}
		if rec.Status != enum.KYCNeedMore {
			return httpx.Conflict("只有「待补充」状态的实名申请可以补充资料")
		}
		mats := nonNil(append(append([]string{}, rec.Materials...), req.Materials...))
		if len(mats) > MaxMaterials {
			return httpx.BadRequest("材料最多 10 个")
		}
		mb, _ := json.Marshal(mats)
		if _, err := tx.Exec(ctx, `UPDATE identity_verifications SET status = $2, materials = $3, supplement_note = $4,
			supplemented_at = $5, updated_at = $5 WHERE id = $1`, id, enum.KYCPending, mb, optStr(req.Note), now); err != nil {
			return err
		}
		if err := event(ctx, tx, id, "supplement", ptr16(enum.KYCNeedMore), enum.KYCPending, enum.ActorUser, uid, req.Note, now); err != nil {
			return err
		}
		if _, err := syncSeller(ctx, tx, uid, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "kyc.supplement", ObjectType: "identity_verification",
			ObjectID: ids.Format(ids.IdentityVerify, id), After: map[string]any{"materials": len(mats)}}); err != nil {
			return err
		}
		out, err = getRecord(ctx, tx, id, false)
		return err
	})
	if err != nil {
		return err
	}
	d, err := toRecordDTO(ctx, h.d.DB, out)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

var errNoUser = errors.New("kyc: 未登录")

func currentUser(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.Wrap(httpx.CodeUnauthorized, "请先登录", errNoUser)
	}
	return uid, nil
}
