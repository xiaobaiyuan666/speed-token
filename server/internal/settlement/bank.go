package settlement

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 网银批量代发与回单导入（bankfile 包）用的结算申请接口：待付款（APPROVED）的申请进代发文件，单号 = 结算申请号；
// 回单导入后财务核对、一次提交 = 逐笔 MarkPaid（与手工登记同一套校验：卖家现在有风险项的要单独登记并写说明，这里不代填）。

// BankRequest 是一张结算申请的银行配对要点（收款账户取申请里的快照）。
type BankRequest struct {
	ID              int64
	No              string
	SellerID        int64
	Amount          int64
	Status          int16
	PayoutAccountID int64
	Holder, Bank    string
	AccountKind     int16
	AccountTail     string
	AccountEnc      []byte // 快照里的账号密文（只有 worker 能解开）
	AccountHash     string // 当前账户行的哈希；账户改过（尾号不同）时为空
	SellerName      string
	AutoApproved    bool // 系统初审通过的
}

// LoadBankRequests 按条件读结算申请（where 用 r. 前缀，参数从 $1 起）。
func LoadBankRequests(ctx context.Context, q db.Querier, where string, args ...any) ([]*BankRequest, error) {
	rows, err := q.Query(ctx, `SELECT r.id, r.request_no, r.seller_id, r.amount, r.status, r.payout_account_snapshot, r.auto_rule IS NOT NULL
		FROM settlement_requests r WHERE `+where+` ORDER BY r.created_at, r.id`, args...)
	if err != nil {
		return nil, err
	}
	var out []*BankRequest
	for rows.Next() {
		var b BankRequest
		var snap []byte
		if err := rows.Scan(&b.ID, &b.No, &b.SellerID, &b.Amount, &b.Status, &snap, &b.AutoApproved); err != nil {
			rows.Close()
			return nil, err
		}
		var m struct {
			ID     string `json:"payout_account_id"`
			Holder string `json:"holder_name"`
			Bank   string `json:"bank_name"`
			Kind   string `json:"account_kind"`
			Tail   string `json:"account_no_tail"`
			Enc    string `json:"account_no_enc"`
		}
		_ = json.Unmarshal(snap, &m)
		b.PayoutAccountID, _ = ids.Parse(ids.PayoutAccount, m.ID)
		b.Holder, b.Bank, b.AccountTail = m.Holder, m.Bank, m.Tail
		if k, err := enum.ParsePayoutAccountKind(m.Kind); err == nil {
			b.AccountKind = k
		}
		b.AccountEnc, _ = base64.StdEncoding.DecodeString(m.Enc)
		out = append(out, &b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, b := range out {
		if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT account_no_hash FROM payout_accounts WHERE id = $1 AND account_no_tail = $2), ''),
			COALESCE((SELECT real_name FROM identity_verifications WHERE user_id = $3 AND status = $4 ORDER BY decided_at DESC NULLS LAST LIMIT 1), '')`,
			b.PayoutAccountID, b.AccountTail, b.SellerID, enum.KYCApproved).Scan(&b.AccountHash, &b.SellerName); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AccountAAD 是收款账号密文的 AAD（与 sealAccountNo 一致）。
func AccountAAD(payoutAccountID int64) string {
	return "payout_account:" + ids.Format(ids.PayoutAccount, payoutAccountID)
}
