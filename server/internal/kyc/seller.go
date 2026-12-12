package kyc

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/signing"
	"speedtoken/server/internal/pricing"
)

// EnsureSellerProfile 建 seller_profiles 空行（NONE）。注册事务里由 account 调用；幂等。
func EnsureSellerProfile(ctx context.Context, q db.Querier, userID int64) error {
	_, err := q.Exec(ctx, `INSERT INTO seller_profiles (user_id) VALUES ($1) ON CONFLICT (user_id) DO NOTHING`, userID)
	return err
}

// sellerSignedAny 返回用户是否签过任一版本的卖家协议。
func sellerSignedAny(ctx context.Context, q db.Querier, userID int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agreement_signatures s JOIN agreements a ON a.id = s.agreement_id
		WHERE s.user_id = $1 AND a.kind = $2)`, userID, enum.AgreementSeller).Scan(&ok)
	return ok, err
}

// agreementRef 是一个协议版本。
type agreementRef struct {
	ID      int64
	Version string
}

// currentAgreement 返回某类协议当前生效的版本（effective_from ≤ now 中最新的一版）；没有返回 ok=false。
func currentAgreement(ctx context.Context, q db.Querier, kind int16, now time.Time) (agreementRef, bool, error) {
	var a agreementRef
	err := q.QueryRow(ctx, `SELECT id, version FROM agreements WHERE kind = $1 AND effective_from <= $2
		ORDER BY effective_from DESC, id DESC LIMIT 1`, kind, now).Scan(&a.ID, &a.Version)
	if db.IsNoRows(err) {
		return a, false, nil
	}
	return a, err == nil, err
}

// signSeller 写卖家协议签署记录（签署人、时间、IP、UA）。已签过同一版本时不重复写。
// 另存页面展示的协议摘要版本 summary（可为空）；正文哈希由触发器从 agreements 带上。
func signSeller(ctx context.Context, q db.Querier, agreementID, userID int64, summary *string, now time.Time) error {
	ip, ua := signing.IPUA(ctx)
	_, err := q.Exec(ctx, `INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at, ip, user_agent, summary_version)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (agreement_id, user_id) DO NOTHING`, ids.New(), agreementID, userID, now, ip, ua, summary)
	return err
}

// syncSeller 按实名状态与卖家协议签署情况推导 seller_profiles.status（状态机），并重算 users.can_sell。
// 必须在已锁住 users 行的事务里调用。返回卖出能力是否在这次变为 APPROVED。
//
//	NONE / REJECTED → REVIEWING ：已签卖家协议，实名 PENDING / NEED_MORE（提交实名并签协议、驳回后重新提交）
//	NONE / REVIEWING / REJECTED → APPROVED ：已签卖家协议且实名 APPROVED（审核通过，或已实名用户签协议）
//	REVIEWING → REJECTED ：实名被驳回
//	FROZEN、EXITING、EXITED 不在这里改（冻结、解冻由 admin，退出走线下）。
func syncSeller(ctx context.Context, q db.Querier, userID int64, now time.Time) (opened bool, err error) {
	if err := EnsureSellerProfile(ctx, q, userID); err != nil {
		return false, err
	}
	var status int16
	if err := q.QueryRow(ctx, `SELECT status FROM seller_profiles WHERE user_id = $1 FOR UPDATE`, userID).Scan(&status); err != nil {
		return false, err
	}
	signed, err := sellerSignedAny(ctx, q, userID)
	if err != nil {
		return false, err
	}
	kyc, _, err := effectiveStatus(ctx, q, userID)
	if err != nil {
		return false, err
	}
	next := status
	switch status {
	case enum.SellerNone, enum.SellerReviewing, enum.SellerRejected:
		switch {
		case signed && kyc == enum.KYCApproved:
			next = enum.SellerApproved
		case signed && (kyc == enum.KYCPending || kyc == enum.KYCNeedMore) && status != enum.SellerReviewing:
			next = enum.SellerReviewing
		case status == enum.SellerReviewing && kyc == enum.KYCRejected:
			next = enum.SellerRejected
		}
	}
	if next != status {
		if _, err := q.Exec(ctx, `UPDATE seller_profiles SET status = $2, updated_at = $3 WHERE user_id = $1`, userID, next, now); err != nil {
			return false, err
		}
	}
	before, after, err := recomputeCanSell(ctx, q, userID, now)
	if err != nil {
		return false, err
	}
	opened = next == enum.SellerApproved && status != enum.SellerApproved
	if opened || (!before && after) {
		if _, err := notify.Send(ctx, q, notify.Message{UserID: userID, Kind: notify.KindSellOpened, Title: "卖出能力已开通",
			Body: "实名认证已通过且已签署卖家协议，现在可以上架自己的接口。", Target: "/sell/new"}); err != nil {
			return false, err
		}
	}
	return opened, nil
}

// RecomputeCanSell 重新计算 users.can_sell：卖出能力 APPROVED、有 APPROVED 的实名记录、签过卖家协议，三者都满足才为真。
// 冻结（FROZEN）、退出中、实名 EXPIRED 时为假。admin 冻结 / 解冻卖出能力后在同一事务里调用。返回变化前后的值。
func RecomputeCanSell(ctx context.Context, q db.Querier, userID int64) (before, after bool, err error) {
	return recomputeCanSell(ctx, q, userID, time.Now().UTC())
}

func recomputeCanSell(ctx context.Context, q db.Querier, userID int64, now time.Time) (before, after bool, err error) {
	err = q.QueryRow(ctx, `SELECT u.can_sell,
		COALESCE((SELECT sp.status = $2 FROM seller_profiles sp WHERE sp.user_id = u.id), false)
		AND EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = $3)
		AND EXISTS (SELECT 1 FROM agreement_signatures s JOIN agreements a ON a.id = s.agreement_id WHERE s.user_id = u.id AND a.kind = $4)
		FROM users u WHERE u.id = $1`, userID, enum.SellerApproved, enum.KYCApproved, enum.AgreementSeller).Scan(&before, &after)
	if err != nil {
		return
	}
	if before != after {
		_, err = q.Exec(ctx, `UPDATE users SET can_sell = $2, updated_at = $3 WHERE id = $1`, userID, after, now)
	}
	return
}

// Eligibility 是卖出能力状态（GET /api/console/sell/eligibility、前置检查、状态卡片）。
type Eligibility struct {
	CanSell                bool              `json:"can_sell"`
	KYCStatus              string            `json:"kyc_status"` // none / pending / need_more / approved / rejected / expired
	KYCType                enum.KYCType      `json:"kyc_type"`
	AgreementSigned        bool              `json:"agreement_signed"`         // 签过任一版本的卖家协议
	CurrentAgreementSigned bool              `json:"current_agreement_signed"` // 签过当前生效版本
	AgreementSignedAt      *time.Time        `json:"agreement_signed_at"`      // 最近一次签署卖家协议的时间（任一版本）
	AgreementSignedVersion *string           `json:"agreement_signed_version"` // 最近一次签署的版本号
	AgreementID            *string           `json:"agreement_id"`             // 当前生效的卖家协议（签署框用）
	AgreementVersion       *string           `json:"agreement_version"`
	CanSignAgreement       bool              `json:"can_sign_agreement"` // 实名 PENDING 或 APPROVED 才能签
	SellStatus             enum.SellerStatus `json:"sell_status"`
	Frozen                 bool              `json:"frozen"`
	FrozenReason           *string           `json:"frozen_reason"`
	ListingLimit           int               `json:"listing_limit"`
	ListedCount            int64             `json:"listed_count"`
	// ListingUsed：占用在售挂牌名额的挂牌数（验真中、待审核、已上架、已暂停，口径同 asset/quick.go submitAssetTx 的上限校验）
	ListingUsed int64   `json:"listing_used"`
	Next        *string `json:"next"` // 下一步：kyc / seller_agreement / null
	// AutoApproveOn：平台免审上架开关开着、卖家自己也没关免审；AutoApproveFrom：从这天起验真通过的挂牌才可能免审
	// （卖出能力开通满 auto_approve_min_days 天，口径同 review/auto_approve.go；还没开通为 null）。界面用它告诉新卖家为什么转人工、哪天起能免审。
	AutoApproveOn   bool       `json:"auto_approve_on"`
	AutoApproveFrom *time.Time `json:"auto_approve_from"`
	AutoApproveDays int        `json:"auto_approve_min_days"`
}

// GetEligibility 读卖出能力状态。
func GetEligibility(ctx context.Context, q db.Querier, userID int64, now time.Time) (Eligibility, error) {
	var e Eligibility
	var kycType int16
	var sp *int16
	var limit *int
	err := q.QueryRow(ctx, `SELECT u.can_sell, u.kyc_type, u.sell_frozen_reason, sp.status, sp.listing_limit
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = $1`, userID).
		Scan(&e.CanSell, &kycType, &e.FrozenReason, &sp, &limit)
	if db.IsNoRows(err) {
		return e, httpx.E(httpx.CodeUnauthorized, "账号不存在")
	}
	if err != nil {
		return e, err
	}
	sellStatus := enum.SellerNone
	if sp != nil {
		sellStatus = *sp
	}
	e.KYCType, e.SellStatus = enum.KYCType(kycType), enum.SellerStatus(sellStatus)
	if limit != nil {
		e.ListingLimit = *limit
	} else {
		e.ListingLimit = 5
	}
	e.Frozen = sellStatus == enum.SellerFrozen
	if !e.Frozen {
		e.FrozenReason = nil
	}
	kyc, has, err := effectiveStatus(ctx, q, userID)
	if err != nil {
		return e, err
	}
	e.KYCStatus = "none"
	if has {
		e.KYCStatus = enum.KYCStatus(kyc).Code()
		e.CanSignAgreement = kyc == enum.KYCPending || kyc == enum.KYCApproved
	}
	if e.AgreementSigned, err = sellerSignedAny(ctx, q, userID); err != nil {
		return e, err
	}
	cur, ok, err := currentAgreement(ctx, q, enum.AgreementSeller, now)
	if err != nil {
		return e, err
	}
	if ok {
		id := ids.Format(ids.Agreement, cur.ID)
		e.AgreementID, e.AgreementVersion = &id, &cur.Version
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agreement_signatures WHERE agreement_id = $1 AND user_id = $2)`,
			cur.ID, userID).Scan(&e.CurrentAgreementSigned); err != nil {
			return e, err
		}
	}
	err = q.QueryRow(ctx, `SELECT s.signed_at, a.version FROM agreement_signatures s JOIN agreements a ON a.id = s.agreement_id
		WHERE s.user_id = $1 AND a.kind = $2 ORDER BY s.signed_at DESC LIMIT 1`, userID, enum.AgreementSeller).
		Scan(&e.AgreementSignedAt, &e.AgreementSignedVersion)
	if err != nil && !db.IsNoRows(err) {
		return e, err
	}
	if err := q.QueryRow(ctx, `SELECT count(*) FROM listings WHERE seller_id = $1 AND status = $2`, userID, enum.ListingListed).
		Scan(&e.ListedCount); err != nil {
		return e, err
	}
	if err := q.QueryRow(ctx, `SELECT count(*) FROM listings WHERE seller_id = $1 AND status IN ($2, $3, $4, $5)`,
		userID, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused).Scan(&e.ListingUsed); err != nil {
		return e, err
	}
	var since *time.Time
	if err := q.QueryRow(ctx, `SELECT
		COALESCE((SELECT sp.auto_approve FROM seller_profiles sp WHERE sp.user_id = u.id), true),
		COALESCE((SELECT (value #>> '{}')::int FROM system_settings WHERE key = 'auto_approve_min_days'), 14),
		CASE WHEN u.kyc_verified_at IS NULL THEN NULL ELSE GREATEST(u.kyc_verified_at, (SELECT max(s.signed_at) FROM agreement_signatures s
		     JOIN agreements g ON g.id = s.agreement_id WHERE s.user_id = u.id AND g.kind = $2)) END
		FROM users u WHERE u.id = $1`, userID, enum.AgreementSeller).Scan(&e.AutoApproveOn, &e.AutoApproveDays, &since); err != nil {
		return e, err
	}
	if since != nil && e.AgreementSigned {
		t := since.AddDate(0, 0, e.AutoApproveDays)
		e.AutoApproveFrom = &t
	}
	switch {
	case e.CanSell || e.Frozen:
	case !has || kyc != enum.KYCApproved:
		n := "kyc"
		e.Next = &n
	case !e.AgreementSigned:
		n := "seller_agreement"
		e.Next = &n
	}
	return e, nil
}

func (h *handlers) eligibility(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now()
	e, err := GetEligibility(ctx, h.d.DB, uid, now)
	if err != nil {
		return err
	}
	out := eligibilityResp{Eligibility: e}
	if out.SelfOperated, err = sellerpolicy.IsSelfOperated(ctx, h.d.DB, uid); err != nil {
		return err
	}
	// 当前服务费率（已实名·企业卡片）：自营为 0；没有生效的平台默认费率时为 null
	if out.SelfOperated {
		var zero int64
		out.ServiceFeePPM = &zero
	} else if fr, err := pricing.FeeRateAt(ctx, h.d.DB, uid, now); err == nil {
		v := int64(fr.RatePPM)
		out.ServiceFeePPM, out.ServiceFeeSpecial = &v, fr.Special
	} else if !errors.Is(err, pricing.ErrNoPlatformRule) {
		return err
	}
	// 结算参数：读不到按 0002_defaults 的默认值
	out.SettleMinMicros, out.StatementDay, out.HoldDays = 100_000_000, 10, 8
	var profileHold *int64
	if err := h.d.DB.QueryRow(ctx, `SELECT hold_days::bigint FROM seller_profiles WHERE user_id = $1`, uid).Scan(&profileHold); err != nil && !db.IsNoRows(err) {
		return err
	}
	if st := h.d.Settings; st != nil && profileHold == nil {
		if v, err := st.Int64(ctx, settings.HoldDaysDefault); err == nil {
			out.HoldDays = v
		}
	}
	if profileHold != nil {
		out.HoldDays = *profileHold
	}
	if st := h.d.Settings; st != nil {
		if v, err := st.Int64(ctx, settings.SettleMin); err == nil {
			out.SettleMinMicros = v
		}
		if v, err := st.Int64(ctx, settings.StatementDay); err == nil {
			out.StatementDay = v
		}
		if v, err := st.Bool(ctx, settings.IndividualSettlementEnabled); err == nil {
			out.IndividualSettlementEnabled = v
		}
	}
	httpx.OK(w, out)
	return nil
}

// eligibilityResp 是 GET /api/console/sell/eligibility 的响应：卖出能力状态 + 费率与结算参数（只读展示用）。
type eligibilityResp struct {
	Eligibility
	SelfOperated                bool   `json:"self_operated"`
	ServiceFeePPM               *int64 `json:"service_fee_ppm"`     // 当前平台服务费率（ppm）
	ServiceFeeSpecial           bool   `json:"service_fee_special"` // 是否卖家特殊费率
	SettleMinMicros             int64  `json:"settle_min_micros"`   // 结算申请最低金额
	IndividualSettlementEnabled bool   `json:"individual_settlement_enabled"`
	StatementDay                int64  `json:"statement_day"` // 每月几号出上月对账单
	HoldDays                    int64  `json:"hold_days"`     // 观察期天数：已有卖家档案用档案值，否则用系统默认（开通引导展示）
}

type signReq struct {
	AgreementID    string `json:"agreement_id"`
	SummaryVersion string `json:"summary_version"` // 页面展示的协议摘要版本（可选）
}

// POST /api/console/sell/agreements/sign：签卖家协议（只要求实名 PENDING 或 APPROVED，不经卖出闸门）。
func (h *handlers) signAgreement(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var req signReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	aid, err := ids.Parse(ids.Agreement, req.AgreementID)
	if err != nil {
		return httpx.BadRequest("agreement_id 不对")
	}
	summary, err := signing.SummaryVersion(req.SummaryVersion)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now()
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, uid); err != nil {
			return err
		}
		if err := checkSellerAgreement(ctx, tx, aid, now); err != nil {
			return err
		}
		kyc, has, err := effectiveStatus(ctx, tx, uid)
		if err != nil {
			return err
		}
		if !has || (kyc != enum.KYCPending && kyc != enum.KYCApproved) {
			return httpx.E(httpx.CodeKYCRequired, "请先提交实名认证，再签署卖家协议").WithNext("kyc")
		}
		if err := signSeller(ctx, tx, aid, uid, summary, now); err != nil {
			return err
		}
		if _, err := syncSeller(ctx, tx, uid, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "seller.agreement_sign", ObjectType: "user", ObjectID: ids.Format(ids.User, uid),
			After: map[string]any{"agreement_id": req.AgreementID}})
	})
	if err != nil {
		return err
	}
	e, err := GetEligibility(ctx, h.d.DB, uid, now)
	if err != nil {
		return err
	}
	httpx.OK(w, e)
	return nil
}

// checkSellerAgreement 要求 aid 是当前生效的卖家协议版本。
func checkSellerAgreement(ctx context.Context, q db.Querier, aid int64, now time.Time) error {
	cur, ok, err := currentAgreement(ctx, q, enum.AgreementSeller, now)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.E(httpx.CodeUnavailable, "卖家协议尚未发布，请稍后再试")
	}
	if cur.ID != aid {
		return httpx.BadRequest("卖家协议版本已更新，请刷新页面后重新签署")
	}
	return nil
}

// SetSellFrozen 冻结或解冻卖出能力（「冻结 / 解冻卖出能力」；APPROVED ↔ FROZEN），供 admin 在自己的事务里调用。
// 冻结写 users.sell_frozen_reason、can_sell 置 false；解冻回到 APPROVED 并重算 can_sell，并在同一事务里恢复冻结时由系统暂停的挂牌
// （不再要卖家逐个手动恢复；冻结前卖家自己暂停、上游成本暂停的挂牌不动，仍由卖家恢复）。
// 必填原因；写审计与站内信。在售挂牌按 pause_reason=seller_frozen 强制暂停由 asset 负责（README 跨模块需求）。
func SetSellFrozen(ctx context.Context, q db.Querier, userID int64, freeze bool, reason string, now time.Time) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return httpx.BadRequest("必填原因")
	}
	if _, err := lockUser(ctx, q, userID); db.IsNoRows(err) {
		return httpx.NotFound("用户不存在")
	} else if err != nil {
		return err
	}
	if err := EnsureSellerProfile(ctx, q, userID); err != nil {
		return err
	}
	var status int16
	if err := q.QueryRow(ctx, `SELECT status FROM seller_profiles WHERE user_id = $1 FOR UPDATE`, userID).Scan(&status); err != nil {
		return err
	}
	from, to := enum.SellerApproved, enum.SellerFrozen
	action, kind, title := "seller.freeze", notify.KindSellFrozen, "卖出能力已冻结"
	var frozenReason any = reason
	if !freeze {
		from, to = enum.SellerFrozen, enum.SellerApproved
		action, kind, title, frozenReason = "seller.unfreeze", notify.KindSellThawed, "卖出能力已解冻", nil
	}
	if status == to {
		return nil // 幂等
	}
	if status != from {
		return httpx.Conflict("卖出能力当前状态为 " + enum.SellerStatus(status).Code() + "，不能执行该操作")
	}
	if _, err := q.Exec(ctx, `UPDATE seller_profiles SET status = $2, updated_at = $3 WHERE user_id = $1`, userID, to, now); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE users SET sell_frozen_reason = $2, updated_at = $3 WHERE id = $1`, userID, frozenReason, now); err != nil {
		return err
	}
	resumed := 0
	if _, canSell, err := recomputeCanSell(ctx, q, userID, now); err != nil {
		return err
	} else if !freeze && canSell {
		// 解冻后恢复冻结期间由系统暂停的挂牌。can_sell 仍为假（实名失效等）时不恢复，留给重新实名通过后的路径。
		if resumed, err = resumeFrozenListings(ctx, q, userID, now); err != nil {
			return err
		}
	}
	if err := audit.Write(ctx, q, audit.Entry{Action: action, ObjectType: "user", ObjectID: ids.Format(ids.User, userID),
		Before: map[string]any{"sell_status": enum.SellerStatus(status).Code()},
		After:  map[string]any{"sell_status": enum.SellerStatus(to).Code(), "reason": reason}}); err != nil {
		return err
	}
	body := "原因：" + reason + "。买入不受影响。"
	if !freeze {
		body = "你的卖出能力已恢复。"
		if resumed > 0 {
			body += "冻结时由平台暂停的 " + strconv.Itoa(resumed) + " 个挂牌已自动恢复上架。"
		}
		body += "冻结前你自己暂停的挂牌仍保持暂停，可在「我的挂牌」恢复。"
	}
	_, err := notify.Send(ctx, q, notify.Message{UserID: userID, Kind: kind, Title: title, Body: body, Target: "/sell/listings"})
	return err
}

// resumeFrozenListings 解冻后恢复冻结期间由系统暂停的挂牌。
// 只恢复 pause_reason = seller_frozen、且最近一条挂牌审计是 listing.system_pause（确实是这次冻结强制暂停的）的挂牌：
// 冻结前卖家自己暂停、上游成本暂停的挂牌只被改写了原因（asset.PauseSeller），最近一条审计仍是它们各自的原因，保持暂停。
// 调用方已确认用户恢复卖出（can_sell）。返回恢复的挂牌数。
func resumeFrozenListings(ctx context.Context, q db.Querier, sellerID int64, now time.Time) (int, error) {
	if ok, err := asset.SellerMayList(ctx, q, sellerID); err != nil || !ok {
		return 0, err // 账号已禁用、卖出能力或实名还没恢复：不恢复任何挂牌
	}
	rows, err := q.Query(ctx, `SELECT id FROM listings WHERE seller_id = $1 AND status = $2 AND pause_reason = $3 ORDER BY id FOR UPDATE`,
		sellerID, enum.ListingPaused, enum.PauseSellerFrozen)
	if err != nil {
		return 0, err
	}
	var lids []int64
	var exts []string
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		lids = append(lids, id)
		exts = append(exts, ids.Format(ids.Listing, id))
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(lids) == 0 {
		return 0, err
	}
	last := make(map[string]string, len(exts))
	arows, err := q.Query(ctx, `SELECT DISTINCT ON (object_id) object_id, action FROM audit_logs
		WHERE object_type = 'listing' AND object_id = ANY($1) ORDER BY object_id, created_at DESC, id DESC`, exts)
	if err != nil {
		return 0, err
	}
	for arows.Next() {
		var oid, action string
		if err := arows.Scan(&oid, &action); err != nil {
			arows.Close()
			return 0, err
		}
		last[oid] = action
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for i, id := range lids {
		if last[exts[i]] != "listing.system_pause" {
			continue
		}
		l, err := asset.GetListing(ctx, q, id, true)
		if err != nil {
			return n, err
		}
		if l.Status != enum.ListingPaused || l.PauseReason == nil || *l.PauseReason != enum.PauseSellerFrozen {
			continue
		}
		if err := asset.Transition(ctx, q, l, asset.Move{To: enum.ListingListed, ActorType: enum.ActorSystem,
			Action: "listing.system_resume", Note: "卖出能力解冻后自动恢复", Now: now}); err != nil {
			if errors.Is(err, asset.ErrBadTransition) {
				continue
			}
			return n, err
		}
		if l.Status != enum.ListingListed {
			continue // 平台采购预付用完等：保持暂停，不阻断解冻
		}
		n++
	}
	return n, nil
}

// SellerProfileFields 是运营可改、超管复核后落地的卖家档案字段（PATCH users/{id}/seller-profile）。
type SellerProfileFields struct {
	HoldDays     int64
	ListingLimit int64
	AutoApprove  *bool // nil 跟随全局设置；false 禁止免审
}

// SetSellerProfile 在调用方事务里写 seller_profiles 的观察期、挂牌上限、免审（admin 复核通过时调用；校验与审计由 admin 做）。
// 档案不存在时返回 not found。
func SetSellerProfile(ctx context.Context, q db.Querier, userID int64, f SellerProfileFields) error {
	tag, err := q.Exec(ctx, `UPDATE seller_profiles SET hold_days = $2, listing_limit = $3, auto_approve = $4, updated_at = now()
		WHERE user_id = $1`, userID, f.HoldDays, f.ListingLimit, f.AutoApprove)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return httpx.NotFound("卖家档案不存在")
	}
	return nil
}
