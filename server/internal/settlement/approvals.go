package settlement

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/concclear"
)

// 「财务发起、超管复核」的两步操作（README「待复核类操作的存放」）：
//
//	settlement_entries/{id}/hold、/release-hold、/void → settlement_entry_actions
//	statements/{id}/concentration-review               → statement_concentration_reviews
//	fee-rebates                                         → fee_rebates.status
//
// 同一个接口两用：请求体不带 decision 时由财务发起（只写待复核记录，不改业务状态）；带 decision（approve / reject）时由超管复核
// 当前待复核的那条，复核人不能是发起人。复核通过在一个事务里执行业务变更 + 关闭待复核 + 写审计。
//
// 单管理员模式（approval.OneStep）下发起即生效——同一事务写记录、执行复核通过时的动作（复核人 = 发起人）、
// 记审计 approval.one_step；不再有待复核的中间状态。关掉单管理员模式时回到上面的两步。

// 明细操作类型（settlement_entry_actions.action）。
const (
	ActionHold        int16 = 1
	ActionReleaseHold int16 = 2
	ActionVoid        int16 = 3
)

var actionCode = map[int16]string{ActionHold: "hold", ActionReleaseHold: "release_hold", ActionVoid: "void"}

// EntryAction 是一条待复核或已处理的明细操作。
type EntryAction struct {
	ID          string     `json:"id"`
	EntryID     string     `json:"entry_id"`
	Action      string     `json:"action"`
	Flag        *string    `json:"flag"`
	Reason      string     `json:"reason"`
	Status      enumAppr   `json:"status"`
	ApplicantID string     `json:"applicant_id"`
	ReviewerID  *string    `json:"reviewer_id"`
	ReviewNote  *string    `json:"review_note"`
	CreatedAt   time.Time  `json:"created_at"`
	DecidedAt   *time.Time `json:"decided_at"`
	Reversal    *Reversal  `json:"reversal,omitempty"`
}

type enumAppr = enum.ApprovalStatus

// Staff 是当前后台操作者。
type Staff struct {
	ID   int64
	Role int16
}

// Decision 是复核请求。
type Decision struct {
	Decision string // approve | reject
	Note     string
}

func flagName(f int16) string {
	for n, b := range enum.HoldFlagByName {
		if b == f {
			return n
		}
	}
	return ""
}

func (s *Service) loadAction(ctx context.Context, q db.Querier, id int64) (*EntryAction, error) {
	var a EntryAction
	var aid, eid, applicant int64
	var action, flag, status int16
	var reviewer *int64
	err := q.QueryRow(ctx, `SELECT id, entry_id, action, flag, reason, status, applicant_id, reviewer_id, review_note, created_at, decided_at
		FROM settlement_entry_actions WHERE id = $1`, id).Scan(&aid, &eid, &action, &flag, &a.Reason, &status, &applicant, &reviewer,
		&a.ReviewNote, &a.CreatedAt, &a.DecidedAt)
	if err != nil {
		return nil, err
	}
	a.ID, a.EntryID = "ena_"+ids.Encode(aid), ids.Format(ids.SettlementEntry, eid)
	a.Action, a.Status = actionCode[action], enum.ApprovalStatus(status)
	if flag != 0 {
		n := flagName(flag)
		a.Flag = &n
	}
	a.ApplicantID = ids.Format(ids.Staff, applicant)
	if reviewer != nil {
		r := ids.Format(ids.Staff, *reviewer)
		a.ReviewerID = &r
	}
	return &a, nil
}

// RequestEntryAction 财务发起暂挂、解除暂挂或判定不结算（只写待复核记录）。
func (s *Service) RequestEntryAction(ctx context.Context, staff Staff, entryID int64, action int16, flag int16, reason string) (*EntryAction, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, httpx.BadRequest("必须填写原因")
	}
	var out *EntryAction
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		e, err := lockEntry(ctx, tx, entryID)
		if errors.Is(err, ErrEntryNotFound) {
			return httpx.NotFound("结算明细不存在")
		}
		if err != nil {
			return err
		}
		switch action {
		case ActionHold:
			if e.Type == enum.EntryReversal {
				return httpx.Conflict("冲正明细不能暂挂")
			}
			if e.HoldFlags&flag != 0 {
				return httpx.Conflict("该明细已带这个暂挂标记")
			}
		case ActionReleaseHold:
			if e.HoldFlags&flag == 0 {
				return httpx.Conflict("该明细没有这个暂挂标记")
			}
			// 认定程序打的 investigation 暂挂只能随程序结案或撤销解除，财务不能单独解（审查修正）
			if flag == enum.HoldInvestigation {
				var inCase bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM seller_case_holds WHERE entry_id = $1 AND released_at IS NULL)`, entryID).Scan(&inCase); err != nil {
					return err
				}
				if inCase {
					return httpx.Conflict("该明细在进行中的违约认定中，暂挂随违约认定结案或撤销解除")
				}
			}
		case ActionVoid:
			if e.Type != enum.EntryDeal && e.Type != enum.EntryProbe {
				return httpx.Conflict("仅成交与验真调用明细可判定不结算")
			}
			if e.Status == enum.EntryReversed {
				return httpx.Conflict("该明细已全额冲正")
			}
		}
		id := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO settlement_entry_actions (id, entry_id, action, flag, reason, applicant_id) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, entryID, action, flag, reason, staff.ID)
		if db.IsUniqueViolation(err, "") {
			return httpx.Conflict("该明细已有待复核的操作")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "settlement_entry." + actionCode[action] + ".request", ObjectType: "settlement_entry",
			ObjectID: ids.Format(ids.SettlementEntry, entryID), After: map[string]any{"flag": flagName(flag), "reason": reason}}); err != nil {
			return err
		}
		// 单管理员模式下发起即生效（复核人记同一人），同一事务执行原来复核通过时的动作；多人模式留待复核
		applied, err := approval.Submit(ctx, tx, "settlement_entry_action.review", "settlement_entry", ids.Format(ids.SettlementEntry, entryID), func() (e error) {
			out, e = s.reviewEntryActionTx(ctx, tx, staff, entryID, action, Decision{Decision: "approve"}, true)
			return e
		})
		if err != nil || applied {
			return err
		}
		out, err = s.loadAction(ctx, tx, id)
		return err
	})
	return out, err
}

// ReviewEntryAction 超管复核该明细当前待复核的操作（action 必须与接口一致）。通过时执行：打暂挂、解除暂挂、生成全额冲正（finance_void）并原路退回买家。
func (s *Service) ReviewEntryAction(ctx context.Context, staff Staff, entryID int64, action int16, d Decision) (*EntryAction, error) {
	if staff.Role != enum.RoleSuper {
		return nil, httpx.E(httpx.CodeForbidden, "复核需要超管")
	}
	if d.Decision != "approve" && d.Decision != "reject" {
		return nil, httpx.BadRequest("decision 取 approve 或 reject")
	}
	var out *EntryAction
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) (err error) {
		out, err = s.reviewEntryActionTx(ctx, tx, staff, entryID, action, d, false)
		return err
	})
	return out, err
}

// reviewEntryActionTx 是复核的执行体（与发起同一事务时 oneStep = true：发起即生效，不再写 approval.single_admin_self）。
func (s *Service) reviewEntryActionTx(ctx context.Context, tx pgx.Tx, staff Staff, entryID int64, action int16, d Decision, oneStep bool) (*EntryAction, error) {
	var out *EntryAction
	err := func() error {
		var aid, applicant int64
		var act, flag int16
		err := tx.QueryRow(ctx, `SELECT id, action, flag, applicant_id FROM settlement_entry_actions WHERE entry_id = $1 AND status = 1 FOR UPDATE`,
			entryID).Scan(&aid, &act, &flag, &applicant)
		if db.IsNoRows(err) {
			return httpx.Conflict("该明细没有待复核的操作")
		}
		if err != nil {
			return err
		}
		if act != action {
			return httpx.Conflict(fmt.Sprintf("待复核的操作是 %s，不是 %s", actionCode[act], actionCode[action]))
		}
		if applicant == staff.ID && !oneStep {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "settlement_entry_action.review", "settlement_entry", ids.Format(ids.SettlementEntry, entryID)); err != nil {
				return err
			}
		}
		status := enum.ApprovalRejected
		var rev *Reversal
		if d.Decision == "approve" {
			status = enum.ApprovalApproved
			switch act {
			case ActionHold:
				if _, err := s.AddHold(ctx, tx, entryID, flag); err != nil {
					return err
				}
			case ActionReleaseHold:
				if _, err := s.ReleaseHold(ctx, tx, entryID, flag); err != nil {
					return err
				}
			case ActionVoid:
				rev, err = s.CreateReversal(ctx, tx, ReversalInput{EntryID: entryID, Reason: enum.ReverseFinanceVoid, RefundBuyer: true,
					Remark: "财务判定不结算，按原支付来源退回"})
				if errors.Is(err, ErrAlreadyReversed) {
					return httpx.Conflict("该明细已全额冲正")
				}
				if err != nil {
					return err
				}
			}
			var seller int64
			if err := tx.QueryRow(ctx, `SELECT seller_id FROM settlement_entries WHERE id = $1`, entryID).Scan(&seller); err != nil {
				return err
			}
			kind, title := notify.KindEntryHoldResult, "结算明细复核结论"
			if act == ActionHold {
				kind, title = notify.KindEntryHeld, "结算明细已暂停结算"
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: seller, Kind: kind, Title: title,
				Body: "一条结算明细的状态有变化（" + actionCode[act] + "），详情见「对账单与结算」。", Target: "/sell/statements?tab=statements"}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_entry_actions SET status = $2, reviewer_id = $3, review_note = $4, decided_at = $5 WHERE id = $1`,
			aid, status, staff.ID, nilIfEmpty(d.Note), s.now()); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "settlement_entry." + actionCode[act] + ".review", ObjectType: "settlement_entry",
			ObjectID: ids.Format(ids.SettlementEntry, entryID), After: map[string]any{"decision": d.Decision, "note": d.Note, "reversal": rev}}); err != nil {
			return err
		}
		out, err = s.loadAction(ctx, tx, aid)
		if out != nil {
			out.Reversal = rev
		}
		return err
	}()
	return out, err
}

func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

// ---- 集中度复核 ----

// ConcentrationReview 是一条集中度复核。
type ConcentrationReview struct {
	ID               string              `json:"id"`
	StatementID      string              `json:"statement_id"`
	Conclusion       string              `json:"conclusion"`
	Basis            string              `json:"basis"`
	WhitelistBuyerID *string             `json:"whitelist_buyer_id"`
	Status           enum.ApprovalStatus `json:"status"`
	ApplicantID      string              `json:"applicant_id"`
	ReviewerID       *string             `json:"reviewer_id"`
	ReviewNote       *string             `json:"review_note"`
	CreatedAt        time.Time           `json:"created_at"`
	DecidedAt        *time.Time          `json:"decided_at"`
}

func loadConcReview(ctx context.Context, q db.Querier, id int64) (*ConcentrationReview, error) {
	var r ConcentrationReview
	var rid, sid, applicant int64
	var concl, status int16
	var wl, reviewer *int64
	err := q.QueryRow(ctx, `SELECT id, statement_id, conclusion, basis, whitelist_buyer_id, status, applicant_id, reviewer_id, review_note,
		created_at, decided_at FROM statement_concentration_reviews WHERE id = $1`, id).Scan(&rid, &sid, &concl, &r.Basis, &wl, &status,
		&applicant, &reviewer, &r.ReviewNote, &r.CreatedAt, &r.DecidedAt)
	if err != nil {
		return nil, err
	}
	r.ID, r.StatementID = "ccr_"+ids.Encode(rid), ids.Format(ids.Statement, sid)
	r.Conclusion = map[int16]string{1: "pass", 2: "fail"}[concl]
	r.Status = enum.ApprovalStatus(status)
	r.ApplicantID = ids.Format(ids.Staff, applicant)
	if wl != nil {
		v := ids.Format(ids.User, *wl)
		r.WhitelistBuyerID = &v
	}
	if reviewer != nil {
		v := ids.Format(ids.Staff, *reviewer)
		r.ReviewerID = &v
	}
	return &r, nil
}

// RequestConcentrationReview 财务提交复核结论（pass 放行 / fail 不放行）与依据，可带白名单买家。
func (s *Service) RequestConcentrationReview(ctx context.Context, staff Staff, statementID int64, conclusion, basis string, whitelistBuyer int64) (*ConcentrationReview, error) {
	basis = strings.TrimSpace(basis)
	if basis == "" {
		return nil, httpx.BadRequest("必须填写复核依据")
	}
	c := map[string]int16{"pass": 1, "fail": 2}[conclusion]
	if c == 0 {
		return nil, httpx.BadRequest("conclusion 取 pass 或 fail")
	}
	var out *ConcentrationReview
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		st, err := getStmt(ctx, tx, statementID, true)
		if err != nil {
			return err
		}
		if st.Status != enum.StatementPendingConfirm && st.Status != enum.StatementConfirmed && st.Status != enum.StatementDisputed {
			return httpx.Conflict("对账单已锁定或作废，不能做集中度复核")
		}
		var wl any
		if whitelistBuyer != 0 {
			if c != 1 {
				return httpx.BadRequest("只有放行的复核可以设白名单")
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_entries WHERE statement_id = $1 AND buyer_id = $2)`,
				statementID, whitelistBuyer).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return httpx.BadRequest("白名单买家不在本对账单内")
			}
			wl = whitelistBuyer
		}
		id := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO statement_concentration_reviews (id, statement_id, conclusion, basis, whitelist_buyer_id, applicant_id)
			VALUES ($1, $2, $3, $4, $5, $6)`, id, statementID, c, basis, wl, staff.ID)
		if db.IsUniqueViolation(err, "") {
			return httpx.Conflict("该对账单已有待复核的集中度复核")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.concentration_review.request", ObjectType: "statement",
			ObjectID: ids.Format(ids.Statement, statementID), After: map[string]any{"conclusion": conclusion, "basis": basis}}); err != nil {
			return err
		}
		// 单管理员模式下提交结论即生效（复核人记同一人）；首次结论仍由人做，之后同一买卖对再命中由沿用
		applied, err := approval.Submit(ctx, tx, "concentration_review.review", "statement", ids.Format(ids.Statement, statementID), func() (e error) {
			out, e = s.reviewConcentrationTx(ctx, tx, staff, statementID, Decision{Decision: "approve"}, true)
			return e
		})
		if err != nil || applied {
			return err
		}
		out, err = loadConcReview(ctx, tx, id)
		return err
	})
	return out, err
}

// ReviewConcentration 超管复核。通过且结论为 pass：解除本单明细的 concentration 暂挂、标记本单复核通过（lock 不再做集中度检查）、
// 可写入白名单买卖对。结论为 fail 时暂挂保留，财务应剔除并重出。
func (s *Service) ReviewConcentration(ctx context.Context, staff Staff, statementID int64, d Decision) (*ConcentrationReview, error) {
	if staff.Role != enum.RoleSuper {
		return nil, httpx.E(httpx.CodeForbidden, "复核需要超管")
	}
	if d.Decision != "approve" && d.Decision != "reject" {
		return nil, httpx.BadRequest("decision 取 approve 或 reject")
	}
	var out *ConcentrationReview
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) (err error) {
		out, err = s.reviewConcentrationTx(ctx, tx, staff, statementID, d, false)
		return err
	})
	return out, err
}

// reviewConcentrationTx 是集中度复核的执行体（oneStep = true 时与提交同一事务：提交即生效，不再写 approval.single_admin_self）。
func (s *Service) reviewConcentrationTx(ctx context.Context, tx pgx.Tx, staff Staff, statementID int64, d Decision, oneStep bool) (*ConcentrationReview, error) {
	var out *ConcentrationReview
	err := func() error {
		st, err := getStmt(ctx, tx, statementID, true)
		if err != nil {
			return err
		}
		var rid, applicant int64
		var concl int16
		var wl *int64
		err = tx.QueryRow(ctx, `SELECT id, conclusion, whitelist_buyer_id, applicant_id FROM statement_concentration_reviews
			WHERE statement_id = $1 AND status = 1 FOR UPDATE`, statementID).Scan(&rid, &concl, &wl, &applicant)
		if db.IsNoRows(err) {
			return httpx.Conflict("该对账单没有待复核的集中度复核")
		}
		if err != nil {
			return err
		}
		if applicant == staff.ID && !oneStep {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "concentration_review.review", "statement", ids.Format(ids.Statement, statementID)); err != nil {
				return err
			}
		}
		status := enum.ApprovalRejected
		if d.Decision == "approve" {
			status = enum.ApprovalApproved
			if concl == 1 {
				// 放行结论按命中的买家各记一条（金额 = 本单该买家成交额），之后 30 天内同一买卖对再命中可由系统引用
				if err := s.recordStatementClearances(ctx, tx, st, applicant, staff.ID); err != nil {
					return err
				}
				rows, err := tx.Query(ctx, `SELECT id FROM settlement_entries WHERE statement_id = $1 AND hold_flags & $2 <> 0`, statementID, enum.HoldConcentration)
				if err != nil {
					return err
				}
				var eids []int64
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						rows.Close()
						return err
					}
					eids = append(eids, id)
				}
				rows.Close()
				for _, id := range eids {
					if _, err := s.ReleaseHold(ctx, tx, id, enum.HoldConcentration); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(ctx, `UPDATE statements SET concentration_reviewed_at = $2 WHERE id = $1`, statementID, s.now()); err != nil {
					return err
				}
				if wl != nil {
					if _, err := tx.Exec(ctx, `INSERT INTO concentration_whitelist (id, seller_id, buyer_id, statement_id, review_note, created_by, reviewed_by)
						VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (seller_id, buyer_id) WHERE revoked_at IS NULL DO NOTHING`,
						ids.New(), st.SellerID, *wl, statementID, nilIfEmpty(d.Note), applicant, staff.ID); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(ctx, `UPDATE risk_events SET status = $2, reviewer_id = $3, review_note = $4, reviewed_at = $5
					WHERE rule_code = 'buyer_concentration' AND dedupe_key = $1 AND status = 1`, "stm:"+ids.Format(ids.Statement, statementID),
					enum.RiskDismissed, staff.ID, nilIfEmpty(d.Note), s.now()); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE statement_concentration_reviews SET status = $2, reviewer_id = $3, review_note = $4, decided_at = $5 WHERE id = $1`,
			rid, status, staff.ID, nilIfEmpty(d.Note), s.now()); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.concentration_review.review", ObjectType: "statement",
			ObjectID: ids.Format(ids.Statement, statementID), After: map[string]any{"decision": d.Decision, "note": d.Note}}); err != nil {
			return err
		}
		out, err = loadConcReview(ctx, tx, rid)
		return err
	}()
	return out, err
}

// recordStatementClearances 把对账单集中度复核放行记成按买卖对的人工放行结论：命中 = 本单带集中度暂挂明细的买家。
func (s *Service) recordStatementClearances(ctx context.Context, tx pgx.Tx, st *Statement, applicant, reviewer int64) error {
	rows, err := tx.Query(ctx, `SELECT e.buyer_id, (SELECT sum(x.gross_amount) FROM settlement_entries x WHERE x.statement_id = $1 AND x.buyer_id = e.buyer_id AND x.type = 1)
		FROM settlement_entries e WHERE e.statement_id = $1 AND e.hold_flags & $2 <> 0 AND e.buyer_id IS NOT NULL GROUP BY e.buyer_id`, st.ID, enum.HoldConcentration)
	if err != nil {
		return err
	}
	type hit struct{ buyer, amount int64 }
	var list []hit
	for rows.Next() {
		var h hit
		var amt *int64
		if err := rows.Scan(&h.buyer, &amt); err != nil {
			rows.Close()
			return err
		}
		if amt != nil {
			h.amount = *amt
		}
		list = append(list, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, h := range list {
		if err := concclear.Record(ctx, tx, concclear.Clearance{SellerID: st.SellerID, BuyerID: h.buyer, Source: concclear.SourceStatement,
			SourceID: st.ID, Amount: h.amount, ApplicantID: applicant, ReviewerID: reviewer, DecidedAt: s.now()}); err != nil {
			return err
		}
	}
	return nil
}
