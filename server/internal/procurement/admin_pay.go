package procurement

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// ---- 付款台账（管理端） ----

// GET /api/admin/po-payments?status=&kind=&po_id=&page=&page_size=
func (s *Service) handlePayments(w http.ResponseWriter, r *http.Request) error {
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
		st, err := enum.ParsePOPaymentStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取值不对")
		}
		add("x.status = ?", st)
	}
	if v := q.Get("kind"); v != "" {
		k, err := enum.ParsePOPaymentKind(v)
		if err != nil {
			return httpx.BadRequest("kind 取值不对")
		}
		add("x.kind = ?", k)
	}
	if v := q.Get("po_id"); v != "" {
		id, err := ids.Parse(ids.PurchaseOrder, v)
		if err != nil {
			return httpx.BadRequest("po_id 格式不对")
		}
		add("x.po_id = ?", id)
	}
	ctx := r.Context()
	th := settingInt(ctx, s.d.Settings, "po_review_threshold", 50_000_000_000)
	switch q.Get("todo") {
	case "":
	case "payment", "topup":
		st, err := staffOf(r)
		if err != nil {
			return err
		}
		if st.Role != enum.RoleSuper && st.Role != enum.RoleFinance {
			conds = append(conds, "false")
		}
		if q.Get("todo") == "payment" {
			add("x.status = ?", enum.POPayPendingReview)
			add("x.registered_by IS DISTINCT FROM ?", st.ID)
		} else {
			// 普通分批预付也处于计划中。筛选放在分页前，避免漏掉后面几页的追加申请。
			add("x.status = ? AND x.requested_by IS NOT NULL AND x.approved_at IS NULL", enum.POPayPlanned)
			add("x.requested_by <> ?", st.ID)
			if st.Role != enum.RoleSuper {
				add("p.prepay_total + x.amount <= ? AND p.related_hit IS NULL", th)
			}
		}
	default:
		return httpx.BadParam("todo 取 payment、topup")
	}
	from := " FROM po_payments x JOIN purchase_orders p ON p.id = x.po_id WHERE " + strings.Join(conds, " AND ")
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+prefixed(payCols, "x.")+`, p.po_no, p.prepay_total, p.related_hit IS NOT NULL`+from+
		fmt.Sprintf(` ORDER BY x.status, COALESCE(x.due_at, x.created_at) DESC, x.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []PaymentDTO{}
	for rows.Next() {
		var no string
		var prepay int64
		var related bool
		x, err := scanPayment(scanFunc(func(dest ...any) error { return rows.Scan(append(dest, &no, &prepay, &related)...) }))
		if err != nil {
			return err
		}
		o := paymentDTO(x, true)
		o.PONo = no
		if o.TopUpPending {
			o.PrepayTotal, o.TopUpRelated, o.TopUpSuper = &prepay, related, related || prepay+x.Amount > th
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if err := fillPaymentNames(ctx, s.d.DB, out); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

// mutatePayment 是付款批次写操作的骨架：先锁采购单再锁批次（与入账同序）。
func (s *Service) mutatePayment(w http.ResponseWriter, r *http.Request, action string, fn func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	pid, err := httpx.PathID(r, "id", ids.POPayment)
	if err != nil {
		return err
	}
	out, err := s.mutatePaymentByID(r.Context(), st, pid, action, fn)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// mutatePaymentByID 是 mutatePayment 去掉 HTTP 的部分（银行文件导入登记也走这里）。
func (s *Service) mutatePaymentByID(ctx context.Context, st staff, pid int64, action string, fn func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error) (PaymentDTO, error) {
	var models []string
	var out PaymentDTO
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		models = models[:0]
		x0, err := GetPayment(ctx, tx, pid, false)
		if err != nil {
			return err
		}
		p, err := GetPO(ctx, tx, x0.POID, true)
		if err != nil {
			return err
		}
		x, err := GetPayment(ctx, tx, pid, true)
		if err != nil {
			return err
		}
		before := paymentDTO(x, true)
		if err := fn(ctx, tx, p, x, st, s.now()); err != nil {
			return err
		}
		if p.Status == enum.POGoingLive {
			if seller, err := PlatformSeller(ctx, s.d.DB, s.d.Settings); err == nil {
				if _, err := tryGoLive(ctx, tx, p, seller, s.now()); err != nil {
					return err
				}
			}
		}
		x, err = GetPayment(ctx, tx, pid, false)
		if err != nil {
			return err
		}
		out = paymentDTO(x, true)
		out.PONo = p.No
		items, _ := Items(ctx, tx, p.ID)
		for _, it := range items {
			models = append(models, it.ModelCode)
		}
		return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "po_payment", ObjectID: ids.Format(ids.POPayment, pid), Before: before, After: out})
	})
	if err != nil {
		return out, mapErr(err)
	}
	listingsync.RefreshMarket(ctx, s.d, models...)
	return out, nil
}

// POST /api/admin/po-payments/{id}/register（财务：登记付款 / 到账；超 po_payment_review_threshold 进待复核）
func (s *Service) handleRegister(w http.ResponseWriter, r *http.Request) error {
	var in RegisterInput
	if err := httpx.ReadJSON(w, r, &in, 16<<10); err != nil {
		return err
	}
	th := settingInt(r.Context(), s.d.Settings, "po_payment_review_threshold", 50_000_000_000)
	return s.mutatePayment(w, r, "po_payment.register", func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error {
		_, err := register(ctx, tx, p, x, st.ID, in, th, now)
		return err
	})
}

// POST /api/admin/po-payments/{id}/review（财务：复核待复核的登记；复核人 ≠ 登记人）
func (s *Service) handlePaymentReview(w http.ResponseWriter, r *http.Request) error {
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutatePayment(w, r, "po_payment.review", func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error {
		return review(ctx, tx, p, x, st.ID, req.Approve, req.Note, now)
	})
}

// POST /api/admin/po-payments/{id}/fail（财务：付错账户、退票）
func (s *Service) handlePaymentFail(w http.ResponseWriter, r *http.Request) error {
	var req reasonReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutatePayment(w, r, "po_payment.fail", func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error {
		return fail(ctx, tx, p, x, st.ID, req.Reason)
	})
}

// POST /api/admin/po-payments/{id}/approve-top-up（财务审批追加预付；追加后预付总额超过 po_review_threshold 的须超管）
func (s *Service) handleTopUpApprove(w http.ResponseWriter, r *http.Request) error {
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutatePayment(w, r, "po_payment.top_up_decide", func(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, now time.Time) error {
		if x.RequestedBy == nil || x.ApprovedAt != nil || x.Status != enum.POPayPlanned {
			return httpx.Conflict("只有待审批的追加预付可以审批")
		}
		if *x.RequestedBy == st.ID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "审批人不能是发起人"), "po_payment.top_up_approve", "po_payment", ids.Format(ids.POPayment, x.ID)); err != nil {
				return err
			}
		}
		if !req.Approve {
			if strings.TrimSpace(req.Note) == "" {
				return httpx.BadRequest("驳回请写原因")
			}
			if _, err := tx.Exec(ctx, `UPDATE po_payments SET status = $2, fail_reason = $3 WHERE id = $1`, x.ID, enum.POPayCanceled, nullIfEmpty(req.Note)); err != nil {
				return err
			}
			return event(ctx, tx, p.ID, 0, 0, "top_up_rejected", enum.ActorStaff, st.ID, paymentLabel(x)+"："+req.Note)
		}
		return s.approveTopUp(ctx, tx, p, x, st, req.Note, false, now)
	})
}

// approveTopUp 是追加预付审批通过的硬校验与动作（状态、上限 × 等级系数、关联命中须写意见至少 5 个字），通过后转待付款、加预付总额、
// 补收保证金。oneStep = 单管理员模式下发起即生效：审批人记发起人，不再看「须超管」的角色门槛（唯一的员工就是超管）。
func (s *Service) approveTopUp(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, st staff, note string, oneStep bool, now time.Time) error {
	th := settingInt(ctx, s.d.Settings, "po_review_threshold", 50_000_000_000)
	req := decideReq{Approve: true, Note: note}
	switch p.Status {
	case enum.POGoingLive, enum.POActive, enum.POExhausted:
	default:
		return httpx.Conflict("采购单当前状态不能追加预付")
	}
	if p.PrepayTotal+x.Amount > th && st.Role != enum.RoleSuper && !oneStep {
		return httpx.E(httpx.CodeForbidden, fmt.Sprintf("追加后预付总额超过 ¥%s，需超管审批", money.FormatYuan(money.Micros(th), 2)))
	}
	// 追加预付也做关联拦截——审批人与供应商同组须回避；申请人或起草人与供应商同组（含提交后才出现的）须超管审批、意见必填
	rel, others, err := relatedCheck(ctx, tx, s.d.Hasher, p, st.ID, []int64{*x.RequestedBy}, "追加预付审批", now)
	if err != nil {
		return err
	}
	if rel {
		if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "你与供应商在同一关联账户组，需回避，请换其他人审批"), "po_payment.related_recusal", "po_payment", ids.Format(ids.POPayment, x.ID)); err != nil {
			return err
		}
	}
	hit, err := relatedHitOf(ctx, tx, p.ID)
	if err != nil {
		return err
	}
	if len(others) > 0 || hit != nil {
		if st.Role != enum.RoleSuper && !oneStep {
			return httpx.E(httpx.CodeForbidden, "供应商与发起人存在关联关系，追加预付须超管审批")
		}
		if len([]rune(strings.TrimSpace(req.Note))) < 5 {
			return httpx.BadRequest("供应商与发起人存在关联关系，审批意见必填（至少 5 个字，写明为什么仍追加预付）")
		}
	}
	other, err := unconsumedPrepay(ctx, tx, p.SupplierID, p.ID)
	if err != nil {
		return err
	}
	capV := settingInt(ctx, s.d.Settings, "po_prepay_cap", 200_000_000_000)
	g, err := supplierGrade(ctx, tx, p.SupplierID)
	if err != nil {
		return err
	}
	capV = applyFactor(capV, gradeFactorPPM(ctx, s.d.Settings, g)) // 等级系数
	if other+(p.PrepayTotal+x.Amount-p.Consumed-p.PayableOffset) > capV {
		return httpx.Conflict(fmt.Sprintf("超过该供应商的未消耗预付上限 ¥%s（卖家等级 %s）", money.FormatYuan(money.Micros(capV), 2), g.Grade))
	}
	if _, err := tx.Exec(ctx, `UPDATE po_payments SET approved_by = $2, approved_at = $3, status = $4, due_at = $3 WHERE id = $1`,
		x.ID, st.ID, now, enum.POPayDue); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET prepay_total = prepay_total + $2, version = version + 1 WHERE id = $1`, p.ID, x.Amount); err != nil {
		return err
	}
	p.PrepayTotal += x.Amount
	label := paymentLabel(x)
	if !oneStep && strings.TrimSpace(note) != "" {
		label += "：" + note
	}
	if err := event(ctx, tx, p.ID, 0, 0, "top_up_approved", enum.ActorStaff, st.ID, label); err != nil {
		return err
	}
	return s.topUpDeposit(ctx, tx, p, now)
}

type topUpReq struct {
	Amount int64  `json:"amount_micros"`
	Reason string `json:"reason"` // 命中关联时至少 5 个字（写明为什么仍追加预付）
}

// POST /api/admin/purchase-orders/{id}/top-ups（运营：追加预付。单管理员模式下发起即转待付款；多人模式财务审批后转待付款）
// 供应商等级「观察」不再要求写复核意见（「暂停」照旧拦截）。
func (s *Service) handleTopUp(w http.ResponseWriter, r *http.Request) error {
	var req topUpReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if !p.Prepay() {
			return "", httpx.Conflict("后付月结的采购单不追加预付")
		}
		switch p.Status {
		case enum.POGoingLive, enum.POActive, enum.POExhausted:
		default:
			return "", httpx.Conflict("只有上线验真、执行中、已用完的采购单可以追加预付")
		}
		if req.Amount <= 0 || !money.IsFenMultiple(money.Micros(req.Amount)) || strings.TrimSpace(req.Reason) == "" {
			return "", httpx.BadRequest("追加金额必填（精确到分），并写明原因")
		}
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_payments WHERE po_id = $1 AND requested_by IS NOT NULL AND approved_at IS NULL AND status = $2)`,
			p.ID, enum.POPayPlanned).Scan(&pending); err != nil {
			return "", err
		}
		if pending {
			return "", httpx.Conflict("已有待审批的追加预付")
		}
		g, err := supplierGrade(ctx, tx, p.SupplierID)
		if err != nil {
			return "", err
		}
		if g.small == gradeSuspended {
			return "", httpx.Conflict("供应商卖家等级为「暂停」，不能追加预付（系数为 0）；请考虑发起终止")
		}
		pid, err := insertPaymentID(ctx, tx, p.ID, enum.POPayPrepay, req.Amount, enum.POPayPlanned, nil, "追加预付："+req.Reason, st.ID)
		if err != nil {
			return "", err
		}
		if err := event(ctx, tx, p.ID, 0, 0, "top_up_requested", enum.ActorStaff, st.ID,
			fmt.Sprintf("追加预付 ¥%s：%s", money.FormatYuan(money.Micros(req.Amount), 2), req.Reason)); err != nil {
			return "", err
		}
		// 单管理员模式下发起即生效——同一事务里做审批的硬校验并转待付款（出钱仍要人在网银转账后登记）；多人模式留待审批
		if _, err := approval.Submit(ctx, tx, "po_payment.top_up_approve", "po_payment", ids.Format(ids.POPayment, pid), func() error {
			x, err := GetPayment(ctx, tx, pid, true)
			if err != nil {
				return err
			}
			return s.approveTopUp(ctx, tx, p, x, st, req.Reason, true, now)
		}); err != nil {
			return "", err
		}
		return "purchase_order.top_up", nil
	})
}

type payableReq struct {
	Amount int64  `json:"amount_micros"`
	Note   string `json:"note"`
}

// POST /api/admin/purchase-orders/{id}/payable-settlements（财务：新建一笔应付结清批次，金额 ≤ 应付余额，之后登记付款）
func (s *Service) handlePayableSettle(w http.ResponseWriter, r *http.Request) error {
	var req payableReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutate(w, r, func(ctx context.Context, tx pgx.Tx, p *PO, st staff, now time.Time) (string, error) {
		if req.Amount <= 0 || !money.IsFenMultiple(money.Micros(req.Amount)) {
			return "", httpx.BadRequest("金额必填（精确到分）")
		}
		if statementScope(p) {
			// 后付、允许超额的单子按月出采购对账单，应付只按对账单付款（否则同一笔应付对账单付一次、直接结清又付一次）
			return "", httpx.Conflict("这张采购单按月出采购对账单，应付请在对账单确认、登记发票后付款")
		}
		var open int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5)`,
			p.ID, enum.POPayPayableSettle, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed).Scan(&open); err != nil {
			return "", err
		}
		if open+req.Amount > p.PayableBalance {
			return "", httpx.Conflict(fmt.Sprintf("超过应付余额 ¥%s（含已建未付的批次）", money.FormatYuan(money.Micros(p.PayableBalance), 2)))
		}
		if err := insertPayment(ctx, tx, p.ID, enum.POPayPayableSettle, req.Amount, enum.POPayDue, &now, req.Note, 0); err != nil {
			return "", err
		}
		return "purchase_order.payable_settlement", event(ctx, tx, p.ID, 0, 0, "payable_settlement_created", enum.ActorStaff, st.ID,
			"应付结清 ¥"+money.FormatYuan(money.Micros(req.Amount), 2))
	})
}

// rulePayableSettle：不按对账单付款的采购单到期结清或终止后，应付余额由系统建应付结清批次（原来财务手点「新建应付结清」）。
var rulePayableSettle = automation.Define(automation.Rule{Name: "po_payment.auto_payable_settle", Version: 1,
	Desc:  "不按月出采购对账单的采购单到期结清或终止后，仍有应付余额且没有进行中的结清批次的，系统按应付余额生成应付结清批次（只排付款计划，出钱仍由人转账登记）；有未裁定的扣款申辩或对账异议时转人工。",
	Label: "采购单结清后自动生成应付结清批次"})

// autoPayableSettle：SETTLING / TERMINATED、不按对账单付款（statementScope 为假）的采购单，应付余额 ≥ 1 分、
// 没有进行中（待付款 / 待复核 / 登记失败）的应付结清批次时，按应付余额（取整到分）建一笔待付款的应付结清批次。
// 有未裁定的扣款申辩、有异议的对账单时不建（金额可能还要变），留给人；手工「新建应付结清」入口保留。
func autoPayableSettle(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	if statementScope(p) || (p.Status != enum.POSettling && p.Status != enum.POTerminated) {
		return nil
	}
	amt := floorFen(p.PayableBalance)
	if amt <= 0 {
		return nil
	}
	var busy bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5))
		OR EXISTS (SELECT 1 FROM po_deductions WHERE po_id = $1 AND status = $6)
		OR EXISTS (SELECT 1 FROM po_statements WHERE po_id = $1 AND status = $7)`,
		p.ID, enum.POPayPayableSettle, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed, enum.PODedAppealed, enum.POStmtDisputed).Scan(&busy); err != nil || busy {
		return err
	}
	pid, err := insertPaymentID(ctx, q, p.ID, enum.POPayPayableSettle, amt, enum.POPayDue, &now, "系统按应付余额生成应付结清", 0)
	if err != nil {
		return err
	}
	if err := event(ctx, q, p.ID, 0, 0, "payable_settlement_created", enum.ActorSystem, 0, "系统自动生成应付结清 ¥"+money.FormatYuan(money.Micros(amt), 2)); err != nil {
		return err
	}
	_, err = automation.Done(ctx, q, automation.Action{Rule: rulePayableSettle, ObjectType: "po_payment", ObjectID: ids.Format(ids.POPayment, pid),
		UserID: p.SupplierID, Amount: amt, AuditAction: "purchase_order.payable_settlement",
		After: map[string]any{"po_id": ids.Format(ids.PurchaseOrder, p.ID), "amount_micros": amt},
		Basis: map[string]any{"payable_balance_micros": p.PayableBalance, "status": enum.POStatus(p.Status)}}, now)
	return err
}
