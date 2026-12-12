package payment

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 充值单校验不一致时转人工并记录说明。
//
// 补单处理遇到查不清的（渠道查不到这笔、金额对不上又说不清原因、用户说付了但两边都没有记录等），财务登记说明交给人工跟进：
//   - 不改订单状态、不动钱，只记一条 recharge_order_handoffs 与审计 recharge_order.handoff；
//   - 未关闭的进财务待办「充值单转人工」（report 包 recharge_handoffs，落点 /admin/recharge-orders?tab=all&handoff=open）；
//   - 跟进的人查清后点「已处理」写处理结果（recharge_order.handoff_close）；这张单补单入账、登记已在商户后台退回时
//     系统顺手关闭（处理结果写做了什么），免得待办里挂着已经办完的单；原路退回要等渠道退成功（退回单到「已退回」）
//     才在同一个事务里关闭——发起时渠道还可能失败、转人工，那时转人工记录要继续挂着（复核）。
//   - 同一张订单同时只有一条未关闭的；已转人工的再点「转人工」返回冲突，要补充说明就先关闭再登记。
// 谁跟进：任何财务、超管都能在待办里看到并关闭（转人工的目的就是交给别人或线下渠道对接，登记人自己查清了也可以关）。

// handoffNoteMax 是说明的最大字数。
const handoffNoteMax = 500

// handoffView 是订单上未处理的转人工记录（已处理的在审计里按订单号可查）。
type handoffView struct {
	Note      string    `json:"note"`
	CreatedBy string    `json:"created_by"` // 登记人用户名（查不到账号时为 stf_… ID）
	CreatedAt time.Time `json:"created_at"`
}

func checkHandoffNote(note, what string) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", httpx.BadRequest(what + "必填")
	}
	if utf8.RuneCountInString(note) > handoffNoteMax {
		return "", httpx.BadRequest(what + "最多 500 字")
	}
	return note, nil
}

// Handoff 登记转人工：不改订单状态。
func (s *Service) Handoff(ctx context.Context, staff int64, orderNo, note string) error {
	note, err := checkHandoffNote(note, "转人工说明")
	if err != nil {
		return err
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var oid int64
		var st int16
		if err := tx.QueryRow(ctx, `SELECT id, status FROM recharge_orders WHERE order_no = $1 FOR UPDATE`, orderNo).Scan(&oid, &st); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.NotFound("订单不存在")
			}
			return err
		}
		id := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO recharge_order_handoffs (id, order_id, note, created_by, created_at) VALUES ($1, $2, $3, $4, $5)`,
			id, oid, note, staff, s.now()); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "recharge_order.handoff", ObjectType: "recharge_order", ObjectID: orderNo,
			After: map[string]any{"note": note, "order_status": enum.RechargeStatus(st)}})
	})
	if db.IsUniqueViolation(err, "recharge_order_handoffs_open_uq") {
		return httpx.Conflict("这张订单已转人工、还没处理完；要补充说明请先「已处理」再重新登记")
	}
	return err
}

// CloseHandoff 跟进的人查清后关闭（处理结果必填）。
func (s *Service) CloseHandoff(ctx context.Context, staff int64, orderNo, note string) error {
	note, err := checkHandoffNote(note, "处理结果")
	if err != nil {
		return err
	}
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		n, err := closeHandoffTx(ctx, tx, orderNo, &staff, note, s.now())
		if err != nil {
			return err
		}
		if n == 0 {
			return httpx.Conflict("这张订单没有未处理的转人工记录")
		}
		return nil
	})
}

// closeHandoffTx 关闭订单上未关闭的转人工记录并写审计；staff 为空 = 系统随补单 / 退回关闭。返回关闭的条数（0 或 1）。
func closeHandoffTx(ctx context.Context, tx pgx.Tx, orderNo string, staff *int64, note string, now time.Time) (int64, error) {
	tag, err := tx.Exec(ctx, `UPDATE recharge_order_handoffs h SET closed_at = $2, closed_by = $3, close_note = $4
		FROM recharge_orders o WHERE o.id = h.order_id AND o.order_no = $1 AND h.closed_at IS NULL`, orderNo, now, staff, note)
	if err != nil || tag.RowsAffected() == 0 {
		return 0, err
	}
	e := audit.Entry{Action: "recharge_order.handoff_close", ObjectType: "recharge_order", ObjectID: orderNo, After: map[string]any{"close_note": note}}
	if staff == nil {
		e.ActorType = enum.ActorSystem
	}
	return tag.RowsAffected(), audit.Write(ctx, tx, e)
}

// closeHandoffAfterRepair 是补单入账、登记已在商户后台退回成功之后，系统顺手关掉转人工记录。
// 原路退回（action=return）不在这里关：发起不等于退成功，completeReturn 把退回单记为「已退回」时在同一事务里关。
// 钱的动作已经提交，这里失败只记日志（待办里多挂一条，财务手动「已处理」即可），不让补单接口报错。
func (s *Service) closeHandoffAfterRepair(ctx context.Context, orderNo, action string) {
	note := map[string]string{"credit": "已补单入账", "return_manual": "已登记在商户后台退回"}[action]
	if note == "" {
		return
	}
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		_, err := closeHandoffTx(ctx, tx, orderNo, nil, "系统随补单处理关闭："+note, s.now())
		return err
	})
	if err != nil {
		s.log().Warn("payment.handoff_auto_close", "order", orderNo, "err", err)
	}
}

// orderHandoff 读订单上未关闭的转人工记录；没有返回 nil。
func orderHandoff(ctx context.Context, q db.Querier, orderID int64) (*handoffView, error) {
	var v handoffView
	var by int64
	var byName *string
	err := q.QueryRow(ctx, `SELECT h.note, h.created_by, s.username, h.created_at FROM recharge_order_handoffs h
		LEFT JOIN staff s ON s.id = h.created_by WHERE h.order_id = $1 AND h.closed_at IS NULL`, orderID).Scan(&v.Note, &by, &byName, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if byName != nil {
		v.CreatedBy = *byName
	} else {
		v.CreatedBy = ids.Format(ids.Staff, by)
	}
	return &v, nil
}

// adminHandoff 是 POST /api/admin/recharge-orders/{order_no}/handoff（登记）与 …/handoff/close（已处理）。
func (h *handlers) adminHandoff(close bool) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Note string `json:"note"`
		}
		if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
			return err
		}
		ctx := r.Context()
		orderNo := r.PathValue("order_no")
		var err error
		if close {
			err = h.s.CloseHandoff(ctx, staffID(r), orderNo, body.Note)
		} else {
			err = h.s.Handoff(ctx, staffID(r), orderNo, body.Note)
		}
		if err != nil {
			return err
		}
		o, err := getOrderByNo(ctx, h.s.DB, orderNo)
		if err != nil {
			return err
		}
		v, err := h.adminView(ctx, o)
		if err != nil {
			return err
		}
		httpx.OK(w, wallet.UTC(v))
		return nil
	}
}
