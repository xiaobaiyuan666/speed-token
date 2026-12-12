package procurement

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/signing"
)

// 卖家中心「平台采购单」（方案 10.2）：供应商只看到发给自己、已过平台审批的采购单（待确认起），看采购价、预留容量、条款与履约，
// 不看平台售价、毛利和审批人。签署《平台采购协议》（当前生效版本，版本号入库）或拒绝（填原因）。

func userOf(r *http.Request) (int64, error) {
	id, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return id, nil
}

// SellerPOSummary 是卖家中心列表的一行。
type SellerPOSummary struct {
	ID              string              `json:"id"`
	PONo            string              `json:"po_no"`
	Status          enum.POStatus       `json:"status"`
	PaymentTerms    enum.POPaymentTerms `json:"payment_terms"`
	PrepayTotal     int64               `json:"prepay_total_micros"`
	PrepayPaid      int64               `json:"prepay_paid_micros"` // 已收预付
	Fulfilled       int64               `json:"fulfilled_micros"`   // 已履约（从预付抵扣 + 应付累计）
	PrepayBalance   int64               `json:"prepay_balance_micros"`
	Payable         int64               `json:"payable_balance_micros"` // 平台应付未付
	ValidFrom       time.Time           `json:"valid_from"`
	ValidTo         time.Time           `json:"valid_to"`
	Models          []string            `json:"models"`
	ConfirmDeadline *time.Time          `json:"confirm_deadline"`
	CreatedAt       time.Time           `json:"created_at"`
}

// GET /api/console/sell/purchase-orders?tab=pending|active|closed&page=&page_size=
func (s *Service) handleSellerList(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	cond := `status >= $2`
	args := []any{uid, enum.POSupplierConfirming}
	switch r.URL.Query().Get("tab") {
	case "":
	case "pending":
		cond = `status = $2`
	case "active":
		cond, args = `status BETWEEN $2 AND $3`, append(args, enum.POSettling)
		args[1] = enum.POPaying
	case "closed":
		cond, args = `status IN ($2, $3, $4)`, append(args, enum.POTerminated, enum.POCanceled)
		args[1] = enum.POClosed
	default:
		return httpx.BadRequest("tab 取 pending、active、closed")
	}
	// 待确认之前（草稿、审批中）不给供应商看；被取消的只看确认后才取消的（有确认期限的）
	where := `supplier_id = $1 AND ` + cond + ` AND confirm_deadline IS NOT NULL`
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM purchase_orders WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+poCols+`, ARRAY(SELECT model_code FROM purchase_order_items i WHERE i.po_id = purchase_orders.id ORDER BY model_code)
		FROM purchase_orders WHERE `+where+fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []SellerPOSummary{}
	for rows.Next() {
		var models []string
		p, err := scanPO(scanFunc(func(dest ...any) error { return rows.Scan(append(dest, &models)...) }))
		if err != nil {
			return err
		}
		out = append(out, SellerPOSummary{ID: ids.Format(ids.PurchaseOrder, p.ID), PONo: p.No, Status: enum.POStatus(p.Status),
			PaymentTerms: enum.POPaymentTerms(p.Terms), PrepayTotal: p.PrepayTotal, PrepayPaid: p.PrepayPaid, Fulfilled: p.Consumed + p.PayableTotal,
			PrepayBalance: p.PrepayBalance, Payable: p.PayableBalance, ValidFrom: p.ValidFrom, ValidTo: p.ValidTo, Models: nonNil(models),
			ConfirmDeadline: p.ConfirmDeadline, CreatedAt: p.CreatedAt})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

// sellerPO 读属于当前供应商、对供应商可见的采购单。
func sellerPO(ctx context.Context, q db.Querier, id, uid int64, forUpdate bool) (*PO, error) {
	p, err := GetPO(ctx, q, id, forUpdate)
	if err != nil {
		return nil, err
	}
	if p.SupplierID != uid || p.ConfirmDeadline == nil {
		return nil, ErrNotFound
	}
	return p, nil
}

// SellerDetail 是卖家中心详情：采购单详情（供应商视角）+ 当前生效的《平台采购协议》（待确认时签它）。
type SellerDetail struct {
	*PODetail
	CurrentAgreement *AgreementRef `json:"current_agreement"`
}

// GET /api/console/sell/purchase-orders/{id}
func (s *Service) handleSellerGet(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	ctx := r.Context()
	p, err := sellerPO(ctx, s.d.DB, id, uid, false)
	if err != nil {
		return mapErr(err)
	}
	o, err := buildDetail(ctx, s.d.DB, p, false, s.now())
	if err != nil {
		return err
	}
	out := SellerDetail{PODetail: o}
	if aid, ver, err := currentAgreement(ctx, s.d.DB, s.now()); err == nil {
		out.CurrentAgreement = &AgreementRef{ID: ids.Format(ids.Agreement, aid), Version: ver}
	}
	httpx.OK(w, out)
	return nil
}

// currentAgreement 返回当前生效的《平台采购协议》。
func currentAgreement(ctx context.Context, q db.Querier, now time.Time) (int64, string, error) {
	var id int64
	var ver string
	err := q.QueryRow(ctx, `SELECT id, version FROM agreements WHERE kind = $1 AND effective_from <= $2 ORDER BY effective_from DESC, id DESC LIMIT 1`,
		enum.AgreementPlatformProcurement, now).Scan(&id, &ver)
	return id, ver, err
}

type confirmReq struct {
	AgreementID    string  `json:"agreement_id"`    // 必须是当前生效的《平台采购协议》
	DisplayConsent bool    `json:"display_consent"` // 同意在买家端展示「供货：XX · 类型」
	DisplayName    *string `json:"display_name"`    // 展示名，缺省取卖家展示名
	SummaryVersion string  `json:"summary_version"` // 页面展示的协议摘要版本（可选）
}

// POST /api/console/sell/purchase-orders/{id}/confirm（供应商签署）
func (s *Service) handleSellerConfirm(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	var req confirmReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	aid, err := ids.Parse(ids.Agreement, strings.TrimSpace(req.AgreementID))
	if err != nil {
		return httpx.BadRequest("agreement_id 格式不对")
	}
	summary, err := signing.SummaryVersion(req.SummaryVersion)
	if err != nil {
		return err
	}
	ctx := r.Context()
	seller, _ := PlatformSeller(ctx, s.d.DB, s.d.Settings)
	now := s.now()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := sellerPO(ctx, tx, id, uid, true)
		if err != nil {
			return err
		}
		if p.Status != enum.POSupplierConfirming {
			return httpx.Conflict("该采购单当前不在待确认状态")
		}
		if p.ConfirmDeadline != nil && now.After(*p.ConfirmDeadline) {
			return httpx.Conflict("已超过确认期限")
		}
		cur, ver, err := currentAgreement(ctx, tx, now)
		if db.IsNoRows(err) {
			return httpx.Conflict("《平台采购协议》尚未发布，请联系平台")
		}
		if err != nil {
			return err
		}
		if cur != aid {
			return httpx.Conflict("协议版本已更新，请刷新后阅读最新版本再签署")
		}
		var name any
		if req.DisplayConsent {
			n := publicDefaultName(ctx, tx, uid)
			if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
				n = strings.TrimSpace(*req.DisplayName)
			}
			if len([]rune(n)) > 40 {
				return httpx.BadRequest("展示名最多 40 个字")
			}
			name = n
		}
		ip, ua := signing.IPUA(ctx) // 另存摘要版本；正文哈希由触发器带上
		if _, err := tx.Exec(ctx, `INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at, ip, user_agent, summary_version)
			VALUES ($1,$2,$3,$4,$5::inet,$6,$7) ON CONFLICT (agreement_id, user_id) DO NOTHING`, ids.New(), cur, uid, now, ip, ua, summary); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET agreement_id = $2, agreement_version = $3, supplier_confirmed_at = $4, supplier_signed_by = $5,
			display_consent = $6, display_name = $7 WHERE id = $1`, p.ID, cur, ver, now, uid, req.DisplayConsent, name); err != nil {
			return err
		}
		if p.Prepay() {
			if err := moveStatus(ctx, tx, p, enum.POPaying, "supplier_confirmed", enum.ActorUser, uid, "签署《平台采购协议》"+ver, now); err != nil {
				return err
			}
			if err := createPrepayBatches(ctx, tx, p, now); err != nil {
				return err
			}
			if err := createDepositBatch(ctx, tx, p, now); err != nil { // 履约保证金，到账前不能登记预付
				return err
			}
		} else {
			if err := moveStatus(ctx, tx, p, enum.POGoingLive, "supplier_confirmed", enum.ActorUser, uid, "签署《平台采购协议》"+ver, now); err != nil {
				return err
			}
			if seller != 0 {
				if _, err := tryGoLive(ctx, tx, p, seller, now); err != nil {
					return err
				}
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "purchase_order.supplier_confirm", ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, p.ID),
			After: map[string]any{"agreement_id": ids.Format(ids.Agreement, cur), "agreement_version": ver, "display_consent": req.DisplayConsent, "status": enum.POStatus(p.Status)}})
	})
	if err != nil {
		return mapErr(err)
	}
	return s.handleSellerGet(w, r)
}

// POST /api/console/sell/purchase-orders/{id}/reject（供应商拒绝，填原因）
func (s *Service) handleSellerReject(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	var req reasonReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	if strings.TrimSpace(req.Reason) == "" || len([]rune(req.Reason)) > 500 {
		return httpx.BadRequest("请填写拒绝原因（500 字以内）")
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := sellerPO(ctx, tx, id, uid, true)
		if err != nil {
			return err
		}
		if p.Status != enum.POSupplierConfirming {
			return httpx.Conflict("该采购单当前不在待确认状态")
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET supplier_reject_reason = $2, cancel_reason = $3 WHERE id = $1`, p.ID, req.Reason, "供应商拒绝"); err != nil {
			return err
		}
		if err := moveStatus(ctx, tx, p, enum.POCanceled, "supplier_rejected", enum.ActorUser, uid, req.Reason, s.now()); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "purchase_order.supplier_reject", ObjectType: "purchase_order", ObjectID: ids.Format(ids.PurchaseOrder, p.ID),
			After: map[string]any{"reason": req.Reason}})
	})
	if err != nil {
		return mapErr(err)
	}
	return s.handleSellerGet(w, r)
}
