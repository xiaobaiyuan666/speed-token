package procurement

import (
	"context"
	"fmt"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 等级联动（方案 8、9.1、12；卖家等级四档：优选 / 正常 / 观察 / 暂停，取代方案里的五档「信用等级」）：
//
//	未消耗预付上限 × 等级系数（po_grade_cap_factor_ppm：优选 ×2、正常 ×1、观察 ×0.5、暂停 0）——提交审批、追加预付审批、分批预付转下一批都按它重算；
//	「观察」：采购详情 / 列表 / 工作台提示；到期一律不顺延、直接结清（与「暂停」同口径）。不再要求运营写复核意见
//	         （原来提交、追加、顺延三处要「观察」之后的复核意见，等的是同一个人再写一句话；po_grade_reviews 只留历史）；
//	         分批预付的下一批不因观察本身暂停，只按系数重算上限，超出的暂不转待付款（tranche_held_at）；
//	「暂停」：平台采购挂牌暂停（po_supplier，与卖出能力冻结同一原因），采购单标「建议发起终止」，终止仍由超管执行。
//
// 没算过等级的供应商按「正常」。

// 等级小整数（seller_grades.grade）。
const (
	gradePreferred int16 = 1
	gradeNormal    int16 = 2
	gradeWatch     int16 = 3
	gradeSuspended int16 = 4
)

var gradeCode = map[int16]string{gradePreferred: "preferred", gradeNormal: "normal", gradeWatch: "watch", gradeSuspended: "suspended"}

// SupplierGrade 是供应商当前的卖家等级。
type SupplierGrade struct {
	Grade     string     `json:"grade"` // preferred / normal / watch / suspended
	IsNew     bool       `json:"is_new"`
	ChangedAt *time.Time `json:"changed_at"`
	small     int16
}

func supplierGrade(ctx context.Context, q db.Querier, uid int64) (SupplierGrade, error) {
	g := SupplierGrade{Grade: "normal", small: gradeNormal}
	var at time.Time
	err := q.QueryRow(ctx, `SELECT grade, is_new, changed_at FROM seller_grades WHERE seller_id = $1`, uid).Scan(&g.small, &g.IsNew, &at)
	if db.IsNoRows(err) {
		g.IsNew = true
		return g, nil
	}
	if err != nil {
		return g, err
	}
	g.Grade, g.ChangedAt = gradeCode[g.small], &at
	return g, nil
}

// gradeFactorPPM 返回等级对应的预付上限系数（百万分比）。
func gradeFactorPPM(ctx context.Context, st *settings.Store, g SupplierGrade) int64 {
	def := map[string]int64{"preferred": 2_000_000, "normal": 1_000_000, "watch": 500_000, "suspended": 0}
	if st != nil {
		var m map[string]int64
		if err := st.Get(ctx, "po_grade_cap_factor_ppm", &m); err == nil {
			for k, v := range m {
				if v >= 0 {
					def[k] = v
				}
			}
		}
	}
	return def[g.Grade]
}

// applyFactor 把预付上限乘以等级系数。
func applyFactor(capV, ppm int64) int64 {
	if ppm == 1_000_000 {
		return capV
	}
	if ppm <= 0 {
		return 0
	}
	// capV 最大 1e12 量级、ppm 最大 1e7 量级，乘积不溢出 int64
	return capV / 1_000_000 * ppm
}

// suggestTerminate 在采购单上标「建议发起终止」（只标记、写时间线；已标过的不重复）。
func suggestTerminate(ctx context.Context, q db.Querier, p *PO, reason string, now time.Time) error {
	if p.TerminateSuggestedAt != nil {
		return nil
	}
	switch p.Status {
	case enum.POPaying, enum.POGoingLive, enum.POActive, enum.POExhausted:
	default:
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET terminate_suggested_at = $2, terminate_suggest_reason = $3 WHERE id = $1`, p.ID, now, reason); err != nil {
		return err
	}
	p.TerminateSuggestedAt, p.TerminateSuggestReason = &now, &reason
	return event(ctx, q, p.ID, 0, 0, "terminate_suggested", enum.ActorSystem, 0, reason)
}

// GradeInfo 是采购详情、列表上的等级提示。
type GradeInfo struct {
	SupplierGrade SupplierGrade `json:"supplier_grade"`
	CapFactorPPM  int64         `json:"prepay_cap_factor_ppm"`
}

func (s *Service) gradeInfo(ctx context.Context, q db.Querier, p *PO) (GradeInfo, error) {
	g, err := supplierGrade(ctx, q, p.SupplierID)
	if err != nil {
		return GradeInfo{}, err
	}
	return GradeInfo{SupplierGrade: g, CapFactorPPM: gradeFactorPPM(ctx, s.d.Settings, g)}, nil
}

// trancheAllowed（任务）：分批预付转下一批前按当前等级系数重算未消耗预付上限；超出的暂不转待付款，标 tranche_held_at（只记一次时间线），
// 回到上限内后清掉标记。只对有「计划中」批次的分批预付单生效。
func (s *Service) trancheAllowed(ctx context.Context, q db.Querier, p *PO, now time.Time) (bool, error) {
	if p.Terms != enum.POPrepayTranche {
		return true, nil
	}
	var next int64
	err := q.QueryRow(ctx, `SELECT amount FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3 AND (requested_by IS NULL OR approved_at IS NOT NULL)
		ORDER BY batch_no LIMIT 1`, p.ID, enum.POPayPrepay, enum.POPayPlanned).Scan(&next)
	if db.IsNoRows(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	g, err := supplierGrade(ctx, q, p.SupplierID)
	if err != nil {
		return false, err
	}
	items, err := Items(ctx, q, p.ID)
	if err != nil {
		return false, err
	}
	srcs := make([]int64, 0, len(items))
	for _, it := range items {
		srcs = append(srcs, it.SourceListingID)
	}
	capV, _, err := prepayCap(ctx, q, s.d.Settings, srcs, now)
	if err != nil {
		return false, err
	}
	capV = applyFactor(capV, gradeFactorPPM(ctx, s.d.Settings, g))
	other, err := unconsumedPrepay(ctx, q, p.SupplierID, p.ID)
	if err != nil {
		return false, err
	}
	// 本单已付未消耗 + 下一批 + 其他单未消耗
	mine := max(p.PrepayPaid-p.Consumed-p.PayableOffset-p.Refunded-p.Forfeited, 0)
	ok := other+mine+next <= capV
	switch {
	case !ok && p.TrancheHeldAt == nil:
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET tranche_held_at = $2 WHERE id = $1`, p.ID, now); err != nil {
			return false, err
		}
		p.TrancheHeldAt = &now
		return false, event(ctx, q, p.ID, 0, 0, "tranche_held", enum.ActorSystem, 0,
			fmt.Sprintf("供应商等级 %s，按系数重算的未消耗预付上限 ¥%s 不够下一批，暂不转待付款", g.Grade, money.FormatYuan(money.Micros(capV), 2)))
	case ok && p.TrancheHeldAt != nil:
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET tranche_held_at = NULL WHERE id = $1`, p.ID); err != nil {
			return false, err
		}
		p.TrancheHeldAt = nil
	}
	return ok, nil
}
