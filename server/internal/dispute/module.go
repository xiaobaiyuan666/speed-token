// Package dispute 是争议：买家提交、卖家回复、运营凭证据裁决、超管复核、冲正。
//
// 本包负责：
//
//	接口（「我的买入」「我的卖出」、「争议裁决」）：
//	  GET、POST /api/console/buy/disputes（request_ids 必须属于同一卖家）
//	  GET  /api/console/buy/disputes/{id}
//	  POST /api/console/buy/disputes/{id}/withdraw、/appeal、/evidence（裁决前补充材料，追加 buyer_supplements）
//	  GET  /api/console/sell/disputes（不返回买家身份）、GET /api/console/sell/disputes/{id}（单条，同口径）
//	  GET  /api/console/buy|sell/disputes/{id}/files/{file_id}（争议当事人读这笔争议的材料，双方互相可见）
//	  POST /api/console/sell/disputes/{id}/reply、/appeal
//	  GET  /api/admin/disputes（另有 GET /api/admin/disputes/{id} 详情）
//	  POST /api/admin/disputes/{id}/decide（必填依据与证据引用；decision 取 forward / reject / partial_refund / full_refund）
//	  POST /api/admin/disputes/{id}/appeal-decide（超管，每笔只复核一次；decision 另有 compensate_seller：自动退款被认定不该退，平台赔付卖家）
//	  POST /api/console/buy/disputes/{id}/offer（买家对卖家部分退款表态）
//	提交即系统初筛（auto.go），卖家回应可同意退款，裁决证据卡在管理端详情里现算
//	表：disputes、dispute_items、dispute_events（时间线）；发起时给相关结算明细打 dispute 暂挂（与观察期届满用同一把行锁互斥），
//	  裁决退款时由 settlement 生成冲正、wallet 原路退回
//	任务：dispute.reply_deadline（卖家回应期届满进入裁决队列，不自动判任何一方胜；裁决超期升级）
package dispute

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/settlement"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(settlement.New(d), d.Redis)
	h := httpx.Handle

	r.Console("GET /api/console/buy/charge-checks", h(s.handleChargeChecks))
	r.Console("GET /api/console/buy/disputes", h(s.handleList(AsBuyer)))
	r.Console("POST /api/console/buy/disputes", h(s.handleCreate))
	r.Console("GET /api/console/buy/disputes/{id}", h(s.handleGet(AsBuyer)))
	r.Console("POST /api/console/buy/disputes/{id}/withdraw", h(s.handleWithdraw))
	r.Console("POST /api/console/buy/disputes/{id}/evidence", h(s.handleBuyerEvidence))
	r.Console("POST /api/console/buy/disputes/{id}/appeal", h(s.handleAppeal(AsBuyer)))
	r.Console("POST /api/console/buy/disputes/{id}/offer", h(s.handleOffer))                  // 买家对卖家部分退款表态
	r.Console("GET /api/console/buy/disputes/{id}/files/{file_id}", h(s.handleFile(AsBuyer))) // 读这笔争议的材料（含卖家的）

	r.Console("GET /api/console/sell/disputes", h(s.handleList(AsSeller)))
	r.Console("GET /api/console/sell/disputes/{id}", h(s.handleGet(AsSeller)))                  // 卖家单条详情（不返回买家身份，与列表同一 DTO）
	r.Console("GET /api/console/sell/disputes/{id}/files/{file_id}", h(s.handleFile(AsSeller))) // 读这笔争议的材料（含买家的）
	r.Seller("POST /api/console/sell/disputes/{id}/reply", h(s.handleReply))
	r.Seller("POST /api/console/sell/disputes/{id}/appeal", h(s.handleAppeal(AsSeller)))

	// 运营与财务可查争议记录，财务无裁决权限。
	r.Admin("GET /api/admin/disputes", app.OperatorFinance, h(s.handleList(AsAdmin)))
	r.Admin("GET /api/admin/disputes/{id}", app.OperatorFinance, h(s.handleGet(AsAdmin)))
	r.Admin("POST /api/admin/disputes/{id}/decide", app.Operator, h(s.handleDecide))
	r.Admin("POST /api/admin/disputes/{id}/appeal-decide", app.SuperOnly, h(s.handleAppealDecide))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(settlement.New(d), d.Redis)
	return []app.Job{
		{Name: "dispute.reply_deadline", Proc: app.ProcWorker, Every: 5 * time.Minute, Doc: "卖家回应期届满的争议进入待裁决（11.2）；D84：未回应且调用记录已证明的按证明金额退款、熔断转人工的次日重新初筛",
			Run: func(ctx context.Context) error {
				_, _, err := s.ReplyDeadline(ctx)
				_, err2 := s.OfferDeadline(ctx)  // 卖家部分退款，买家 48 小时不表态视为接受
				_, err3 := s.NoReplyDefault(ctx) // 卖家未回应、调用记录已证明的按证明金额退款
				_, err4 := s.BreakerRecheck(ctx) // 前一天熔断转人工的重新初筛一次
				return errors.Join(err, err2, err3, err4)
			}},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数（本模块不碰引擎）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

func userOf(r *http.Request) (int64, error) {
	id, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return id, nil
}

func (s *Service) handleList(v Viewer) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		var conds []string
		var args []any
		add := func(c string, a any) {
			args = append(args, a)
			conds = append(conds, strings.ReplaceAll(c, "?", "$"+itoa(len(args))))
		}
		switch v {
		case AsBuyer, AsSeller:
			uid, err := userOf(r)
			if err != nil {
				return err
			}
			if v == AsBuyer {
				add("buyer_id = ?", uid)
			} else {
				add("seller_id = ?", uid)
			}
		case AsAdmin:
			for _, n := range []string{"buyer_id", "seller_id"} {
				if id, err := settlement.ParseOptionalID(r, n, ids.User); err != nil {
					return err
				} else if id != 0 {
					add(n+" = ?", id)
				}
			}
			// 用户详情「相关记录」按用户筛，买家或卖家任一方是该用户
			if id, err := settlement.ParseOptionalID(r, "user_id", ids.User); err != nil {
				return err
			} else if id != 0 {
				args = append(args, id)
				n := "$" + itoa(len(args))
				conds = append(conds, "(buyer_id = "+n+" OR seller_id = "+n+")")
			}
			switch r.URL.Query().Get("escalated") {
			case "true": // 升级过的（含已结案），「全部」页签的筛选用
				conds = append(conds, "escalated_at IS NOT NULL")
			case "active": // 超管待办「争议裁决超期」的落点：只看还没结案的，和待办数一致
				conds = append(conds, "escalated_at IS NOT NULL AND status IN ("+itoa(int(enum.DisputeOpen))+", "+itoa(int(enum.DisputeArbitrating))+")")
			}
			if r.URL.Query().Get("appeal_pending") == "true" {
				conds = append(conds, "(buyer_appeal IS NOT NULL OR seller_appeal IS NOT NULL) AND appeal_decided_at IS NULL")
			}
		}
		// 在分页前分开「等买家确认部分退款」和「等平台裁决」。
		// 当事人待办只列仍能操作的争议。确认到期后至任务结案前，后台仍归确认队列。
		if queue := r.URL.Query().Get("queue"); queue != "" {
			const waiting = "(seller_offer->>'buyer_deadline' IS NOT NULL AND seller_offer->>'buyer_response' IS NULL)"
			switch {
			case queue == "confirm" && (v == AsBuyer || v == AsAdmin):
				add("status = ?", enum.DisputeArbitrating)
				conds = append(conds, waiting)
				if v == AsBuyer {
					add("(seller_offer->>'buyer_deadline')::timestamptz >= ?", s.Clock.Now())
				}
			case queue == "reply" && v == AsSeller:
				add("status = ? AND seller_reply IS NULL", enum.DisputeSellerReply)
				add("(seller_reply_deadline IS NULL OR seller_reply_deadline >= ?)", s.Clock.Now())
			case queue == "decide" && v == AsAdmin:
				add("status = ? AND NOT "+waiting, enum.DisputeArbitrating)
			default:
				return httpx.BadRequest("争议待办筛选不适用于当前视图")
			}
		}
		if st := r.URL.Query().Get("status"); st != "" {
			n, err := enum.ParseDisputeStatus(st)
			if err != nil {
				return httpx.BadRequest("status 取值不对")
			}
			add("status = ?", n)
		}
		if rs := r.URL.Query().Get("reason"); rs != "" {
			n, err := enum.ParseDisputeReason(rs)
			if err != nil {
				return httpx.BadRequest("reason 取值不对")
			}
			add("reason = ?", n)
		}
		where := ""
		if len(conds) > 0 {
			where = " WHERE " + strings.Join(conds, " AND ")
		}
		ctx := r.Context()
		var total int64
		if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM disputes`+where, args...).Scan(&total); err != nil {
			return err
		}
		args = append(args, p.PageSize, p.Offset())
		rows, err := s.DB.Query(ctx, `SELECT `+cols+` FROM disputes`+where+` ORDER BY created_at DESC, id DESC LIMIT $`+itoa(len(args)-1)+
			` OFFSET $`+itoa(len(args)), args...)
		if err != nil {
			return err
		}
		var list []*row
		for rows.Next() {
			d, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var items []DTO
		for _, d := range list {
			out, err := s.dto(ctx, s.DB, d, v)
			if err != nil {
				return err
			}
			items = append(items, *out)
		}
		httpx.OK(w, httpx.NewList(items, total, p))
		return nil
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func (s *Service) handleGet(v Viewer) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := httpx.PathID(r, "id", ids.Dispute)
		if err != nil {
			return err
		}
		ctx := r.Context()
		d, err := s.load(ctx, s.DB, id, false)
		if err != nil {
			return err
		}
		if v != AsAdmin {
			uid, err := userOf(r)
			if err != nil {
				return err
			}
			if (v == AsBuyer && d.BuyerID != uid) || (v == AsSeller && d.SellerID != uid) {
				return httpx.NotFound("争议不存在")
			}
		}
		out, err := s.dto(ctx, s.DB, d, v)
		if err != nil {
			return err
		}
		if v == AsSeller {
			if err := s.fillSellerTrades(ctx, d, out); err != nil {
				return err
			}
		}
		if v == AsAdmin { // 裁决证据卡（现算）
			if out.EvidenceCard, err = s.evidenceCard(ctx, s.DB, d); err != nil {
				return err
			}
		}
		httpx.OK(w, out)
		return nil
	}
}

type createBody struct {
	RequestIDs   []string `json:"request_ids"`
	Reason       string   `json:"reason"`
	Statement    string   `json:"statement"`
	EvidenceKeys []string `json:"evidence_keys"`
	ResubmitOf   string   `json:"resubmit_of"` // 被系统自动驳回后补证据重提
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	var b createBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	reason, err := enum.ParseDisputeReason(b.Reason)
	if err != nil {
		return httpx.BadRequest("reason 取 " + strings.Join(enum.DisputeReasonCodes(), "、"))
	}
	var resubmitOf int64
	if b.ResubmitOf != "" {
		if resubmitOf, err = ids.Parse(ids.Dispute, b.ResubmitOf); err != nil {
			return httpx.BadRequest("resubmit_of 格式不对")
		}
	}
	out, err := s.Create(r.Context(), uid, CreateInput{RequestIDs: b.RequestIDs, Reason: reason, Statement: b.Statement, EvidenceKeys: b.EvidenceKeys,
		ResubmitOf: resubmitOf})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Service) handleWithdraw(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Dispute)
	if err != nil {
		return err
	}
	out, err := s.Withdraw(r.Context(), uid, id)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type replyBody struct {
	Reply        string   `json:"reply"`
	EvidenceKeys []string `json:"evidence_keys"`
	// contest（默认，不同意）| agree_full（同意全额退款）| agree_partial（同意部分退款，填 refund_amount_micros）
	Decision     string `json:"decision"`
	RefundMicros int64  `json:"refund_amount_micros"`
}

func (s *Service) handleReply(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Dispute)
	if err != nil {
		return err
	}
	var b replyBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.ReplyWith(r.Context(), uid, id, ReplyInput{Reply: b.Reply, EvidenceKeys: b.EvidenceKeys, Decision: b.Decision, RefundAmount: b.RefundMicros})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type evidenceBody struct {
	Note         string   `json:"note"`
	EvidenceKeys []string `json:"evidence_keys"`
}

func (s *Service) handleBuyerEvidence(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Dispute)
	if err != nil {
		return err
	}
	var b evidenceBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.AddBuyerEvidence(r.Context(), uid, id, b.Note, b.EvidenceKeys)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type appealBody struct {
	Reason string `json:"reason"`
}

func (s *Service) handleAppeal(v Viewer) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		uid, err := userOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.Dispute)
		if err != nil {
			return err
		}
		var b appealBody
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
		out, err := s.RequestAppeal(r.Context(), uid, id, v, b.Reason)
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	}
}

type decideBody struct {
	Decision     string   `json:"decision"`
	Basis        string   `json:"basis"`
	EvidenceRefs []string `json:"evidence_refs"`
	RefundMicros int64    `json:"refund_amount_micros"`
}

func (s *Service) handleDecide(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Dispute)
	if err != nil {
		return err
	}
	var b decideBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.Decide(r.Context(), staff.ID, id, DecideInput{Decision: b.Decision, Basis: b.Basis, EvidenceRefs: b.EvidenceRefs,
		RefundAmount: b.RefundMicros})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type appealDecideBody struct {
	Conclusion   string   `json:"conclusion"`
	Decision     string   `json:"decision"`
	RefundMicros int64    `json:"refund_amount_micros"`
	EvidenceRefs []string `json:"evidence_refs"`
}

func (s *Service) handleAppealDecide(w http.ResponseWriter, r *http.Request) error {
	staff, err := settlement.StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Dispute)
	if err != nil {
		return err
	}
	var b appealDecideBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.AppealDecide(r.Context(), staff.ID, id, AppealDecideInput{Conclusion: b.Conclusion, Decision: b.Decision,
		RefundAmount: b.RefundMicros, EvidenceRefs: b.EvidenceRefs})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}
