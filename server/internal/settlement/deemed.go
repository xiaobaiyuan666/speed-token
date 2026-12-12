package settlement

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 卖家对账单逾期视为确认。
//
//	照平台采购对账单与词元所：出单后第 3 天、到期前 1 天（默认第 6 天）提醒，第 statement_deemed_confirm_days（7）天仍未确认、
//	也没提异议的，系统按《卖家服务协议》视为确认（规则 statement.deemed_confirm，审计 actor=系统），接着照常走自动锁定。
//	视为确认后 statement_late_dispute_workdays（5）个工作日内卖家仍可提异议：不改对账单状态（可能已经锁定、付款），
//	进财务待办；财务核实后用调账更正、滚入下期（或维持原单），结论通知卖家。
//
//	这是协议条款：规则内置（不再有开关，需设置 statement_deemed_agreement_version）；
//	statement_deemed_agreement_version 填含此条款的《卖家服务协议》版本号，且这一版已生效、该卖家签过这一版（或之后的版本），才对他的对账单生效。任一条件不满足，照旧
//	「不确认就不能结算」，提醒文案也照旧（第 3、7 天）。起算点 = 出单时间、卖家签这一版的时间、这一版生效时间、财务维持原单
//	退回待确认的时间里最晚的那个。

var ruleDeemedConfirm = automation.Define(automation.Rule{Name: "statement.deemed_confirm", Version: 1, Desc: "卖家对账单出单后第 7 天仍未确认且未提出异议的，系统按《卖家服务协议》视为确认（之后 5 个工作日内仍可提出异议，更正计入下期）；须设置「视为确认条款所在协议版本」，卖家签署该版本后才适用。",
	Label: "对账单逾期未确认视为确认（《卖家服务协议》）"})

const (
	keyDeemedDays      = "statement_deemed_confirm_days"
	keyDeemedAgreement = "statement_deemed_agreement_version"
	keyLateDisputeDays = "statement_late_dispute_workdays"
)

// deemedTerms 是视为确认当前的生效情况。
type deemedTerms struct {
	On            bool   // 协议版本已填且已生效
	Off           string // 不生效的原因（展示用）
	Days          int
	Version       string
	EffectiveFrom time.Time
}

func (s *Service) deemedTerms(ctx context.Context, q db.Querier) (deemedTerms, error) {
	t := deemedTerms{Days: int(s.int64Setting(ctx, keyDeemedDays, 7))}
	if t.Days < 1 || t.Days > 60 {
		t.Days = 7
	}
	var v string
	if s.Settings != nil {
		_ = s.Settings.Get(ctx, keyDeemedAgreement, &v)
	}
	t.Version = strings.TrimSpace(v)
	if t.Version == "" {
		t.Off = "没有填写含「视为确认」条款的卖家协议版本"
		return t, nil
	}
	err := q.QueryRow(ctx, `SELECT effective_from FROM agreements WHERE kind = $1 AND version = $2`, enum.AgreementSeller, t.Version).Scan(&t.EffectiveFrom)
	if db.IsNoRows(err) {
		t.Off = "卖家协议版本 " + t.Version + " 不存在"
		return t, nil
	}
	if err != nil {
		return t, err
	}
	if t.EffectiveFrom.After(s.now()) {
		t.Off = "卖家协议版本 " + t.Version + " 还没生效"
		return t, nil
	}
	t.On = true
	return t, nil
}

// signedAt 返回卖家签这一版（或之后生效的版本）卖家协议的最早时间；没签返回 nil。
func (t deemedTerms) signedAt(ctx context.Context, q db.Querier, sellerID int64) (*time.Time, error) {
	var at *time.Time
	err := q.QueryRow(ctx, `SELECT min(s.signed_at) FROM agreement_signatures s JOIN agreements a ON a.id = s.agreement_id
		WHERE s.user_id = $1 AND a.kind = $2 AND a.effective_from >= $3`, sellerID, enum.AgreementSeller, t.EffectiveFrom).Scan(&at)
	return at, err
}

// deadline 返回这张待确认对账单视为确认的时刻；不适用（条款没生效、卖家没签）返回 nil。
func (t deemedTerms) deadline(ctx context.Context, q db.Querier, st *Statement) (*time.Time, map[string]any, error) {
	if !t.On {
		return nil, nil, nil
	}
	signed, err := t.signedAt(ctx, q, st.SellerID)
	if err != nil || signed == nil {
		return nil, nil, err
	}
	from := st.CreatedAt
	for _, x := range []*time.Time{st.ConfirmClockFrom, signed, &t.EffectiveFrom} {
		if x != nil && x.After(from) {
			from = *x
		}
	}
	d := from.Add(time.Duration(t.Days) * 24 * time.Hour)
	basis := map[string]any{"issued_at": st.CreatedAt, "clock_from": from, "signed_at": *signed, "agreement_version": t.Version,
		"agreement_effective_from": t.EffectiveFrom, "deemed_days": t.Days, "deadline": d}
	if st.ConfirmClockFrom != nil {
		basis["restarted_at"] = *st.ConfirmClockFrom
	}
	return &d, basis, nil
}

func (s *Service) lateDisputeDays(ctx context.Context) int {
	n := int(s.int64Setting(ctx, keyLateDisputeDays, 5))
	if n < 1 || n > 30 {
		n = 5
	}
	return n
}

// LateDisputeUntil 返回视为确认的对账单还能提异议的截止时间。
func (s *Service) LateDisputeUntil(ctx context.Context, st *Statement) *time.Time {
	if st.DeemedConfirmedAt == nil {
		return nil
	}
	u := market.AddWorkdays(*st.DeemedConfirmedAt, s.lateDisputeDays(ctx))
	return &u
}

// RunDeemedConfirm 是任务 settlement.deemed_confirm 的一轮：返回本轮视为确认的张数。
func (s *Service) RunDeemedConfirm(ctx context.Context) (int, error) {
	t, err := s.deemedTerms(ctx, s.DB)
	if err != nil || !t.On {
		return 0, err
	}
	// 先按出单时间粗筛（起算点只会更晚），再逐张精算
	rows, err := s.DB.Query(ctx, `SELECT id FROM statements st WHERE status = $1 AND created_at <= $2
		AND EXISTS (SELECT 1 FROM agreement_signatures s JOIN agreements a ON a.id = s.agreement_id
			WHERE s.user_id = st.seller_id AND a.kind = $3 AND a.effective_from >= $4)
		ORDER BY created_at, id LIMIT 200`, enum.StatementPendingConfirm, s.now().Add(-time.Duration(t.Days)*24*time.Hour),
		enum.AgreementSeller, t.EffectiveFrom)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		ok, err := s.deemOne(ctx, t, id)
		if err != nil {
			s.Log.Warn("settlement.deemed_confirm", "statement", id, "err", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

func (s *Service) deemOne(ctx context.Context, t deemedTerms, id int64) (bool, error) {
	done := false
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		done = false
		st, err := getStmt(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if st.Status != enum.StatementPendingConfirm {
			return nil
		}
		now := s.now()
		dl, basis, err := t.deadline(ctx, tx, st)
		if err != nil || dl == nil || now.Before(*dl) {
			return err
		}
		al, acc, _, err := s.loadPrefs(ctx, tx, st.SellerID)
		if err != nil {
			return err
		}
		var accArg any
		if acc != 0 {
			accArg = acc
		}
		if _, err := tx.Exec(ctx, `UPDATE statements SET status = $2, confirmed_at = $3, deemed_confirmed_at = $3, after_lock = $4, after_lock_account = $5
			WHERE id = $1`, id, enum.StatementConfirmed, now, al, accArg); err != nil {
			return err
		}
		until := market.AddWorkdays(now, s.lateDisputeDays(ctx))
		basis["late_dispute_until"], basis["late_dispute_workdays"], basis["payable_micros"] = until, s.lateDisputeDays(ctx), st.Totals.Payable
		oid := ids.Format(ids.Statement, id)
		if _, err := automation.Done(ctx, tx, automation.Action{Rule: ruleDeemedConfirm, ObjectType: "statement", ObjectID: oid, UserID: st.SellerID,
			AuditAction: "statement.confirm", Before: map[string]any{"status": "pending_confirm"},
			After: map[string]any{"status": "confirmed", "deemed": true, "after_lock": afterLockCodes[al]}, Basis: basis}, now); err != nil {
			return err
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: st.SellerID, Kind: notify.KindStatementRemind, Title: "对账单已视为确认",
			Body: fmt.Sprintf("对账单 %s 出具后 %d 天内没有确认也没有提异议，已按《卖家服务协议》（%s 版）视为确认，接下来照常锁定、结算。"+
				"如有异议，%s 前仍可在「对账单与结算」里提出，核实后更正金额计入下一期对账单。", st.No, t.Days, t.Version,
				until.In(clock.Shanghai).Format("2006-01-02 15:04")),
			Target: "/sell/statements?tab=statements", DedupeKey: "stm:" + oid + ":deemed"}); err != nil {
			return err
		}
		done = true
		return nil
	})
	return done, err
}

// remindDays 是待确认提醒的天数（视为确认对这个卖家生效时：第 3 天、到期前 1 天；否则照旧第 3、7 天）。
func (s *Service) remindDays(t deemedTerms) (normal []int, deemed []int) {
	normal = []int{3, 7}
	if t.On {
		last := t.Days - 1
		deemed = []int{3}
		if last > 3 {
			deemed = append(deemed, last)
		}
	}
	return
}

// ---- 视为确认后的异议 ----

// LateDispute 是 statement_late_disputes 一行的对外形式。
type LateDispute struct {
	ID             string     `json:"id"`
	StatementID    string     `json:"statement_id"`
	Note           string     `json:"note"`
	Attachments    []string   `json:"attachments"`
	Status         string     `json:"status"` // pending / corrected / maintained
	ResolutionNote *string    `json:"resolution_note"`
	AdjustmentID   *string    `json:"adjustment_id"`
	ResolvedAt     *time.Time `json:"resolved_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

var lateStatusCodes = map[int16]string{1: "pending", 2: "corrected", 3: "maintained"}

func latestLateDispute(ctx context.Context, q db.Querier, statementID int64) (*LateDispute, error) {
	var x LateDispute
	var id, sid int64
	var st int16
	var adj *int64
	err := q.QueryRow(ctx, `SELECT id, statement_id, note, attachments, status, resolution_note, adjustment_id, resolved_at, created_at
		FROM statement_late_disputes WHERE statement_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, statementID).
		Scan(&id, &sid, &x.Note, &x.Attachments, &st, &x.ResolutionNote, &adj, &x.ResolvedAt, &x.CreatedAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	x.ID, x.StatementID, x.Status = ids.Format(ids.LateDispute, id), ids.Format(ids.Statement, sid), lateStatusCodes[st]
	if x.Attachments == nil {
		x.Attachments = []string{}
	}
	if adj != nil {
		v := ids.Format(ids.Adjustment, *adj)
		x.AdjustmentID = &v
	}
	return &x, nil
}

// SellerLateDispute 卖家对视为确认的对账单在期限内提异议（说明必填，附件 0–3 个）。不改对账单状态，进财务待办。
func (s *Service) SellerLateDispute(ctx context.Context, sellerID, id int64, note string, attachments ...string) (*Statement, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, httpx.BadRequest("提异议必须填写说明")
	}
	if len([]rune(note)) > 2000 {
		return nil, httpx.BadRequest("说明不超过 2000 字")
	}
	keys := normalizeKeys(attachments...)
	if len(keys) > MaxAttachments {
		return nil, httpx.BadRequest("附件最多 3 个")
	}
	var out *Statement
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		st, err := getStmt(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if st.SellerID != sellerID {
			return httpx.NotFound("对账单不存在")
		}
		if st.DeemedConfirmedAt == nil {
			return httpx.Conflict("只有系统视为确认的对账单可以在确认后提异议；待确认的请直接提异议")
		}
		if until := s.LateDisputeUntil(ctx, st); s.now().After(*until) {
			return httpx.Conflict(fmt.Sprintf("视为确认后的异议期已于 %s 结束", until.In(clock.Shanghai).Format("2006-01-02 15:04")))
		}
		if err := requireOwnedKeys(ctx, tx, sellerID, keys); err != nil {
			return err
		}
		lid := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO statement_late_disputes (id, statement_id, seller_id, note, attachments, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			lid, id, sellerID, note, keys, s.now())
		if db.IsUniqueViolation(err, "statement_late_disputes_open_uq") {
			return httpx.Conflict("这张对账单已有一条异议在等财务处理")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.late_dispute", ObjectType: "statement", ObjectID: ids.Format(ids.Statement, id),
			After: map[string]any{"late_dispute_id": ids.Format(ids.LateDispute, lid), "note": note, "attachments": keys, "status": enum.StatementStatus(st.Status).Code()}}); err != nil {
			return err
		}
		out = st
		return nil
	})
	return out, err
}

// ResolveLateDispute 财务处理视为确认后的异议：correct 已用调账更正（滚入下期，可填调账单号）/ maintain 维持原单。说明必填，结论通知卖家。
func (s *Service) ResolveLateDispute(ctx context.Context, staff Staff, statementID int64, decision, note, adjustmentID string) (*Statement, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, httpx.BadRequest("请写处理说明")
	}
	code := map[string]int16{"correct": 2, "maintain": 3}[decision]
	if code == 0 {
		return nil, httpx.BadRequest("decision 取 correct（已调账更正，滚入下期）或 maintain（维持原单）")
	}
	var adj any
	var out *Statement
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		st, err := getStmt(ctx, tx, statementID, true)
		if err != nil {
			return err
		}
		var lid int64
		err = tx.QueryRow(ctx, `SELECT id FROM statement_late_disputes WHERE statement_id = $1 AND status = 1 FOR UPDATE`, statementID).Scan(&lid)
		if db.IsNoRows(err) {
			return httpx.Conflict("这张对账单没有待处理的异议")
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(adjustmentID) != "" {
			if code != 2 {
				return httpx.BadRequest("维持原单不需要调账单")
			}
			aid, err := ids.Parse(ids.Adjustment, strings.TrimSpace(adjustmentID))
			if err != nil {
				return httpx.BadRequest("调账单号格式不对")
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM adjustments WHERE id = $1 AND target_type = 2 AND target_id = $2)`, aid, st.SellerID).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return httpx.BadRequest("调账单不存在或不是这个卖家的卖出收入调账")
			}
			adj = aid
		}
		if _, err := tx.Exec(ctx, `UPDATE statement_late_disputes SET status = $2, resolution_note = $3, adjustment_id = $4, resolved_by = $5, resolved_at = $6
			WHERE id = $1`, lid, code, note, adj, staff.ID, s.now()); err != nil {
			return err
		}
		oid := ids.Format(ids.Statement, statementID)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "statement.late_dispute.resolve", ObjectType: "statement", ObjectID: oid,
			After: map[string]any{"late_dispute_id": ids.Format(ids.LateDispute, lid), "decision": decision, "note": note, "adjustment_id": adjustmentID}}); err != nil {
			return err
		}
		body := fmt.Sprintf("你对对账单 %s 提的异议已处理：维持原单。说明：%s", st.No, note)
		if code == 2 {
			body = fmt.Sprintf("你对对账单 %s 提的异议已核实，差额已调账更正，计入下一期对账单。说明：%s", st.No, note)
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: st.SellerID, Kind: notify.KindStatementAnswered, Title: "对账单异议已处理",
			Body: body, Target: "/sell/statements?tab=statements"}); err != nil {
			return err
		}
		out = st
		return nil
	})
	return out, err
}

// statementDeemedDTO 补对账单 DTO 的视为确认字段。
func (s *Service) statementDeemedDTO(ctx context.Context, q db.Querier, st *Statement, d *StatementDTO) error {
	d.DeemedConfirmedAt = st.DeemedConfirmedAt
	if st.DeemedConfirmedAt != nil {
		d.LateDisputeUntil = s.LateDisputeUntil(ctx, st)
		d.CanLateDispute = s.now().Before(*d.LateDisputeUntil)
	}
	ld, err := latestLateDispute(ctx, q, st.ID)
	if err != nil {
		return err
	}
	d.LateDispute = ld
	if ld != nil && ld.Status == "pending" {
		d.CanLateDispute = false
	}
	if st.Status == enum.StatementPendingConfirm {
		t, err := s.deemedTerms(ctx, q)
		if err != nil {
			return err
		}
		if dl, _, err := t.deadline(ctx, q, st); err != nil {
			return err
		} else if dl != nil {
			d.DeemedDeadline = dl
		}
	}
	if st.ConcAutoAt != nil {
		d.ConcentrationAutoAt = st.ConcAutoAt
	}
	return nil
}

func ptrTime(t time.Time) *time.Time { return &t }
