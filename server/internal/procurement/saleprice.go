package procurement

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
)

// 自营售价调整（方案 6.2、11：运营发起 → 财务复核；豁免售价下限的须超管复核）。
// 单管理员模式下发起即生效——符合的系统直接通过；不符合的在发起时返回原因，发起人勾选「已知悉」（confirm=true）后
// 同一事务里按发起人复核通过生效（审计 approval.one_step，原因写进时间线）。多人模式照旧由另一人复核。
// 校验：不低于采购价、不高于限价上限；非独家默认不低于供应商同资产开放挂牌的当前价。复核通过时按现有改价规则生效（降价下一分钟、涨价公示期）；
// 挂牌还没建（上线前）的直接改采购行上的上线售价。

type salePriceReq struct {
	In            int64  `json:"price_in_micros_per_m"`
	Out           int64  `json:"price_out_micros_per_m"`
	CacheRead     *int64 `json:"price_cache_read_micros_per_m"`
	CacheWrite    *int64 `json:"price_cache_write_micros_per_m"`
	FloorOverride bool   `json:"floor_override"`
	Reason        string `json:"reason"`
	Confirm       bool   `json:"confirm"` // 单管理员模式：不符合自动通过条件时，发起人已知悉原因、确认生效
}

// SalePriceDTO 是一张售价调整单。
type SalePriceDTO struct {
	ID              string              `json:"id"`
	PurchaseOrderID string              `json:"purchase_order_id"`
	PONo            string              `json:"po_no"`
	ItemID          string              `json:"po_item_id"`
	ModelCode       string              `json:"model_code"`
	Prices          Prices4             `json:"prices"`
	Cost            Prices4             `json:"cost"`
	FloorOverride   bool                `json:"floor_override"`
	Reason          string              `json:"reason"`
	Status          enum.ApprovalStatus `json:"status"`
	RequestedBy     string              `json:"requested_by"`
	RequestedByName *string             `json:"requested_by_name,omitempty"`
	ReviewedByName  *string             `json:"reviewed_by_name,omitempty"`
	RequestedAt     time.Time           `json:"requested_at"`
	ReviewedBy      *string             `json:"reviewed_by"`
	ReviewedAt      *time.Time          `json:"reviewed_at"`
	ReviewNote      *string             `json:"review_note"`
	PriceVersionID  *string             `json:"price_version_id"`
	AutoRule        *string             `json:"auto_rule"` // 系统按规则自动通过（管理端显示「系统自动」）
}

const spCols = `r.id, p.id, p.po_no, i.id, i.model_code, r.price_in, r.price_out, r.price_cache_read, r.price_cache_write,
	i.cost_in, i.cost_out, i.cost_cache_read, i.cost_cache_write, r.floor_override, r.reason, r.status, r.requested_by, r.requested_at,
	r.reviewed_by, r.reviewed_at, r.review_note, r.price_version_id, r.auto_rule`

func scanSP(row scanner) (*SalePriceDTO, error) {
	var x SalePriceDTO
	var id, pid, iid, rb int64
	var st int16
	var pv, rv *int64
	if err := row.Scan(&id, &pid, &x.PONo, &iid, &x.ModelCode, &x.Prices.In, &x.Prices.Out, &x.Prices.CacheRead, &x.Prices.CacheWrite,
		&x.Cost.In, &x.Cost.Out, &x.Cost.CacheRead, &x.Cost.CacheWrite, &x.FloorOverride, &x.Reason, &st, &rb, &x.RequestedAt,
		&rv, &x.ReviewedAt, &x.ReviewNote, &pv, &x.AutoRule); err != nil {
		return nil, err
	}
	x.ID, x.PurchaseOrderID, x.ItemID = ids.Format(ids.POSalePrice, id), ids.Format(ids.PurchaseOrder, pid), ids.Format(ids.POItem, iid)
	x.Status, x.RequestedBy, x.ReviewedBy = enum.ApprovalStatus(st), ids.Format(ids.Staff, rb), staffRef(rv)
	if pv != nil {
		s := ids.Format(ids.ListingPrice, *pv)
		x.PriceVersionID = &s
	}
	return &x, nil
}

// POST /api/admin/purchase-orders/{id}/items/{item_id}/sale-price（运营发起）
func (s *Service) handleSalePriceRequest(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	poID, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	itemID, err := httpx.PathID(r, "item_id", ids.POItem)
	if err != nil {
		return err
	}
	var req salePriceReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	if strings.TrimSpace(req.Reason) == "" {
		return httpx.BadRequest("请写明调价原因")
	}
	sale := money.Prices{In: money.UnitPrice(req.In), Out: money.UnitPrice(req.Out), CacheRead: money.UnitPrice(or(req.CacheRead, req.In)),
		CacheWrite: money.UnitPrice(or(req.CacheWrite, req.In))}
	for _, v := range []int64{int64(sale.In), int64(sale.Out), int64(sale.CacheRead), int64(sale.CacheWrite)} {
		if err := checkUnit("售价", v); err != nil {
			return err
		}
	}
	ctx := r.Context()
	var out *SalePriceDTO
	autoOK := false
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := GetPO(ctx, tx, poID, true)
		if err != nil {
			return err
		}
		if p.Status == enum.PODraft || p.Status >= enum.POSettling {
			return httpx.Conflict("草稿直接修改采购单；已结束的采购单不能调价")
		}
		it, err := GetItem(ctx, tx, itemID)
		if err != nil || it.POID != p.ID {
			return httpx.NotFound("采购行不存在")
		}
		if err := checkSale(ctx, tx, SaleCheck{ModelCode: it.ModelCode, Cost: it.Cost, Sale: sale, Exclusive: it.Exclusive, FloorOverride: req.FloorOverride,
			SourceListingID: it.SourceListingID}, s.now()); err != nil {
			return err
		}
		id := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO po_sale_price_requests (id, po_item_id, price_in, price_out, price_cache_read, price_cache_write,
			floor_override, reason, requested_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, id, it.ID, int64(sale.In), int64(sale.Out),
			int64(sale.CacheRead), int64(sale.CacheWrite), req.FloorOverride, req.Reason, st.ID); err != nil {
			if db.IsUniqueViolation(err, "po_sale_price_requests_pending_uq") {
				return httpx.Conflict("该采购行已有待复核的售价调整")
			}
			return err
		}
		if err := event(ctx, tx, p.ID, 0, 0, "sale_price_requested", enum.ActorStaff, st.ID, it.ModelCode+"："+req.Reason); err != nil {
			return err
		}
		reqOut, err := getSP(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "po_sale_price.request", ObjectType: "po_sale_price", ObjectID: reqOut.ID, After: reqOut}); err != nil {
			return err
		}
		// 满足规则的系统直接通过（同一事务；不满足的留给财务复核，原因写进时间线）
		var why string
		if autoOK, why, err = s.autoSalePrice(ctx, tx, p, it, id, sale, req.FloorOverride, st.ID, s.now()); err != nil {
			return err
		}
		if !autoOK && approval.OneStep(ctx, tx) {
			if !req.Confirm {
				return httpx.E(httpx.CodeConflict, "这次调价不符合系统自动通过的条件："+why+"。确认仍要调价请勾选「已知悉」后再提交（confirm=true）")
			}
			now := s.now()
			pv, err := s.applySalePrice(ctx, tx, it, sale, req.FloorOverride, st.ID, now)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE po_sale_price_requests SET status = $2, reviewed_by = $3, reviewed_at = $4, review_note = $5, price_version_id = $6
				WHERE id = $1`, id, enum.ApprovalApproved, st.ID, now, "发起人已知悉："+why, pv); err != nil {
				return err
			}
			if err := event(ctx, tx, p.ID, 0, 0, "sale_price_approved", enum.ActorStaff, st.ID, it.ModelCode+"：发起人已知悉（"+why+"）并确认生效"); err != nil {
				return err
			}
			if err := approval.RecordOneStep(ctx, tx, "po_sale_price.review", "po_sale_price", ids.Format(ids.POSalePrice, id)); err != nil {
				return err
			}
			autoOK = true
		}
		out, err = getSP(ctx, tx, id)
		return err
	})
	if err != nil {
		return mapErr(err)
	}
	if autoOK {
		listingsync.RefreshMarket(ctx, s.d, out.ModelCode)
	}
	httpx.OK(w, out)
	return nil
}

func getSP(ctx context.Context, q db.Querier, id int64) (*SalePriceDTO, error) {
	return scanSP(q.QueryRow(ctx, `SELECT `+spCols+` FROM po_sale_price_requests r JOIN purchase_order_items i ON i.id = r.po_item_id
		JOIN purchase_orders p ON p.id = i.po_id WHERE r.id = $1`, id))
}

// GET /api/admin/procurement/sale-prices?status=pending&po_id=&page=&page_size=
func (s *Service) handleSalePrices(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	conds := []string{"true"}
	var args []any
	if v := r.URL.Query().Get("status"); v != "" {
		st, err := enum.ParseApprovalStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取 pending、approved、rejected")
		}
		args = append(args, st)
		conds = append(conds, fmt.Sprintf("r.status = $%d", len(args)))
	}
	if v := r.URL.Query().Get("po_id"); v != "" {
		id, err := ids.Parse(ids.PurchaseOrder, v)
		if err != nil {
			return httpx.BadRequest("po_id 格式不对")
		}
		args = append(args, id)
		conds = append(conds, fmt.Sprintf("p.id = $%d", len(args)))
	}
	if r.URL.Query().Get("for_me") == "1" {
		st, err := staffOf(r)
		if err != nil {
			return err
		}
		args = append(args, st.ID)
		conds = append(conds, fmt.Sprintf("r.status = %d AND r.requested_by <> $%d", enum.ApprovalPending, len(args)))
		if st.Role == enum.RoleFinance {
			conds = append(conds, "NOT r.floor_override")
		} else if st.Role != enum.RoleSuper {
			conds = append(conds, "false")
		}
	}
	where := strings.Join(conds, " AND ")
	from := ` FROM po_sale_price_requests r JOIN purchase_order_items i ON i.id = r.po_item_id JOIN purchase_orders p ON p.id = i.po_id WHERE ` + where
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+spCols+from+fmt.Sprintf(` ORDER BY r.requested_at DESC, r.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []SalePriceDTO{}
	for rows.Next() {
		x, err := scanSP(rows)
		if err != nil {
			return err
		}
		out = append(out, *x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var refs []nameRef
	for i := range out {
		refs = append(refs, nameRef{&out[i].RequestedBy, &out[i].RequestedByName}, nameRef{out[i].ReviewedBy, &out[i].ReviewedByName})
	}
	if err := fillStaffNames(ctx, s.d.DB, refs...); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

// POST /api/admin/procurement/sale-prices/{id}/review（财务复核；豁免售价下限的须超管；复核人 ≠ 发起人）
func (s *Service) handleSalePriceReview(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POSalePrice)
	if err != nil {
		return err
	}
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	ctx := r.Context()
	var out *SalePriceDTO
	var model string
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var itemID, requester int64
		var status int16
		var override bool
		if err := tx.QueryRow(ctx, `SELECT po_item_id FROM po_sale_price_requests WHERE id = $1`, id).
			Scan(&itemID); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("售价调整单不存在")
			}
			return err
		}
		it, err := GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		p, err := GetPO(ctx, tx, it.POID, true)
		if err != nil {
			return err
		}
		var in, outP, cr, cw int64
		// 等待采购单行锁期间另一人可能已处理，必须按加锁后的状态判定。
		if err := tx.QueryRow(ctx, `SELECT price_in, price_out, price_cache_read, price_cache_write, requested_by, status, floor_override
			FROM po_sale_price_requests WHERE id = $1 FOR UPDATE`, id).
			Scan(&in, &outP, &cr, &cw, &requester, &status, &override); err != nil {
			return err
		}
		if status != enum.ApprovalPending {
			return httpx.Conflict("只有待复核的售价调整可以复核")
		}
		if requester == st.ID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "po_sale_price.review", "po_sale_price", ids.Format(ids.POSalePrice, id)); err != nil {
				return err
			}
		}
		if req.Approve && override && st.Role != enum.RoleSuper {
			return httpx.E(httpx.CodeForbidden, "豁免售价下限的调价须超管复核")
		}
		if !req.Approve && strings.TrimSpace(req.Note) == "" {
			return httpx.BadRequest("驳回请写原因")
		}
		now := s.now()
		model = it.ModelCode
		var pv any
		if req.Approve {
			if p.Status >= enum.POSettling {
				return httpx.Conflict("采购单已结束")
			}
			sale := money.Prices{In: money.UnitPrice(in), Out: money.UnitPrice(outP), CacheRead: money.UnitPrice(cr), CacheWrite: money.UnitPrice(cw)}
			if err := checkSale(ctx, tx, SaleCheck{ModelCode: it.ModelCode, Cost: it.Cost, Sale: sale, Exclusive: it.Exclusive, FloorOverride: override,
				SourceListingID: it.SourceListingID}, now); err != nil {
				return err
			}
			if pv, err = s.applySalePrice(ctx, tx, it, sale, override, st.ID, now); err != nil {
				return err
			}
		}
		st2 := enum.ApprovalRejected
		if req.Approve {
			st2 = enum.ApprovalApproved
		}
		if _, err := tx.Exec(ctx, `UPDATE po_sale_price_requests SET status = $2, reviewed_by = $3, reviewed_at = $4, review_note = $5, price_version_id = $6
			WHERE id = $1`, id, st2, st.ID, now, nullIfEmpty(req.Note), pv); err != nil {
			return err
		}
		if err := event(ctx, tx, p.ID, 0, 0, "sale_price_"+enum.ApprovalStatus(st2).Code(), enum.ActorStaff, st.ID, it.ModelCode+"："+req.Note); err != nil {
			return err
		}
		out, err = getSP(ctx, tx, id)
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "po_sale_price.review", ObjectType: "po_sale_price", ObjectID: out.ID, After: out})
	})
	if err != nil {
		return mapErr(err)
	}
	listingsync.RefreshMarket(ctx, s.d, model)
	httpx.OK(w, out)
	return nil
}

// applySalePrice 让通过的售价生效（财务复核通过与系统自动通过共用）：挂牌还没建的改采购行上的上线售价，
// 已建的按现有改价规则排期（降价下一分钟、涨价公示期）。actor 记在价格版本的 created_by 上（系统自动通过时为发起的运营）。
func (s *Service) applySalePrice(ctx context.Context, tx pgx.Tx, it *Item, sale money.Prices, override bool, actor int64, now time.Time) (any, error) {
	if it.PlatformListingID == nil {
		_, err := tx.Exec(ctx, `UPDATE purchase_order_items SET sale_in = $2, sale_out = $3, sale_cache_read = $4, sale_cache_write = $5,
			sale_floor_override = $6 WHERE id = $1`, it.ID, int64(sale.In), int64(sale.Out), int64(sale.CacheRead), int64(sale.CacheWrite), override)
		return nil, err
	}
	l, err := asset.GetListing(ctx, tx, *it.PlatformListingID, true)
	if err != nil {
		return nil, err
	}
	c, err := saleChecked(ctx, tx, it.SourceListingID, sale)
	if err != nil {
		return nil, err
	}
	var pv any
	switch l.Status {
	case enum.ListingListed, enum.ListingPaused:
		vid, _, err := pricing.ScheduleChange(ctx, tx, s.d.Settings, l.ID, c, now, actor)
		if err != nil {
			return nil, err
		}
		pv = vid
	default:
		vid, err := pricing.SetDraftPrice(ctx, tx, l.ID, c, now, actor)
		if err != nil {
			return nil, err
		}
		pv = vid
		if _, err := listingsync.Enqueue(ctx, tx, l.ID, "deployment.upsert", "po_sale_price"); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_order_items SET sale_floor_override = sale_floor_override OR $2 WHERE id = $1`, it.ID, override); err != nil {
		return nil, err
	}
	return pv, nil
}
