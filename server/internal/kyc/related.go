package kyc

import (
	"context"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 关联检查：自动比对实名证件号哈希、法定代表人证件号哈希、收款账户哈希、付款账户哈希；
// 设备指纹、登录与调用 IP 只列出留存数据供人工参考，不算命中。命中不阻止人工通过，但个人实名不再自动通过（转人工）。
// 命中关系写进 related_party_links 由 risk 模块负责（README 跨模块需求），这里只读不写。

// RelatedHit 是一条关联命中。
type RelatedHit struct {
	Kind       string       `json:"kind"` // identity / legal_person / payout_account / pay_account
	UserID     string       `json:"user_id"`
	KYCType    enum.KYCType `json:"user_kyc_type"`
	HasListed  bool         `json:"has_listed"`
	Detail     string       `json:"detail"`
	OtherState *string      `json:"other_kyc_status"`
}

// ReferenceSignal 是只供参考的留存信号：与多少个其他账号共用。
type ReferenceSignal struct {
	Kind       enum.SignalKind `json:"kind"`
	OtherUsers int64           `json:"other_users"`
}

var hitDetail = map[string]string{
	"identity":       "证件号（或统一社会信用代码）与该账号的实名记录相同",
	"legal_person":   "法定代表人证件号与该账号的实名主体或法定代表人相同",
	"payout_account": "收款账户与该账号的收款账户相同",
	"pay_account":    "充值付款账户与该账号相同",
}

// relatedHits 计算一条实名记录对应主体与其他账号的关联命中（同一账号同一类只出现一次）。
func relatedHits(ctx context.Context, q db.Querier, userID int64, idHash string, legalHash *string) ([]RelatedHit, error) {
	rows, err := q.Query(ctx, `
		WITH hits AS (
		  SELECT 'identity' AS k, iv.user_id, iv.status FROM identity_verifications iv
		   WHERE iv.user_id <> $1 AND iv.id_no_hash = $2 AND iv.status IN (1, 2, 3)
		  UNION ALL
		  SELECT 'legal_person', iv.user_id, iv.status FROM identity_verifications iv
		   WHERE iv.user_id <> $1 AND iv.status IN (1, 2, 3)
		     AND (iv.legal_person_hash = $2 OR ($3::text IS NOT NULL AND (iv.legal_person_hash = $3 OR iv.id_no_hash = $3)))
		  UNION ALL
		  SELECT 'payout_account', pa.user_id, NULL FROM payout_accounts pa
		   WHERE pa.user_id <> $1 AND pa.account_no_hash IN (SELECT account_no_hash FROM payout_accounts WHERE user_id = $1)
		  UNION ALL
		  SELECT 'pay_account', s.user_id, NULL FROM identity_signals s
		   WHERE s.user_id <> $1 AND s.kind = $4 AND s.value_hash IN (SELECT value_hash FROM identity_signals WHERE user_id = $1 AND kind = $4)
		)
		SELECT DISTINCT ON (h.k, h.user_id) h.k, h.user_id, h.status, u.kyc_type,
		       EXISTS (SELECT 1 FROM listings l WHERE l.seller_id = h.user_id AND l.status = $5)
		  FROM hits h JOIN users u ON u.id = h.user_id
		 ORDER BY h.k, h.user_id, h.status DESC NULLS LAST
		 LIMIT 50`, userID, idHash, legalHash, enum.SignalPayAccount, enum.ListingListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RelatedHit{}
	for rows.Next() {
		var h RelatedHit
		var uid int64
		var st *int16
		var kt int16
		if err := rows.Scan(&h.Kind, &uid, &st, &kt, &h.HasListed); err != nil {
			return nil, err
		}
		h.UserID, h.KYCType, h.Detail = ids.Format(ids.User, uid), enum.KYCType(kt), hitDetail[h.Kind]
		if st != nil {
			c := enum.KYCStatus(*st).Code()
			h.OtherState = &c
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// referenceSignals 列出设备、登录 IP、调用 IP 与其他账号共用的情况（只供参考）。
func referenceSignals(ctx context.Context, q db.Querier, userID int64) ([]ReferenceSignal, error) {
	rows, err := q.Query(ctx, `SELECT s.kind, count(DISTINCT o.user_id) FROM identity_signals s
		JOIN identity_signals o ON o.kind = s.kind AND o.value_hash = s.value_hash AND o.user_id <> s.user_id
		WHERE s.user_id = $1 AND s.kind = ANY($2) GROUP BY s.kind ORDER BY s.kind`,
		userID, []int16{enum.SignalDevice, enum.SignalLoginIP, enum.SignalCallIP})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReferenceSignal{}
	for rows.Next() {
		var s ReferenceSignal
		var k int16
		if err := rows.Scan(&k, &s.OtherUsers); err != nil {
			return nil, err
		}
		s.Kind = enum.SignalKind(k)
		out = append(out, s)
	}
	return out, rows.Err()
}
