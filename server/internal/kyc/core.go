package kyc

import (
	"context"
	"encoding/json"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 状态迁移：
//
//	提交 → PENDING（接了核验渠道且个人实名第三方核验通过 → 直接 APPROVED，没有开关）
//	PENDING → APPROVED / REJECTED / NEED_MORE（运营，必填意见）
//	NEED_MORE → PENDING（用户补交，同一条记录）
//	REJECTED → PENDING（用户重新提交，新记录）
//	APPROVED → EXPIRED（实名信息变更：提交新记录时原记录立即失效；或证件过期：kyc.expire_check）
//
// 卖出能力（seller_profiles.status）由实名状态与卖家协议签署情况推导，见 syncSeller。

// 转人工原因（identity_verifications.manual_reason）。
const (
	ManualEnterprise  = "enterprise" // 前：企业自动核验开关关着（只在历史记录里出现）
	ManualNotCalled   = "provider_not_called"
	ManualFailed      = "provider_failed"
	ManualRelatedHit  = "related_hit"   // 前：关联检查命中（只在历史记录里出现）
	ManualAutoPassOff = "auto_pass_off" // 前：个人自动通过关着（只在历史记录里出现）
	ExpireChanged     = "changed"
	ExpireIDExpired   = "id_expired"
)

// record 是 identity_verifications 的一行（不含密文）。
type record struct {
	ID              int64
	UserID          int64
	Kind            int16
	RealName        string
	IDNoTail        string
	IDNoHash        string
	LegalPersonHash *string
	Materials       []string
	Provider        *string
	ProviderRef     *string
	ProviderResult  int16
	Status          int16
	ReviewerID      *int64
	Opinion         *string
	SubmittedAt     time.Time
	DecidedAt       *time.Time
	ValidUntil      *time.Time
	LegalPersonName *string
	OperatorName    *string
	OperatorPhone   *string
	OperatorEmail   *string
	ManualReason    *string
	ExpireReason    *string
	SupplementNote  *string
	SupplementedAt  *time.Time
	AutoApproved    bool
	IdemHash        *string
	UpdatedAt       time.Time
	// 支付宝刷脸
	FaceState     *int16
	FaceCertifyID *string
	FaceStartedAt *time.Time
}

const recordCols = `id, user_id, kind, real_name, id_no_tail, id_no_hash, legal_person_hash, materials, provider, provider_ref,
	provider_result, status, reviewer_id, opinion, submitted_at, decided_at, valid_until, legal_person_name, operator_name,
	operator_phone, operator_email, manual_reason, expire_reason, supplement_note, supplemented_at, auto_approved, idem_hash, updated_at,
	face_state, face_certify_id, face_started_at`

type scanner interface{ Scan(dest ...any) error }

func scanRecord(s scanner) (record, error) {
	var r record
	var materials []byte
	err := s.Scan(&r.ID, &r.UserID, &r.Kind, &r.RealName, &r.IDNoTail, &r.IDNoHash, &r.LegalPersonHash, &materials, &r.Provider,
		&r.ProviderRef, &r.ProviderResult, &r.Status, &r.ReviewerID, &r.Opinion, &r.SubmittedAt, &r.DecidedAt, &r.ValidUntil,
		&r.LegalPersonName, &r.OperatorName, &r.OperatorPhone, &r.OperatorEmail, &r.ManualReason, &r.ExpireReason,
		&r.SupplementNote, &r.SupplementedAt, &r.AutoApproved, &r.IdemHash, &r.UpdatedAt, &r.FaceState, &r.FaceCertifyID, &r.FaceStartedAt)
	if err != nil {
		return r, err
	}
	_ = json.Unmarshal(materials, &r.Materials)
	return r, nil
}

// latestRecord 返回用户最近一次提交的记录；没有返回 ok=false。forUpdate 时加行锁。
func latestRecord(ctx context.Context, q db.Querier, userID int64, forUpdate bool) (record, bool, error) {
	sql := `SELECT ` + recordCols + ` FROM identity_verifications WHERE user_id = $1 ORDER BY submitted_at DESC, id DESC LIMIT 1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	r, err := scanRecord(q.QueryRow(ctx, sql, userID))
	if db.IsNoRows(err) {
		return record{}, false, nil
	}
	return r, err == nil, err
}

// activeRecord 返回用户当前生效的实名记录（最近通过的 APPROVED）；没有返回 ok=false。
// 同一主体换证审核中或被驳回时，最新一条不是 APPROVED，但这条仍生效，判断「是否已实名」要看它，不能只看 latestRecord。
func activeRecord(ctx context.Context, q db.Querier, userID int64, forUpdate bool) (record, bool, error) {
	sql := `SELECT ` + recordCols + ` FROM identity_verifications WHERE user_id = $1 AND status = $2
		ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	r, err := scanRecord(q.QueryRow(ctx, sql, userID, enum.KYCApproved))
	if db.IsNoRows(err) {
		return record{}, false, nil
	}
	return r, err == nil, err
}

// effectiveStatus 是对外显示与判断用的实名状态：有生效的 APPROVED 就算已实名，否则取最新一条。
func effectiveStatus(ctx context.Context, q db.Querier, userID int64) (status int16, has bool, err error) {
	if _, ok, err := activeRecord(ctx, q, userID, false); err != nil || ok {
		return enum.KYCApproved, ok, err
	}
	latest, has, err := latestRecord(ctx, q, userID, false)
	return latest.Status, has, err
}

func getRecord(ctx context.Context, q db.Querier, id int64, forUpdate bool) (record, error) {
	sql := `SELECT ` + recordCols + ` FROM identity_verifications WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	return scanRecord(q.QueryRow(ctx, sql, id))
}

// lockUser 锁住用户行，串行化同一用户的实名与卖出能力变更（锁顺序：users → identity_verifications → seller_profiles）。
func lockUser(ctx context.Context, q db.Querier, userID int64) (status int16, err error) {
	err = q.QueryRow(ctx, `SELECT status FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&status)
	return status, err
}

// event 写一条审核时间线。
func event(ctx context.Context, q db.Querier, verificationID int64, action string, from *int16, to int16, actorType int16, actorID int64, opinion string, at time.Time) error {
	var actor, op any
	if actorID != 0 {
		actor = actorID
	}
	if opinion != "" {
		op = opinion
	}
	_, err := q.Exec(ctx, `INSERT INTO identity_verification_events (id, verification_id, action, from_status, to_status, actor_type, actor_id, opinion, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, ids.New(), verificationID, action, from, to, actorType, actor, op, at)
	return err
}

func ptr16(v int16) *int16 { return &v }

// otherApprovedSameSubject 返回是否有其他账号已用同一主体（kind + 证件哈希）通过实名（一个实名主体只绑定一个前台账号）。
func otherApprovedSameSubject(ctx context.Context, q db.Querier, userID int64, kind int16, hash string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity_verifications WHERE kind = $1 AND id_no_hash = $2
		AND status = $3 AND user_id <> $4)`, kind, hash, enum.KYCApproved, userID).Scan(&ok)
	return ok, err
}

// markApproved 把记录置为 APPROVED 并更新 users.kyc_type、kyc_verified_at；同一用户其他 APPROVED 记录（个人升级企业等）置 EXPIRED。
// 调用前记录必须已加锁且为 PENDING。reviewer 为 0 表示系统自动通过。
func markApproved(ctx context.Context, q db.Querier, r record, reviewer int64, opinion string, auto bool, now time.Time) error {
	var rev, op any
	if reviewer != 0 {
		rev = reviewer
	}
	if opinion != "" {
		op = opinion
	}
	if _, err := q.Exec(ctx, `UPDATE identity_verifications SET status = 5, expire_reason = $3, updated_at = $4
		WHERE user_id = $1 AND status = 3 AND id <> $2`, r.UserID, r.ID, ExpireChanged, now); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE identity_verifications SET status = 3, reviewer_id = $2, opinion = $3, decided_at = $4,
		auto_approved = $5, updated_at = $4 WHERE id = $1`, r.ID, rev, op, now, auto); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE users SET kyc_type = $2, kyc_verified_at = $3, updated_at = $3 WHERE id = $1`, r.UserID, r.Kind, now); err != nil {
		return err
	}
	_, err := notify.Send(ctx, q, notify.Message{UserID: r.UserID, Kind: notify.KindKYCApproved, Title: "实名认证已通过",
		Body: "你的" + kindLabel(r.Kind) + "实名认证已通过。", Target: "/account?tab=kyc"})
	return err
}

// expireRecord 把 APPROVED 记录置为 EXPIRED，并清掉 users 上的实名类型、重算 can_sell。
// 在售挂牌在同一事务里强制暂停（asset.PauseSellerListings，pause_reason=seller_frozen）；提交后调用方用
// refreshSellerMarket 即时重算行情。
// note 不为空时附在站内信正文后（抽查撤销时是抽查人写的问题说明）。
func expireRecord(ctx context.Context, q db.Querier, r record, reason string, actorType int16, actorID int64, note string, now time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE identity_verifications SET status = 5, expire_reason = $2, updated_at = $3 WHERE id = $1`,
		r.ID, reason, now); err != nil {
		return err
	}
	if _, err := asset.PauseSellerListings(ctx, q, r.UserID, enum.PauseSellerFrozen); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE users SET kyc_type = 0, kyc_verified_at = NULL, updated_at = $2 WHERE id = $1`, r.UserID, now); err != nil {
		return err
	}
	if err := event(ctx, q, r.ID, "expire", ptr16(enum.KYCApproved), enum.KYCExpired, actorType, actorID, reason, now); err != nil {
		return err
	}
	body := "你的实名信息已变更，新的实名申请审核通过前，卖出能力暂停。"
	switch reason {
	case ExpireIDExpired:
		body = "你的实名证件已过期，请重新认证；重新认证通过前，卖出能力暂停。"
	case ExpireAuditRevoked:
		body = "平台抽查发现你的实名信息与材料不符，实名认证已撤销，请重新认证；重新认证通过前，卖出能力暂停。如有疑问请通过站内信联系平台。"
	}
	if note != "" {
		body += "抽查说明：" + note
	}
	_, err := notify.Send(ctx, q, notify.Message{UserID: r.UserID, Kind: notify.KindKYCExpired, Title: "实名认证已失效",
		Body: body, Target: "/account?tab=kyc"})
	return err
}

func kindLabel(kind int16) string {
	if kind == enum.IdentityEnterprise {
		return "企业"
	}
	return "个人"
}

// refreshSellerMarket 在暂停卖家挂牌的事务提交后即时重算其挂牌涉及模型的行情；失败只记日志，下一轮聚合会补上。
func refreshSellerMarket(ctx context.Context, d *app.Deps, sellerID int64) {
	rows, err := d.DB.Query(ctx, `SELECT DISTINCT model_code FROM listings WHERE seller_id = $1`, sellerID)
	if err != nil {
		return
	}
	var codes []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			codes = append(codes, c)
		}
	}
	rows.Close()
	listingsync.RefreshMarket(ctx, d, codes...)
}
