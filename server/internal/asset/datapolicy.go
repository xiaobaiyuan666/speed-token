package asset

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 挂牌数据政策：卖家上架、修改配置时选填；买家端未填的项显示「未声明」。
//
// 变更规则按「附加提示词承担方式」切换就近处理（changeBearer）：
//   - 草稿、已驳回、验真中、待审核：直接改；
//   - 在售、暂停：对买家更不利的变更（datapolicy.Worse：撤回已声明项、留存变宽或变长、改为用于训练、境内改境外）
//     公示 price_raise_notice_hours（24 小时）后生效，公示期内买家端同时显示「将于 X 起变更为……」，给卖家发站内信；其他变更立即生效；
//     公示期内改回原值即撤销；
//   - 已下架：不能改（重新编辑后提交）。
//
// 数据政策是卖家自报，不触发验真、不进人工审核（平台无法核实，前台文案也不写成平台保证），每次变更写审计。

// effectiveDataPolicy 返回 now 时刻的生效政策、仍在公示中的政策、生效值的更新时间。
func effectiveDataPolicy(l *Listing, now time.Time) (cur, pending *datapolicy.Policy, updatedAt *time.Time) {
	passed := l.DataPolicyEffectiveAt != nil && !l.DataPolicyEffectiveAt.After(now)
	cur, pending = datapolicy.Effective(l.DataPolicyRaw, l.DataPolicyPendingRaw, passed)
	updatedAt = l.DataPolicyUpdatedAt
	if passed {
		updatedAt = l.DataPolicyEffectiveAt
	}
	return cur, pending, updatedAt
}

// fillDataPolicy 填 DTO 的数据政策字段。
func fillDataPolicy(o *ListingDTO, l *Listing, now time.Time) {
	cur, pending, upd := effectiveDataPolicy(l, now)
	o.DataPolicy, o.DataPolicyUpdatedAt = cur, upd
	if pending != nil {
		o.DataPolicyPending, o.DataPolicyEffectiveAt = pending, l.DataPolicyEffectiveAt
	}
}

// parseDataPolicyField 解析请求里的 data_policy：raw 为 nil（没带这个键）返回 set = false。
func parseDataPolicyField(raw json.RawMessage) (p *datapolicy.Policy, set bool, err error) {
	if raw == nil {
		return nil, false, nil
	}
	p, err = datapolicy.Parse(raw)
	if err != nil {
		return nil, true, httpx.BadRequest(err.Error())
	}
	return p, true, nil
}

type dataPolicyResult struct {
	mode        string // direct / scheduled / cancelled / unchanged
	effectiveAt *time.Time
}

// changeDataPolicy 按挂牌状态改数据政策（规则见文件头）。调用方已锁挂牌行。
func changeDataPolicy(ctx context.Context, tx db.Querier, l *Listing, want *datapolicy.Policy, now time.Time, notice time.Duration) (dataPolicyResult, error) {
	var res dataPolicyResult
	cur, pending, upd := effectiveDataPolicy(l, now)
	want = datapolicy.Normalize(want)
	if datapolicy.Equal(cur, want) && pending == nil {
		res.mode = "unchanged"
		return res, nil
	}
	direct := func(mode string) error {
		res.mode = mode
		at := any(now)
		if mode == "cancelled" {
			at = upd // 撤销公示：生效值没变，更新时间不变
		}
		_, err := tx.Exec(ctx, `UPDATE listings SET data_policy = $2, data_policy_pending = NULL, data_policy_effective_at = NULL,
			data_policy_updated_at = $3 WHERE id = $1`, l.ID, datapolicy.Marshal(want), at)
		return err
	}
	switch l.Status {
	case enum.ListingDraft, enum.ListingRejected, enum.ListingVerifying, enum.ListingPendingReview:
		if err := direct("direct"); err != nil {
			return res, err
		}
	case enum.ListingListed, enum.ListingPaused:
		switch {
		case datapolicy.Equal(cur, want): // 公示中改回原值 = 撤销
			if err := direct("cancelled"); err != nil {
				return res, err
			}
		case !datapolicy.Worse(cur, want):
			if err := direct("direct"); err != nil {
				return res, err
			}
		default:
			at := now.Add(notice)
			res.mode, res.effectiveAt = "scheduled", &at
			pend := datapolicy.Marshal(want)
			if pend == nil {
				pend = []byte(`{}`) // 撤回全部声明
			}
			// 先把已到点的旧公示落成生效值（cur 已按 now 计算），再登记新的公示
			if _, err := tx.Exec(ctx, `UPDATE listings SET data_policy = $2, data_policy_updated_at = $3, data_policy_pending = $4,
				data_policy_effective_at = $5 WHERE id = $1`, l.ID, datapolicy.Marshal(cur), upd, pend, at); err != nil {
				return res, err
			}
			body := fmt.Sprintf("挂牌 %s（%s）的数据政策变更将于 %s（北京时间）起生效。这次变更对买家更不利（如撤回已声明的项、留存变宽或变长、改为用于训练、存储地域改为境外），"+
				"公示期内买家端会同时显示当前政策和即将生效的政策。生效前在修改配置里改回原值即可撤销。",
				l.ModelCode, l.ShortCode, at.In(clock.Shanghai).Format("2006-01-02 15:04"))
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: l.SellerID, Kind: notify.KindPriceEffective, Title: "数据政策变更已登记",
				Body: body, Target: "/sell/assets/" + ids.Format(ids.Asset, l.AssetID)}); err != nil {
				return res, err
			}
		}
	default:
		return res, httpx.Conflict("已下架的挂牌不能修改数据政策，请重新编辑后提交")
	}
	before := map[string]any{"data_policy": cur}
	if pending != nil {
		before["data_policy_pending"] = pending
	}
	after := map[string]any{"data_policy": want, "mode": res.mode}
	if res.effectiveAt != nil {
		after["data_policy"], after["data_policy_pending"], after["effective_at"] = cur, want, *res.effectiveAt
	}
	return res, audit.Write(ctx, tx, audit.Entry{Action: "listing.data_policy_change", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, l.ID),
		Before: before, After: after})
}
