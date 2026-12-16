package settlement

import (
	"net/http"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// PayoutHistoryItem 只公开本账户的核验节点。排除操作人、账号、原始渠道报文、备注和审计上下文。
type PayoutHistoryItem struct {
	OccurredAt     time.Time `json:"occurred_at"`
	Event          string    `json:"event"` // created / changed / submitted / review / verified / failed / disabled
	Method         string    `json:"method"`
	ChannelSource  string    `json:"channel_source"`
	ChannelOutcome string    `json:"channel_outcome"`
	TimedOut       bool      `json:"timed_out"`
	Reason         string    `json:"reason"`
}

func (s *Service) handleSellerPayoutHistory(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	return s.payoutHistory(w, r, &uid)
}

func (s *Service) handleAdminPayoutHistory(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	if staff.Role != enum.RoleFinance && staff.Role != enum.RoleSuper {
		return httpx.E(httpx.CodeForbidden, "仅财务或超级管理员可查看")
	}
	return s.payoutHistory(w, r, nil)
}

// 保存时产生的 verify_submit 与新增/修改共用一个节点，设置默认账户不计作重新核验。
const payoutHistoryFilter = ` FROM audit_logs WHERE object_type = 'payout_account' AND object_id = $1
	AND (action IN ('payout_account.create','payout_account.channel_check','payout_account.verify','payout_account.disable')
	  OR (action = 'payout_account.update' AND after->>'info_changed' = 'true')
	  OR (action = 'payout_account.verify_submit' AND (after->>'on_save') IS DISTINCT FROM 'true'))`

func (s *Service) payoutHistory(w http.ResponseWriter, r *http.Request, owner *int64) error {
	id, err := httpx.PathID(r, "id", ids.PayoutAccount)
	if err != nil {
		return err
	}
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var visible bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payout_accounts
		WHERE id = $1 AND ($2::bigint IS NULL OR user_id = $2))`, id, owner).Scan(&visible); err != nil {
		return err
	}
	if !visible {
		return httpx.NotFound("收款账户不存在")
	}

	ext := ids.Format(ids.PayoutAccount, id)
	var total int64
	if err := s.DB.QueryRow(ctx, "SELECT count(*)"+payoutHistoryFilter, ext).Scan(&total); err != nil {
		return err
	}
	// 自动通过时核验依据在 auto_basis 中，转人工时在 channel_check 的 after 中。
	rows, err := s.DB.Query(ctx, `SELECT created_at,
		CASE action WHEN 'payout_account.create' THEN 'created' WHEN 'payout_account.update' THEN 'changed'
			WHEN 'payout_account.channel_check' THEN 'review' WHEN 'payout_account.verify_submit' THEN 'submitted'
			WHEN 'payout_account.disable' THEN 'disabled'
			ELSE CASE after->>'status' WHEN 'failed' THEN 'failed' WHEN 'verified' THEN 'verified' ELSE 'review' END END,
		COALESCE(after->>'method', ''),
		COALESCE(auto_basis->>'channel_source', after->>'channel_source', ''),
		COALESCE(auto_basis->>'provider', after->>'provider', ''),
		COALESCE(auto_basis->>'outcome', after->>'outcome', ''),
		COALESCE(auto_basis->>'channel_summary', after->>'channel_summary', '') = '核验渠道超时',
		CASE WHEN after->>'number_supplied' = 'false' THEN 'number_missing'
			WHEN after->>'holder_matches_subject' = 'false' THEN 'holder_mismatch'
			WHEN after->>'kind_matches_subject' = 'false' THEN 'kind_mismatch'
			WHEN after->'failed_payments' >= to_jsonb($4::bigint) THEN 'repeated_failures'
			ELSE '' END`+payoutHistoryFilter+` ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`,
		ext, page.PageSize, page.Offset(), payoutAutoFailLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	var list []PayoutHistoryItem
	for rows.Next() {
		var item PayoutHistoryItem
		var provider string
		if err := rows.Scan(&item.OccurredAt, &item.Event, &item.Method, &item.ChannelSource, &provider,
			&item.ChannelOutcome, &item.TimedOut, &item.Reason); err != nil {
			return err
		}
		// 旧审计只记录适配器名。只识别已知类型，未知值不能当作银行回执。
		if item.ChannelSource == "" && (provider == "fake" || provider == "unconfigured") {
			item.ChannelSource = provider
		}
		switch item.ChannelSource {
		case "unconfigured", "fake", "provider":
		default:
			item.ChannelSource = ""
		}
		switch item.ChannelOutcome {
		case "matched", "mismatched", "bounced", "unavailable":
		default:
			item.ChannelOutcome = ""
		}
		switch item.Method {
		case "kyc_name_match", "channel", "phone", "voucher", "first_payment":
		default:
			item.Method = ""
		}
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, page))
	return nil
}
