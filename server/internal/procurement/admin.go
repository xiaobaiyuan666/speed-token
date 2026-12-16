package procurement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// Service 是采购模块的处理函数集合。
type Service struct{ d *app.Deps }

// New 创建 Service。
func New(d *app.Deps) *Service { return &Service{d: d} }

func (s *Service) now() time.Time {
	if s.d != nil && s.d.Clock != nil {
		return s.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

type staff struct {
	ID   int64
	Role int16
}

func staffOf(r *http.Request) (staff, error) {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return staff{}, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return staff{ID: ss.SubjectID, Role: ss.Role}, nil
}

// mapErr 把领域错误转成 HTTP 错误。
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotFound):
		return httpx.NotFound("采购单不存在")
	case errors.Is(err, ErrBadTransition):
		return httpx.Conflict(err.Error())
	case errors.Is(err, ErrOverlap):
		return httpx.Conflict("采购明细里的资产 × 模型已挂在另一张生效中的采购单上（前一张关闭后才能再发起）")
	case errors.Is(err, ErrNoPlatformSeller):
		return httpx.Conflict(err.Error())
	}
	return err
}

// ---- 新建、修改、删除草稿 ----

// insertItems 写采购行（草稿）。
func insertItems(ctx context.Context, q db.Querier, poID int64, items []ItemInput) error {
	for _, it := range items {
		mode := it.mode
		if mode == 0 {
			mode = PriceFixed
		}
		var disc, ri, ro, rcr, rcw any
		if mode == PriceRefDiscount && it.ref != nil && it.DiscountPPM != nil {
			disc, ri, ro, rcr, rcw = *it.DiscountPPM, int64(it.ref.In), int64(it.ref.Out), int64(it.ref.CacheRead), int64(it.ref.CacheWrite)
		}
		if _, err := q.Exec(ctx, `INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read,
			cost_cache_write, sale_in, sale_out, sale_cache_read, sale_cache_write, sale_floor_override, reserved_rpm, reserved_tpm, exclusive,
			price_mode, discount_ppm, ref_in, ref_out, ref_cache_read, ref_cache_write)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)`, ids.New(), poID, it.assetID, it.model, it.sourceID,
			int64(it.cost.In), int64(it.cost.Out), int64(it.cost.CacheRead), int64(it.cost.CacheWrite),
			int64(it.sale.In), int64(it.sale.Out), int64(it.sale.CacheRead), int64(it.sale.CacheWrite),
			it.SaleFloorOverride, it.ReservedRPM, it.ReservedTPM, it.Exclusive, mode, disc, ri, ro, rcr, rcw); err != nil {
			if db.IsUniqueViolation(err, "") {
				return httpx.BadRequest("同一资产 × 模型在采购明细里重复")
			}
			return err
		}
	}
	return nil
}

func (s *Service) prepare(ctx context.Context, q db.Querier, in *POInput) error {
	if err := in.normalize(s.now()); err != nil {
		return err
	}
	rules, err := parseRules(ctx, s.d.Settings, in.QualityRules)
	if err != nil {
		return err
	}
	in.rules = rules
	if err := checkSupplier(ctx, q, in.supplierID); err != nil {
		return err
	}
	return resolveItems(ctx, q, in.supplierID, in.Items, s.now())
}

func (in *POInput) trigger() int64 { return or(in.TrancheTriggerPPM, 800_000) }
func (in *POInput) extendDays() int {
	if in.ExtendDays == nil {
		return 30
	}
	return *in.ExtendDays
}

// POST /api/admin/purchase-orders（运营）
func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	var in POInput
	if err := httpx.ReadJSON(w, r, &in, 256<<10); err != nil {
		return err
	}
	ctx := r.Context()
	var id int64
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		id, err = s.createDraft(ctx, tx, st, &in, enum.POSourceExistingSeller, 0, "")
		return err
	})
	if err != nil {
		return mapErr(err)
	}
	return s.writeDetail(w, r, id, true)
}

// createDraft 校验并写一张采购单草稿（运营在工作台发起，或由供应商入驻申请生成：source = onboarded、appID 为申请）。
func (s *Service) createDraft(ctx context.Context, tx pgx.Tx, st staff, in *POInput, source int16, appID int64, note string) (int64, error) {
	if err := s.prepare(ctx, tx, in); err != nil {
		return 0, err
	}
	var app any
	if appID != 0 {
		app = appID
	}
	id := ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO purchase_orders (id, po_no, supplier_id, source, supplier_type, status, payment_terms, prepay_total,
		tranche_amount, tranche_trigger_ppm, low_balance_alert, valid_from, valid_to, unused_policy, extend_days, overage_allowed,
		quality_terms, data_terms, remark, created_by, quality_rules, supplier_app_id) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)`,
		id, ids.NewNo("PO"), in.supplierID, source, in.typ, enum.PODraft, in.terms, in.PrepayTotalMicros,
		in.TrancheAmount, in.trigger(), in.LowBalanceAlert, in.ValidFrom, in.ValidTo, in.unused, in.extendDays(), in.OverageAllowed,
		in.QualityTerms, []byte(in.DataTerms), in.Remark, nullStaff(st.ID), in.rulesJSON(), app); err != nil {
		return 0, err
	}
	if err := insertItems(ctx, tx, id, in.Items); err != nil {
		return 0, err
	}
	actorType := enum.ActorStaff
	if st.ID == 0 {
		actorType = enum.ActorSystem // 系统起草
	}
	if err := event(ctx, tx, id, 0, enum.PODraft, "created", actorType, st.ID, note); err != nil {
		return 0, err
	}
	after := auditPO(in)
	if appID != 0 {
		after["supplier_app_id"] = ids.Format(ids.SupplierApp, appID)
	}
	var at int16
	if st.ID == 0 {
		at = enum.ActorSystem // 系统起草：不能记成当时在复核入驻申请的员工
	}
	return id, audit.Write(ctx, tx, audit.Entry{ActorType: at, Action: "purchase_order.create", ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, id),
		After: after})
}

// nullStaff：0 = 系统，写 NULL。
func nullStaff(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func (in *POInput) rulesJSON() []byte {
	b, _ := json.Marshal(in.rules)
	return b
}

func auditPO(in *POInput) map[string]any {
	items := make([]map[string]any, 0, len(in.Items))
	for _, it := range in.Items {
		items = append(items, map[string]any{"source_listing_id": it.SourceListingID, "model_code": it.model, "cost": p4(it.cost), "sale": p4(it.sale),
			"price_mode": it.PriceMode, "discount_ppm": it.DiscountPPM,
			"reserved_rpm": it.ReservedRPM, "reserved_tpm": it.ReservedTPM, "exclusive": it.Exclusive, "sale_floor_override": it.SaleFloorOverride})
	}
	return map[string]any{"supplier_id": in.SupplierID, "payment_terms": enum.POPaymentTerms(in.terms), "prepay_total_micros": in.PrepayTotalMicros,
		"tranche_amount_micros": in.TrancheAmount, "valid_from": in.ValidFrom, "valid_to": in.ValidTo, "unused_policy": enum.POUnusedPolicy(in.unused),
		"overage_allowed": in.OverageAllowed, "quality_rules": in.rules, "items": items}
}

// PUT /api/admin/purchase-orders/{id}（运营；只有草稿可改，整单替换）
func (s *Service) handleUpdate(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	var in POInput
	if err := httpx.ReadJSON(w, r, &in, 256<<10); err != nil {
		return err
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := GetPO(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if p.Status != enum.PODraft {
			return httpx.Conflict("只有草稿可以修改")
		}
		if err := s.prepare(ctx, tx, &in); err != nil {
			return err
		}
		// 换了供应商的草稿不再算「由入驻申请生成」
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET supplier_app_id = CASE WHEN supplier_id = $2 THEN supplier_app_id END,
			source = CASE WHEN supplier_id = $2 THEN source ELSE 1 END, supplier_id = $2, supplier_type = $3, payment_terms = $4, prepay_total = $5,
			tranche_amount = $6, tranche_trigger_ppm = $7, low_balance_alert = $8, valid_from = $9, valid_to = $10, unused_policy = $11, extend_days = $12,
			overage_allowed = $13, quality_terms = $14, data_terms = $15, remark = $16, quality_rules = $17, version = version + 1 WHERE id = $1`,
			id, in.supplierID, in.typ, in.terms, in.PrepayTotalMicros, in.TrancheAmount, in.trigger(), in.LowBalanceAlert, in.ValidFrom, in.ValidTo,
			in.unused, in.extendDays(), in.OverageAllowed, in.QualityTerms, []byte(in.DataTerms), in.Remark, in.rulesJSON()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM purchase_order_items WHERE po_id = $1`, id); err != nil {
			return err
		}
		if err := insertItems(ctx, tx, id, in.Items); err != nil {
			return err
		}
		if err := event(ctx, tx, id, 0, 0, "updated", enum.ActorStaff, st.ID, ""); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "purchase_order.update", ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, id), After: auditPO(&in)})
	})
	if err != nil {
		return mapErr(err)
	}
	return s.writeDetail(w, r, id, true)
}

// DELETE /api/admin/purchase-orders/{id}（运营；只删从未提交过的草稿）
func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := GetPO(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if p.Status != enum.PODraft || p.SubmittedAt != nil {
			return httpx.Conflict("只有从未提交过的草稿可以删除；提交过的请取消")
		}
		for _, sql := range []string{`DELETE FROM po_events WHERE po_id = $1`, `DELETE FROM purchase_order_items WHERE po_id = $1`, `DELETE FROM purchase_orders WHERE id = $1`} {
			if _, err := tx.Exec(ctx, sql, id); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "purchase_order.delete", ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, id),
			Before: map[string]any{"po_no": p.No}})
	})
	if err != nil {
		return mapErr(err)
	}
	httpx.OK(w, map[string]any{"id": ids.Format(ids.PurchaseOrder, id), "deleted": true})
	return nil
}

// ---- 审批：运营提交 → 财务复核 →（超阈值或有售价下限豁免）超管审批 ----
//
// 单管理员模式（approval.OneStep）下提交即发出——硬校验全在提交时做，通过后同一事务里记复核人（需超管的再记审批人）为提交人、
// 快照收款账户、进入待供应商确认并通知供应商，审计另记 approval.one_step。命中关联或带售价下限豁免时 note 至少 5 个字（写进时间线）。
// 退回草稿的途径是供应商拒签或运营撤回（cancel）。多人模式照旧走复核 / 审批两步。
//
// 系统预检原来给复核 / 审批人看；单管理员模式下没有这一步，黄 / 红项改在提交时列出、要求勾选「已知悉」（confirm=true），
// 已勾选的项写进时间线（precheck_acked），谁在什么时候知道什么有据可查。红项后端照样硬拦截，勾选只是确认已看见。

type submitReq struct {
	Note    string `json:"note"`    // 提交说明；命中关联或有售价下限豁免时必填（至少 5 个字）
	Confirm bool   `json:"confirm"` // 单管理员模式：系统预检有黄 / 红项时，发起人已勾选「已知悉」
}

// POST /api/admin/purchase-orders/{id}/submit（运营；请求体可空）
func (s *Service) handleSubmit(w http.ResponseWriter, r *http.Request) error {
	var req submitReq
	if r.ContentLength > 0 {
		if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
			return err
		}
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if p.Status != enum.PODraft {
			return "", httpx.Conflict("只有草稿可以提交")
		}
		if err := checkSupplier(ctx, tx, p.SupplierID); err != nil {
			return "", err
		}
		items, err := Items(ctx, tx, p.ID)
		if err != nil {
			return "", err
		}
		srcs := make([]int64, 0, len(items))
		in := make([]ItemInput, 0, len(items))
		for _, it := range items {
			srcs = append(srcs, it.SourceListingID)
			x := ItemInput{SourceListingID: ids.Format(ids.Listing, it.SourceListingID), sourceID: it.SourceListingID, cost: it.Cost, sale: it.Sale,
				SaleFloorOverride: it.SaleFloorOverride, ReservedRPM: it.ReservedRPM, ReservedTPM: it.ReservedTPM, Exclusive: it.Exclusive, mode: it.PriceMode}
			if it.PriceMode == PriceRefDiscount {
				x.DiscountPPM = it.DiscountPPM
			}
			in = append(in, x)
		}
		if err := resolveItems(ctx, tx, p.SupplierID, in, now); err != nil {
			return "", err
		}
		// 参考价折扣：以提交时的参考价锁定为采购价快照，之后参考价变动不影响这张单
		for i, it := range items {
			x := in[i]
			if it.PriceMode != PriceRefDiscount || x.ref == nil {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase_order_items SET cost_in = $2, cost_out = $3, cost_cache_read = $4, cost_cache_write = $5,
				ref_in = $6, ref_out = $7, ref_cache_read = $8, ref_cache_write = $9, ref_locked_at = $10 WHERE id = $1`, it.ID,
				int64(x.cost.In), int64(x.cost.Out), int64(x.cost.CacheRead), int64(x.cost.CacheWrite),
				int64(x.ref.In), int64(x.ref.Out), int64(x.ref.CacheRead), int64(x.ref.CacheWrite), now); err != nil {
				return "", err
			}
			it.Cost = x.cost
		}
		// 等级联动：预付上限按等级系数（「观察」不再要求复核意见）
		g, err := supplierGrade(ctx, tx, p.SupplierID)
		if err != nil {
			return "", err
		}
		if g.small == gradeSuspended {
			// 暂停的供应商不能再下新单（后付单没有预付上限挡着，原来照样能提交）
			return "", httpx.E(httpx.CodeConflict, "供应商卖家等级为「暂停」，不能提交新的采购单")
		}
		if !p.ValidTo.After(now) {
			return "", httpx.BadRequest("有效期结束时间已过")
		}
		if err := hasPayoutAccount(ctx, tx, p.SupplierID); err != nil {
			return "", err
		}
		if p.Prepay() {
			capV, daily, err := prepayCap(ctx, tx, s.d.Settings, srcs, now)
			if err != nil {
				return "", err
			}
			factor := gradeFactorPPM(ctx, s.d.Settings, g)
			capV = applyFactor(capV, factor)
			other, err := unconsumedPrepay(ctx, tx, p.SupplierID, p.ID)
			if err != nil {
				return "", err
			}
			if other+p.PrepayTotal > capV {
				basis := "近 30 天这些挂牌没有成交，按新供应商首单上限"
				if daily > 0 {
					basis = fmt.Sprintf("近 30 天日均成交 ¥%s", money.FormatYuan(money.Micros(daily), 2))
				}
				return "", httpx.BadRequest(fmt.Sprintf("超过该供应商的未消耗预付上限 ¥%s（%s；卖家等级 %s 系数 ×%.1f；其他生效采购单未消耗 ¥%s）；可降低预付总额或改为后付月结",
					money.FormatYuan(money.Micros(capV), 2), basis, g.Grade, float64(factor)/1e6, money.FormatYuan(money.Micros(other), 2)))
			}
		}
		dep, depReason, err := depositRequired(ctx, tx, s.d.Settings, p, items)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET deposit_required = $2 WHERE id = $1`, p.ID, dep); err != nil {
			return "", err
		}
		p.DepositRequired = dep
		if dep > 0 {
			if err := event(ctx, tx, p.ID, 0, 0, "deposit_required", enum.ActorSystem, 0,
				fmt.Sprintf("%s，要求履约保证金 ¥%s", depReason, money.FormatYuan(money.Micros(dep), 2))); err != nil {
				return "", err
			}
		}
		needs := p.PrepayTotal > settingInt(ctx, s.d.Settings, "po_review_threshold", 50_000_000_000)
		override := false
		for _, it := range items {
			override = override || it.SaleFloorOverride
		}
		needs = needs || override
		// 供应商与发起运营人员（或其关联方）在同一关联账户组 → 强制超管审批
		related, note, err := checkRelatedOnSubmit(ctx, tx, s.d.Hasher, p, st.ID, now)
		if err != nil {
			return "", err
		}
		if related {
			needs = true
			if err := event(ctx, tx, p.ID, 0, 0, "related_hit", enum.ActorSystem, 0, note); err != nil {
				return "", err
			}
		}
		oneStep := approval.OneStep(ctx, tx)
		subNote := strings.TrimSpace(req.Note)
		if oneStep && (related || override) && len([]rune(subNote)) < 5 {
			why := "这张单有售价下限豁免"
			if related {
				why = "这张单的供应商与发起人存在关联关系"
			}
			return "", httpx.BadRequest(why + "，提交说明必填（至少 5 个字，写明为什么仍向他采购）")
		}
		if oneStep {
			// 预检的黄 / 红项在提交时列出来，勾选「已知悉」才能发出（红项上面的硬校验已经拦过；这里保证发起人看见过）
			c, err := s.precheck(ctx, tx, p, st, now)
			if err != nil {
				return "", err
			}
			var warn []string
			for _, it := range c.Items {
				if it.Status == CheckWarn || it.Status == CheckFail {
					warn = append(warn, it.Label+"："+it.Detail)
				}
			}
			if len(warn) > 0 {
				if !req.Confirm {
					return "", httpx.E(httpx.CodeConflict,
						"系统预检有需要先核对的项，核对并勾选「已知悉」后才能提交（提交即发给供应商）："+strings.Join(warn, "；"))
				}
				if err := event(ctx, tx, p.ID, 0, 0, "precheck_acked", enum.ActorStaff, st.ID, strings.Join(warn, "；")); err != nil {
					return "", err
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET submitted_at = $2, needs_super = $3, reviewed_by = NULL, reviewed_at = NULL,
			approved_by = NULL, approved_at = NULL, return_reason = NULL WHERE id = $1`, p.ID, now, needs); err != nil {
			return "", err
		}
		if err := moveStatus(ctx, tx, p, enum.POApproving, "submitted", enum.ActorStaff, st.ID, subNote, now); err != nil {
			return "", err
		}
		if !oneStep {
			return "purchase_order.submit", nil
		}
		// 提交即发出（复核、需超管的审批都记提交人）
		var ab, at any
		if needs {
			ab, at = st.ID, now
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET reviewed_by = $2, reviewed_at = $3, approved_by = $4, approved_at = $5 WHERE id = $1`,
			p.ID, st.ID, now, ab, at); err != nil {
			return "", err
		}
		rb := st.ID
		p.ReviewedBy = &rb
		if related || override {
			kind := "override_note"
			if related {
				kind = "related_note"
			}
			if err := event(ctx, tx, p.ID, 0, 0, kind, enum.ActorStaff, st.ID, subNote); err != nil {
				return "", err
			}
		}
		if err := s.toSupplier(ctx, tx, p, st, now, ""); err != nil {
			return "", err
		}
		rule := "purchase_order.review"
		if needs {
			rule = "purchase_order.approve"
		}
		return "purchase_order.submit", approval.RecordOneStep(ctx, tx, rule, "purchase_order", ids.Format(ids.PurchaseOrder, p.ID))
	})
}

func hasPayoutAccount(ctx context.Context, q db.Querier, supplierID int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payout_accounts WHERE user_id = $1 AND account_kind = 1 AND status = 2)`, supplierID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return httpx.BadRequest("供应商还没有已验证的对公收款账户（预付款、应付款只打到已验证的对公账户）")
	}
	return nil
}

// snapshotPayout 取供应商已验证的对公收款账户（默认账户优先）作为付款依据（不含完整账号）。
func snapshotPayout(ctx context.Context, q db.Querier, p *PO) error {
	var id int64
	var holder, bank, tail string
	err := q.QueryRow(ctx, `SELECT id, holder_name, bank_name, account_no_tail FROM payout_accounts WHERE user_id = $1 AND account_kind = 1 AND status = 2
		ORDER BY is_default DESC, verified_at DESC NULLS LAST LIMIT 1`, p.SupplierID).Scan(&id, &holder, &bank, &tail)
	if db.IsNoRows(err) {
		return httpx.Conflict("供应商没有已验证的对公收款账户")
	}
	if err != nil {
		return err
	}
	snap, _ := json.Marshal(map[string]any{"payout_account_id": ids.Format(ids.PayoutAccount, id), "holder_name": holder, "bank_name": bank, "account_no_tail": tail})
	_, err = q.Exec(ctx, `UPDATE purchase_orders SET payout_account_id = $2, payout_snapshot = $3 WHERE id = $1`, p.ID, id, snap)
	return err
}

type decideReq struct {
	Approve bool   `json:"approve"`
	Note    string `json:"note"`
}

// toSupplier 审批全部通过：进入待供应商确认（7 天期限）并通知供应商。
func (s *Service) toSupplier(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time, note string) error {
	if err := snapshotPayout(ctx, tx, p); err != nil {
		return err
	}
	days := settingInt(ctx, s.d.Settings, "po_confirm_timeout_days", 7)
	dl := now.Add(time.Duration(days) * 24 * time.Hour)
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET confirm_deadline = $2 WHERE id = $1`, p.ID, dl); err != nil {
		return err
	}
	if err := moveStatus(ctx, tx, p, enum.POSupplierConfirming, "approved", enum.ActorStaff, st.ID, note, now); err != nil {
		return err
	}
	_, err := notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOToConfirm, Title: "收到平台采购单，待你确认",
		Body: fmt.Sprintf("平台向你发起采购单 %s，请在 %s 前到卖家中心「平台采购单」逐行核对采购价、预留容量与条款，签署或拒绝。", p.No,
			dl.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")), Target: poTarget(p)})
	return err
}

// POST /api/admin/purchase-orders/{id}/review（财务复核；approve=false 退回草稿）
func (s *Service) handleReview(w http.ResponseWriter, r *http.Request) error {
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if p.Status != enum.POApproving || p.ReviewedBy != nil {
			return "", httpx.Conflict("只有待财务复核的采购单可以复核")
		}
		if st.ID == p.CreatedBy {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "purchase_order.review", "purchase_order", ids.Format(ids.PurchaseOrder, p.ID)); err != nil {
				return "", err
			}
		}
		if drafted, err := draftedBy(ctx, tx, p.ID, st.ID); err != nil {
			return "", err
		} else if drafted && st.ID != p.CreatedBy {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是本采购单的起草或提交人"), "purchase_order.review_drafter", "purchase_order", ids.Format(ids.PurchaseOrder, p.ID)); err != nil {
				return "", err
			}
		}
		if rel, _, err := relatedCheck(ctx, tx, s.d.Hasher, p, st.ID, nil, "财务复核", now); err != nil {
			return "", err
		} else if rel {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "您与供应商存在关联关系，须回避，请由其他人员处理"), "purchase_order.related_recusal", "purchase_order", ids.Format(ids.PurchaseOrder, p.ID)); err != nil {
				return "", err
			}
		}
		if !req.Approve {
			return "purchase_order.return", s.returnDraft(ctx, tx, p, st, req.Note, now)
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET reviewed_by = $2, reviewed_at = $3 WHERE id = $1`, p.ID, st.ID, now); err != nil {
			return "", err
		}
		rb := st.ID
		p.ReviewedBy = &rb
		if p.NeedsSuper {
			return "purchase_order.review", event(ctx, tx, p.ID, 0, 0, "reviewed", enum.ActorStaff, st.ID, "财务复核通过，待超管审批："+req.Note)
		}
		if err := event(ctx, tx, p.ID, 0, 0, "reviewed", enum.ActorStaff, st.ID, req.Note); err != nil {
			return "", err
		}
		return "purchase_order.review", s.toSupplier(ctx, tx, p, st, now, "")
	})
}

// POST /api/admin/purchase-orders/{id}/approve（超管审批：预付总额超过 po_review_threshold，或有售价下限豁免）
func (s *Service) handleApprove(w http.ResponseWriter, r *http.Request) error {
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if p.Status != enum.POApproving || p.ReviewedBy == nil || !p.NeedsSuper {
			return "", httpx.Conflict("只有财务已复核、待超管审批的采购单可以审批")
		}
		if st.ID == p.CreatedBy || st.ID == *p.ReviewedBy {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "审批人不能是发起人或复核人"), "purchase_order.approve", "purchase_order", ids.Format(ids.PurchaseOrder, p.ID)); err != nil {
				return "", err
			}
		}
		if drafted, err := draftedBy(ctx, tx, p.ID, st.ID); err != nil {
			return "", err
		} else if drafted && st.ID != p.CreatedBy && st.ID != *p.ReviewedBy {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "审批人不能是本采购单的起草或提交人"), "purchase_order.approve_drafter", "purchase_order", ids.Format(ids.PurchaseOrder, p.ID)); err != nil {
				return "", err
			}
		}
		if rel, _, err := relatedCheck(ctx, tx, s.d.Hasher, p, st.ID, nil, "超管审批", now); err != nil {
			return "", err
		} else if rel {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "您与供应商存在关联关系，须回避，请由其他人员处理"), "purchase_order.related_recusal", "purchase_order", ids.Format(ids.PurchaseOrder, p.ID)); err != nil {
				return "", err
			}
		}
		if hit, err := relatedHitOf(ctx, tx, p.ID); err != nil {
			return "", err
		} else if hit != nil && req.Approve && len([]rune(strings.TrimSpace(req.Note))) < 5 {
			return "", httpx.BadRequest("这张单的供应商与发起人存在关联关系，审批意见必填（至少 5 个字，写明为什么仍向他采购）")
		}
		if !req.Approve {
			return "purchase_order.return", s.returnDraft(ctx, tx, p, st, req.Note, now)
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET approved_by = $2, approved_at = $3 WHERE id = $1`, p.ID, st.ID, now); err != nil {
			return "", err
		}
		return "purchase_order.approve", s.toSupplier(ctx, tx, p, st, now, req.Note)
	})
}

// draftedBy 报告某员工是否参与过起草（创建、修改、提交）：发起与复核 / 审批分离（方案第 4 节），超管改了别人的草稿也算发起方。
func draftedBy(ctx context.Context, q db.Querier, poID, staffID int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_events WHERE po_id = $1 AND actor_type = $2 AND actor_id = $3 AND action IN ('created', 'updated', 'submitted'))`,
		poID, enum.ActorStaff, staffID).Scan(&ok)
	return ok, err
}

func (s *Service) returnDraft(ctx context.Context, tx pgx.Tx, p *PO, st staff, note string, now time.Time) error {
	if strings.TrimSpace(note) == "" {
		return httpx.BadRequest("退回请写明原因")
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET return_reason = $2, reviewed_by = NULL, reviewed_at = NULL, approved_by = NULL, approved_at = NULL
		WHERE id = $1`, p.ID, note); err != nil {
		return err
	}
	return moveStatus(ctx, tx, p, enum.PODraft, "returned", enum.ActorStaff, st.ID, note, now)
}

type reasonReq struct {
	Reason string `json:"reason"`
}

// POST /api/admin/purchase-orders/{id}/cancel（运营：草稿、待审批、待供应商确认、待付款且尚未付过款）
func (s *Service) handleCancel(w http.ResponseWriter, r *http.Request) error {
	var req reasonReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if strings.TrimSpace(req.Reason) == "" {
			return "", httpx.BadRequest("请填写取消原因")
		}
		if p.PrepayPaid > 0 {
			return "", httpx.Conflict("已付过预付款的采购单不能取消，请走终止（剩余预付退还）")
		}
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_payments WHERE po_id = $1 AND status = $2)`, p.ID, enum.POPayPendingReview).Scan(&pending); err != nil {
			return "", err
		}
		if pending {
			return "", httpx.Conflict("有已登记、待复核的付款，请先复核或登记失败")
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET cancel_reason = $2 WHERE id = $1`, p.ID, req.Reason); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE po_payments SET status = $2 WHERE po_id = $1 AND status IN ($3, $4, $5)`, p.ID, enum.POPayCanceled,
			enum.POPayPlanned, enum.POPayDue, enum.POPayFailed); err != nil {
			return "", err
		}
		notifyIt := p.Status != enum.PODraft && p.Status != enum.POApproving
		if err := moveStatus(ctx, tx, p, enum.POCanceled, "canceled", enum.ActorStaff, st.ID, req.Reason, now); err != nil {
			return "", err
		}
		if notifyIt {
			if err := notifySupplier(ctx, tx, p, "平台采购单已取消", fmt.Sprintf("采购单 %s 已由平台取消：%s。", p.No, req.Reason)); err != nil {
				return "", err
			}
		}
		return "purchase_order.cancel", nil
	})
}

// POST /api/admin/purchase-orders/{id}/terminate（超管：供应商严重违约、账号封禁、双方协商终止；剩余预付退还）
func (s *Service) handleTerminate(w http.ResponseWriter, r *http.Request) error {
	var req reasonReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	confirmDays := s.confirmDays(r.Context())
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if strings.TrimSpace(req.Reason) == "" {
			return "", httpx.BadRequest("请填写终止原因")
		}
		switch p.Status {
		case enum.POPaying, enum.POGoingLive, enum.POActive, enum.POExhausted:
		default:
			return "", httpx.Conflict("只有待付款、上线验真、执行中、已用完的采购单可以终止")
		}
		return "purchase_order.terminate", terminate(ctx, tx, p, req.Reason, enum.ActorStaff, st.ID, confirmDays, now)
	})
}

type overageReq struct {
	Allowed bool `json:"allowed"`
}

// POST /api/admin/purchase-orders/{id}/overage（财务：预付用完后是否允许超额，超出部分记应付、后付月结）
func (s *Service) handleOverage(w http.ResponseWriter, r *http.Request) error {
	var req overageReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if !p.Prepay() {
			return "", httpx.Conflict("后付月结的采购单不需要设置超额")
		}
		if p.Status >= enum.POSettling {
			return "", httpx.Conflict("采购单已结束")
		}
		if p.OverageAllowed == req.Allowed {
			return "", httpx.BadRequest("与当前设置相同")
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET overage_allowed = $2, version = version + 1 WHERE id = $1`, p.ID, req.Allowed); err != nil {
			return "", err
		}
		p.OverageAllowed = req.Allowed
		note := "改为不允许超额"
		if req.Allowed {
			note = "改为允许超额"
		}
		// 采购对账单从现在起算：当时已有、未建结清批次的应付记第一张对账单的期初；不补出之前的月份。
		// 之后关掉超额也一直按对账单走（statementScope 看 stmt_since）。
		if req.Allowed && p.StmtSince == nil {
			var open int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5)`,
				p.ID, enum.POPayPayableSettle, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed).Scan(&open); err != nil {
				return "", err
			}
			opening := max(p.PayableBalance-open, 0)
			// 起算时刻取数据库事务时间：与 po_ledger.created_at（默认 now()）同一口径，起算前后的台账行分得清
			var since time.Time
			if err := tx.QueryRow(ctx, `UPDATE purchase_orders SET stmt_since = now(), stmt_opening = $2 WHERE id = $1 RETURNING stmt_since`, p.ID, opening).Scan(&since); err != nil {
				return "", err
			}
			p.StmtSince, p.StmtOpening = &since, opening
			note += fmt.Sprintf("；从现在起按月出采购对账单（期初应付 ¥%s）", money.FormatYuan(money.Micros(opening), 2))
		}
		if err := event(ctx, tx, p.ID, 0, 0, "overage_changed", enum.ActorStaff, st.ID, note); err != nil {
			return "", err
		}
		switch {
		case req.Allowed && p.Status == enum.POExhausted:
			if err := resumeActive(ctx, tx, p, "改为允许超额", now); err != nil {
				return "", err
			}
		case !req.Allowed && p.Status == enum.POActive && p.PrepayBalance == 0:
			if err := exhaust(ctx, tx, p, now); err != nil {
				return "", err
			}
		}
		return "purchase_order.overage", nil
	})
}

// mutate 是采购单写操作的公共骨架：锁行 → fn → 审计（before / after 状态）→ 返回详情。
func (s *Service) mutate(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error)) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var models []string
	seller := int64(0)
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		models = models[:0]
		p, err := GetPO(ctx, tx, id, true)
		if err != nil {
			return err
		}
		before := map[string]any{"status": enum.POStatus(p.Status), "version": p.Version}
		action, err := fn(ctx, tx, p, st, s.now())
		if err != nil {
			return err
		}
		if p.Status == enum.POGoingLive {
			if seller == 0 {
				seller, _ = PlatformSeller(ctx, s.d.DB, s.d.Settings)
			}
			if seller != 0 {
				if _, err := tryGoLive(ctx, tx, p, seller, s.now()); err != nil {
					return err
				}
			}
		}
		items, _ := Items(ctx, tx, p.ID)
		for _, it := range items {
			models = append(models, it.ModelCode)
		}
		return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, id),
			Before: before, After: map[string]any{"status": enum.POStatus(p.Status)}})
	})
	if err != nil {
		return mapErr(err)
	}
	listingsync.RefreshMarket(ctx, s.d, models...)
	return s.writeDetail(w, r, id, true)
}

func (s *Service) writeDetail(w http.ResponseWriter, r *http.Request, id int64, admin bool) error {
	p, err := GetPO(r.Context(), s.d.DB, id, false)
	if err != nil {
		return mapErr(err)
	}
	o, err := buildDetail(r.Context(), s.d.DB, p, admin, s.now())
	if err != nil {
		return err
	}
	if admin {
		gi, err := s.gradeInfo(r.Context(), s.d.DB, p)
		if err != nil {
			return err
		}
		o.Grade = &gi
		if o.RelatedHit, err = relatedHitOf(r.Context(), s.d.DB, p.ID); err != nil {
			return err
		}
	}
	httpx.OK(w, o)
	return nil
}

// GET /api/admin/purchase-orders/{id}
func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	return s.writeDetail(w, r, id, true)
}

// GET /api/admin/purchase-orders?status=&supplier_id=&q=&todo=review|approve|payment&page=&page_size=
func (s *Service) handleList(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	conds := []string{"true"}
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParsePOStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取值不对")
		}
		add("p.status = ?", st)
	}
	if v := q.Get("supplier_id"); v != "" {
		uid, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("supplier_id 格式不对")
		}
		add("p.supplier_id = ?", uid)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		add("p.po_no ILIKE ?", "%"+v+"%")
	}
	switch q.Get("todo") {
	case "":
	case "review":
		add("p.status = ? AND p.reviewed_by IS NULL", enum.POApproving)
	case "approve":
		add("p.status = ? AND p.reviewed_by IS NOT NULL AND p.needs_super", enum.POApproving)
	case "decide": // 单管理员模式：待复核与待审批合并为一个队列
		add("p.status = ?", enum.POApproving)
	case "payment":
		conds = append(conds, "EXISTS (SELECT 1 FROM po_payments x WHERE x.po_id = p.id AND x.status IN (2, 3))")
	default:
		return httpx.BadParam("todo 取 review、approve、decide、payment")
	}
	if q.Get("for_me") == "1" {
		st, err := staffOf(r)
		if err != nil {
			return err
		}
		if st.Role != enum.RoleSuper && (st.Role != enum.RoleFinance || q.Get("todo") != "review") {
			conds = append(conds, "false")
		}
		// 与 draftedBy 及工作台同口径，先排除我经办过的单子再分页。
		add(fmt.Sprintf(`p.created_by IS DISTINCT FROM ? AND p.reviewed_by IS DISTINCT FROM ?
			AND NOT EXISTS (SELECT 1 FROM po_events e WHERE e.po_id = p.id AND e.actor_type = %d
			AND e.actor_id = ? AND e.action IN ('created','updated','submitted'))`, enum.ActorStaff), st.ID)
	}
	where := strings.Join(conds, " AND ")
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM purchase_orders p WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+prefixed(poCols, "p.")+`, ARRAY(SELECT model_code FROM purchase_order_items i WHERE i.po_id = p.id ORDER BY model_code)
		FROM purchase_orders p WHERE `+where+fmt.Sprintf(` ORDER BY p.updated_at DESC, p.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	var list []struct {
		p      *PO
		models []string
	}
	for rows.Next() {
		var x struct {
			p      *PO
			models []string
		}
		var models []string
		pp, err := scanPO(scanFunc(func(dest ...any) error { return rows.Scan(append(dest, &models)...) }))
		if err != nil {
			rows.Close()
			return err
		}
		x.p, x.models = pp, models
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	items := make([]POSummary, 0, len(list))
	for _, x := range list {
		p := x.p
		items = append(items, POSummary{ID: ids.Format(ids.PurchaseOrder, p.ID), PONo: p.No, Supplier: supplierBrief(ctx, s.d.DB, p.SupplierID),
			SupplierType: enum.SupplierType(p.SupplierType), Status: enum.POStatus(p.Status), PaymentTerms: enum.POPaymentTerms(p.Terms),
			PrepayTotal: p.PrepayTotal, PrepayPaid: p.PrepayPaid, PrepayBalance: p.PrepayBalance, Consumed: p.Consumed, PayableBalance: p.PayableBalance,
			ValidFrom: p.ValidFrom, ValidTo: p.ValidTo, Models: nonNil(x.models), NeedsSuper: p.NeedsSuper, Reviewed: p.ReviewedBy != nil, SystemDrafted: p.CreatedBy == 0,
			LowBalance: p.LowBalanceAlertedAt != nil, InvariantFailed: p.InvariantFailedAt != nil, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
			TerminateSuggested: p.TerminateSuggestedAt != nil, DepositPending: depositPending(p)})
		last := &items[len(items)-1]
		if gi, err := s.gradeInfo(ctx, s.d.DB, p); err == nil {
			last.SupplierGrade = gi.SupplierGrade.Grade
		} else {
			return err
		}
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

type scanFunc func(dest ...any) error

func (f scanFunc) Scan(dest ...any) error { return f(dest...) }

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// prefixed 给逗号分隔的列名加表别名前缀。
func prefixed(cols, prefix string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = prefix + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// GET /api/admin/procurement/todo：审批中心计数。
//
// 只统计真正要人处理的例外——采购单复核 / 审批、付款登记复核、追加预付审批、售价复核、扣款超管审批、供应商申请复核
// 在单管理员模式下发起即生效，不再有待办；「观察」复核意见已取消；采购对账单待开票等的是供应商（卖家待办里有），
// 确认超过 30 天还没开票的才回到这里；逾期追偿只算逾期超过 7 天、自动抵扣后仍有余额的。
func (s *Service) handleTodo(w http.ResponseWriter, r *http.Request) error {
	var o struct {
		PaymentsDue int64 `json:"payments_due"`
		LowBalance  int64 `json:"low_balance"`
		Invariant   int64 `json:"invariant_failed"`
		// 第二步
		DeductionReview   int64 `json:"deductions_review"`     // 待财务确认的扣款单（只剩身份组失败的掉包、大额或反复出现的可用率扣款、多人模式下的人工发起）
		DeductionAppealed int64 `json:"deductions_appealed"`   // 供应商已申辩、待裁定
		Recovery          int64 `json:"recovery_open"`         // 有未收回追偿应收的扣款单
		StmtDisputed      int64 `json:"statements_disputed"`   // 有异议的采购对账单
		StmtToInvoice     int64 `json:"statements_to_invoice"` // 确认超过 30 天供应商仍未开票的采购对账单
		StmtToPay         int64 `json:"statements_to_pay"`     // 已登记发票、付款批次没有自动生成的对账单
		TerminateSuggest  int64 `json:"terminate_suggested"`   // 建议发起终止的采购单
		// 第三步
		AppsInitial      int64 `json:"supplier_apps_initial"` // 待初审的供应商申请
		SupplierInvoices int64 `json:"supplier_invoices"`     // 供应商上传、待财务核对的发票
		OverdueRecovery  int64 `json:"overdue_recovery"`      // 逾期超过 7 天、仍未收回的追偿
	}
	now := s.now()
	err := s.d.DB.QueryRow(r.Context(), `SELECT
		(SELECT count(*) FROM po_payments WHERE status = $1 AND (requested_by IS NULL OR approved_at IS NOT NULL)),
		(SELECT count(*) FROM purchase_orders WHERE low_balance_alerted_at IS NOT NULL AND status IN ($2, $3)),
		(SELECT count(*) FROM purchase_orders WHERE invariant_failed_at IS NOT NULL)`,
		enum.POPayDue, enum.POActive, enum.POExhausted).
		Scan(&o.PaymentsDue, &o.LowBalance, &o.Invariant)
	if err != nil {
		return err
	}
	err = s.d.DB.QueryRow(r.Context(), `SELECT
		(SELECT count(*) FROM po_deductions WHERE status = $1),
		(SELECT count(*) FROM po_deductions WHERE status = $2),
		(SELECT count(*) FROM po_deductions WHERE status = $3 AND recovered < to_receivable),
		(SELECT count(*) FROM po_statements WHERE status = $4),
		(SELECT count(*) FROM po_statements WHERE status = $5 AND net_payable > 0 AND COALESCE(confirmed_at, created_at) < $10),
		(SELECT count(*) FROM po_statements WHERE status = $6 AND payment_id IS NULL),
		(SELECT count(*) FROM purchase_orders WHERE terminate_suggested_at IS NOT NULL AND status BETWEEN $7 AND $8),
		(SELECT count(*) FROM po_deductions WHERE status = $3 AND recovered < to_receivable AND overdue_at IS NOT NULL AND overdue_at < $9)`,
		enum.PODedPendingReview, enum.PODedAppealed, enum.PODedEffective,
		enum.POStmtDisputed, enum.POStmtConfirmed, enum.POStmtInvoiced, enum.POPaying, enum.POExhausted,
		now.Add(-OverdueHumanAfter), now.Add(-StmtInvoiceHumanAfter)).
		Scan(&o.DeductionReview, &o.DeductionAppealed, &o.Recovery, &o.StmtDisputed, &o.StmtToInvoice, &o.StmtToPay,
			&o.TerminateSuggest, &o.OverdueRecovery)
	if err != nil {
		return err
	}
	err = s.d.DB.QueryRow(r.Context(), `SELECT
		(SELECT count(*) FROM supplier_applications WHERE status = $1),
		(SELECT count(*) FROM po_supplier_invoices WHERE status = $2)`,
		enum.SupplierAppPendingInitial, enum.POInvPending).
		Scan(&o.AppsInitial, &o.SupplierInvoices)
	if err != nil {
		return err
	}
	httpx.OK(w, o)
	return nil
}

// OverdueHumanAfter：逾期追偿在自动抵扣之后仍有余额、逾期超过这么久才进员工待办。
const OverdueHumanAfter = 7 * 24 * time.Hour

// StmtInvoiceHumanAfter：采购对账单确认后供应商超过这么久还没开票，才回到员工待办（之前只在卖家待办里、每 3 天提醒供应商）。
const StmtInvoiceHumanAfter = 30 * 24 * time.Hour

// GET /api/admin/purchase-orders/{id}/ledger?page=&page_size=：预付台账
func (s *Service) handleLedger(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM po_ledger WHERE po_id = $1`, id).Scan(&total); err != nil {
		return err
	}
	rows, err := s.d.DB.Query(ctx, `SELECT id, kind, amount, payable_delta, balance_after, payable_after, ref_type, ref_id, record_n, note, created_at
		FROM po_ledger WHERE po_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`, id, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	type row struct {
		ID           string            `json:"id"`
		Kind         enum.POLedgerKind `json:"kind"`
		Amount       int64             `json:"amount_micros"`
		PayableDelta int64             `json:"payable_delta_micros"`
		BalanceAfter int64             `json:"balance_after_micros"`
		PayableAfter int64             `json:"payable_after_micros"`
		RefType      *string           `json:"ref_type"`
		RefID        *string           `json:"ref_id"`
		Records      int               `json:"records"`
		Note         *string           `json:"note"`
		CreatedAt    time.Time         `json:"created_at"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		var id int64
		var kind int16
		var ref *int64
		if err := rows.Scan(&id, &kind, &x.Amount, &x.PayableDelta, &x.BalanceAfter, &x.PayableAfter, &x.RefType, &ref, &x.Records, &x.Note, &x.CreatedAt); err != nil {
			return err
		}
		x.ID, x.Kind = ids.Format(ids.POLedger, id), enum.POLedgerKind(kind)
		if ref != nil && x.RefType != nil {
			v := fmt.Sprint(*ref)
			switch *x.RefType {
			case "po_payment":
				v = ids.Format(ids.POPayment, *ref)
			case "po":
				v = ids.Format(ids.PurchaseOrder, *ref)
			}
			x.RefID = &v
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}
