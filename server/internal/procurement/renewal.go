package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 续采起草。
//
// 执行中（含已用完暂停）的采购单到期前 po_renewal_lead_days（30）天，系统按原单起草一张续采单草稿：
// 同一供应商、同样的付款方式与预付额、质量与数据条款，有效期从原单到期接着排一个同样长的期（最长一年）；
// 采购行照原单（同一来源挂牌、价格方式与价格、预留量），来源挂牌已不在售或不再满足条件的行跳过并写原因。
// **只起草不提交**：草稿 created_by 为空（系统起草），进统一待办「系统起草的采购单待核对」（po_system_drafts），
// 运营核对后照常提交审批，审批链不变（第 2 节第 7 条，照词元所：准入、签约、审批保留人工）。一单只起草一次（po_renewals）。

var rulePORenewal = automation.Define(automation.Rule{Name: "purchase_order.renewal_draft", Version: 1, Desc: "采购单到期前，系统按原单起草续采单（仅起草，由运营核对后提交审批）。",
	Label: "采购单到期前自动起草续采单"})

// 续采记录结果（po_renewals.outcome）。
const (
	renewalDrafted int16 = 1
	renewalSkipped int16 = 2
)

// RunRenewals 是 procurement.renewal：到期前 lead 天内、还没起草过续采单的执行中采购单逐张起草。返回起草张数。
func (s *Service) RunRenewals(ctx context.Context) (int, error) {
	now := s.now()
	lead := settingInt(ctx, s.d.Settings, "po_renewal_lead_days", 30)
	if lead <= 0 || lead > 180 {
		lead = 30
	}
	rows, err := s.d.DB.Query(ctx, `SELECT p.id FROM purchase_orders p
		WHERE p.status IN ($1, $2) AND p.valid_to > $3 AND p.valid_to <= $4
		  AND NOT EXISTS (SELECT 1 FROM po_renewals r WHERE r.po_id = p.id) ORDER BY p.valid_to LIMIT 50`,
		enum.POActive, enum.POExhausted, now, now.Add(time.Duration(lead)*24*time.Hour))
	if err != nil {
		return 0, err
	}
	var pos []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		pos = append(pos, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range pos {
		var drafted bool
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			var err error
			drafted, err = s.draftRenewal(ctx, tx, id, now)
			return err
		})
		if err != nil {
			s.log().Error("procurement: renewal draft failed", "po", ids.Format(ids.PurchaseOrder, id), "err", err)
			continue
		}
		if drafted {
			n++
		}
	}
	return n, nil
}

func (s *Service) draftRenewal(ctx context.Context, tx pgx.Tx, poID int64, now time.Time) (bool, error) {
	p, err := GetPO(ctx, tx, poID, true)
	if err != nil {
		return false, err
	}
	var done bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_renewals WHERE po_id = $1)`, poID).Scan(&done); err != nil || done {
		return false, err
	}
	if p.Status != enum.POActive && p.Status != enum.POExhausted {
		return false, nil
	}
	items, err := Items(ctx, tx, poID)
	if err != nil {
		return false, err
	}
	dur := p.ValidTo.Sub(p.ValidFrom)
	if dur <= 0 || dur > 366*24*time.Hour {
		dur = p.ValidTo.AddDate(1, 0, 0).Sub(p.ValidTo)
	}
	typ, terms, unused := enum.SupplierType(p.SupplierType), enum.POPaymentTerms(p.Terms), enum.POUnusedPolicy(p.UnusedPolicy)
	trig := p.TrancheTriggerPPM
	in := POInput{SupplierID: ids.Format(ids.User, p.SupplierID), SupplierType: &typ, PaymentTerms: &terms, PrepayTotalMicros: p.PrepayTotal,
		TrancheAmount: p.TrancheAmount, TrancheTriggerPPM: &trig, LowBalanceAlert: p.LowBalanceAlert, ValidFrom: p.ValidTo, ValidTo: p.ValidTo.Add(dur),
		UnusedPolicy: &unused, OverageAllowed: p.OverageAllowed, QualityTerms: p.QualityTerms, QualityRules: p.QualityRules, DataTerms: p.DataTerms,
		Remark: fmt.Sprintf("续采：采购单 %s 将于 %s 到期，系统按原单起草，待运营核对价格与条款；同一资产 × 模型同一时间只能挂一张采购单，原单关闭后提交审批", p.No, p.ValidTo.In(clock.Shanghai).Format(time.DateOnly))}
	if p.ExtendDays > 0 {
		ed := p.ExtendDays
		in.ExtendDays = &ed
	}
	if len(in.DataTerms) == 0 {
		in.DataTerms = json.RawMessage(`{}`)
	}
	if p.Terms == enum.POPostpay {
		in.PrepayTotalMicros, in.TrancheAmount = 0, nil
	}
	var skipped []AppPOSkip
	for i, it := range items {
		x := ItemInput{SourceListingID: ids.Format(ids.Listing, it.SourceListingID), ReservedRPM: it.ReservedRPM, ReservedTPM: it.ReservedTPM,
			Exclusive: it.Exclusive, SaleFloorOverride: it.SaleFloorOverride}
		if it.PriceMode == 2 && it.DiscountPPM != nil {
			x.PriceMode, x.DiscountPPM = "ref_discount", it.DiscountPPM
		} else {
			cr, cw := int64(it.Cost.CacheRead), int64(it.Cost.CacheWrite)
			x.PriceMode, x.CostIn, x.CostOut, x.CostCacheRead, x.CostCacheWrite = "fixed", int64(it.Cost.In), int64(it.Cost.Out), &cr, &cw
		}
		scr, scw := int64(it.Sale.CacheRead), int64(it.Sale.CacheWrite)
		x.SaleIn, x.SaleOut, x.SaleCacheRead, x.SaleCacheWrite = int64(it.Sale.In), int64(it.Sale.Out), &scr, &scw
		// 逐行先核一遍（来源挂牌仍在售、验真通过、限速够），不满足的跳过并写原因；整单最后再按提交时的规则核一次
		one := in
		one.Items = []ItemInput{x}
		err := one.normalize(now)
		if err == nil {
			err = resolveItems(ctx, tx, p.SupplierID, one.Items, now)
		}
		if err != nil {
			he := httpx.AsError(err)
			if he.Code == httpx.CodeInternal {
				return false, err
			}
			skipped = append(skipped, AppPOSkip{Line: i, Model: it.ModelCode, Reason: he.Message})
			continue
		}
		in.Items = append(in.Items, x)
	}
	record := func(outcome int16, draft any, note string) error {
		b, _ := json.Marshal(nonNilSkips(skipped))
		_, err := tx.Exec(ctx, `INSERT INTO po_renewals (po_id, draft_po_id, outcome, skipped, note, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			poID, draft, outcome, b, note, now)
		return err
	}
	act := automation.Action{Rule: rulePORenewal, ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, poID), UserID: p.SupplierID,
		AuditAction: "purchase_order.renewal_draft",
		Basis:       map[string]any{"valid_to": p.ValidTo, "lead_days": settingInt(ctx, s.d.Settings, "po_renewal_lead_days", 30), "items": len(items), "skipped": len(skipped)}}
	if len(in.Items) == 0 {
		note := "原单的采购行都不能续（来源挂牌不在售或不满足条件），没有起草"
		if len(skipped) > 0 {
			note += "：" + skipped[0].Reason
		}
		if err := record(renewalSkipped, nil, note); err != nil {
			return false, err
		}
		act.After = map[string]any{"drafted": false, "note": note}
		_, err := automation.Done(ctx, tx, act, now)
		return false, err
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT po_renewal`); err != nil {
		return false, err
	}
	draftID, err := s.createDraft(ctx, tx, staff{}, &in, enum.POSourceExistingSeller, 0, "续采："+p.No+" 到期前系统起草，待运营核对后提交审批")
	if err != nil {
		he := httpx.AsError(mapErr(err))
		if he.Code == httpx.CodeInternal {
			return false, err
		}
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT po_renewal`); err != nil {
			return false, err
		}
		note := "没能起草续采单：" + he.Message
		if err := record(renewalSkipped, nil, note); err != nil {
			return false, err
		}
		act.After = map[string]any{"drafted": false, "note": note}
		_, err := automation.Done(ctx, tx, act, now)
		return false, err
	}
	if err := record(renewalDrafted, draftID, ""); err != nil {
		return false, err
	}
	if err := event(ctx, tx, poID, p.Status, p.Status, "renewal_drafted", enum.ActorSystem, 0,
		"到期前系统起草续采单 "+ids.Format(ids.PurchaseOrder, draftID)+"（待运营核对后提交审批）"); err != nil {
		return false, err
	}
	act.After = map[string]any{"drafted": true, "draft_po_id": ids.Format(ids.PurchaseOrder, draftID), "skipped": nonNilSkips(skipped)}
	_, err = automation.Done(ctx, tx, act, now)
	return err == nil, err
}

func nonNilSkips(s []AppPOSkip) []AppPOSkip {
	if s == nil {
		return []AppPOSkip{}
	}
	return s
}
