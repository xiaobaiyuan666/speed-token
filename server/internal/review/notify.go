package review

import (
	"context"
	"strings"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/review/reviewdb"
)

// notifyDecision 与审核结论在同一事务内给卖家发站内信（按结论选择
// review_approved / review_rejected / review_need_more）。点击跳到该挂牌所属的资产详情。
func notifyDecision(ctx context.Context, tx db.Querier, action string, rv *reviewdb.Review, l *asset.Listing, opinion string) error {
	var name string
	if err := tx.QueryRow(ctx, `SELECT name FROM assets WHERE id = $1`, l.AssetID).Scan(&name); err != nil {
		return err
	}
	label := "「" + name + " / " + l.ModelCode + "」"
	opinion = strings.TrimSpace(opinion)
	m := notify.Message{UserID: l.SellerID, Target: "/sell/assets/" + ids.Format(ids.Asset, l.AssetID)}
	switch action {
	case "review.approve":
		m.Kind, m.Title = notify.KindReviewApproved, "上架审核通过"
		if rv.Type == enum.ReviewNew {
			m.Body = "挂牌" + label + "已通过上架审核，正在同步到网关，生效后出现在模型页。"
		} else {
			m.Body = "挂牌" + label + "的变更已通过审核并生效。"
		}
	case "review.reject":
		m.Kind, m.Title = notify.KindReviewRejected, "上架审核未通过"
		if rv.Type == enum.ReviewNew {
			m.Body = "挂牌" + label + "未通过上架审核：" + opinion + "。可修改后重新提交。"
		} else {
			m.Body = "挂牌" + label + "的变更未通过审核：" + opinion + "。原配置继续服务。"
		}
	case "review.request_info":
		m.Kind, m.Title = notify.KindReviewNeedMore, "上架审核需要补充资料"
		m.Body = "挂牌" + label + "需要补充：" + opinion + "。补充后重新提交。"
	default:
		return nil
	}
	_, err := notify.Send(ctx, tx, m)
	return err
}
