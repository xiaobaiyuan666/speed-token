package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 服务费返还、保证金登记、平台科目过账、不变量检查。

// ---- 服务费返还 ----

// FeeRebate 是对外的服务费返还。
type FeeRebate struct {
	ID           string              `json:"id"`
	SellerID     string              `json:"seller_id"`
	SellerName   *string             `json:"seller_name,omitempty"` // 卖家名称（昵称、企业名称或脱敏手机号）
	Period       string              `json:"period"`
	BaseMicros   int64               `json:"base_amount_micros"`
	RebateMicros int64               `json:"rebate_amount_micros"`
	RuleNote     *string             `json:"rule_note"`
	Detail       json.RawMessage     `json:"detail"`
	EntryID      *string             `json:"entry_id"`
	Status       enum.ApprovalStatus `json:"status"`
	CreatedBy    *string             `json:"created_by"`
	CreatedName  *string             `json:"created_by_name"` // 后台账号显示名（display_name，未设为 username）
	ReviewedBy   *string             `json:"reviewed_by"`
	ReviewedName *string             `json:"reviewed_by_name"`
	ReviewNote   *string             `json:"review_note"`
	CreatedAt    time.Time           `json:"created_at"`
	DecidedAt    *time.Time          `json:"decided_at"`
}

func loadRebate(ctx context.Context, q db.Querier, id int64) (*FeeRebate, error) {
	var r FeeRebate
	var rid, seller int64
	var period time.Time
	var entry, cb, rb *int64
	var status int16
	err := q.QueryRow(ctx, `SELECT id, seller_id, period, base_amount, rebate_amount, rule_note, detail, entry_id, status, created_by, reviewed_by,
		review_note, created_at, decided_at, `+StaffNameSQL("fee_rebates.created_by")+`, `+StaffNameSQL("fee_rebates.reviewed_by")+`, `+market.AdminAccountNameSQL("fee_rebates.seller_id")+` FROM fee_rebates WHERE id = $1`, id).Scan(&rid, &seller, &period, &r.BaseMicros, &r.RebateMicros,
		&r.RuleNote, &r.Detail, &entry, &status, &cb, &rb, &r.ReviewNote, &r.CreatedAt, &r.DecidedAt, &r.CreatedName, &r.ReviewedName, &r.SellerName)
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("服务费返还不存在")
	}
	if err != nil {
		return nil, err
	}
	r.ID, r.SellerID, r.Period, r.Status = ids.Format(ids.FeeRebate, rid), ids.Format(ids.User, seller), period.Format("2006-01"), enum.ApprovalStatus(status)
	if entry != nil {
		v := ids.Format(ids.SettlementEntry, *entry)
		r.EntryID = &v
	}
	if cb != nil {
		v := ids.Format(ids.Staff, *cb)
		r.CreatedBy = &v
	}
	if rb != nil {
		v := ids.Format(ids.Staff, *rb)
		r.ReviewedBy = &v
	}
	return &r, nil
}

// staffNameOf 查一个后台账号的显示名（不存在为 nil）。
func staffNameOf(ctx context.Context, q db.Querier, id int64) (*string, error) {
	var v *string
	if err := q.QueryRow(ctx, `SELECT `+StaffNameSQL("$1::bigint"), id).Scan(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// StaffNameSQL 是后台账号显示名的子查询（display_name，未设时 username；不存在为 NULL），col 是存 staff.id 的列或参数。
// 列名要带表名（staff 自己也有 created_by 列，不带会被解析成 staff.created_by）。
func StaffNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

// RebateCalc 是按 10.5 计算的返还。
type RebateCalc struct {
	Base, Rebate, MinRatePPM, CapLeft int64
	Deals                             int
	WindowEnd                         time.Time
}

// ComputeRebate 计算卖家某期的返还：（生效费率 − 平台默认行 min_rate_ppm）× 符合条件的成交额，限前 rebate_gmv_cap 元成交
// 或卖出能力开通后 rebate_days 天，以先到者为准。符合条件的成交不含关联交易（有未排除的线索）、被暂挂或冲正的明细、探针。
func (s *Service) ComputeRebate(ctx context.Context, q db.Querier, sellerID int64, p Period) (*RebateCalc, error) {
	c := &RebateCalc{}
	err := q.QueryRow(ctx, `SELECT min_rate_ppm FROM service_fee_rules WHERE scope = 1 AND status = 2 AND effective_from <= $1
		AND (effective_to IS NULL OR effective_to > $1) ORDER BY effective_from DESC LIMIT 1`, s.now()).Scan(&c.MinRatePPM)
	if db.IsNoRows(err) {
		return nil, httpx.Conflict("缺少生效的平台默认服务费率")
	}
	if err != nil {
		return nil, err
	}
	var start time.Time
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT min(sg.signed_at) FROM agreement_signatures sg JOIN agreements a ON a.id = sg.agreement_id
		WHERE sg.user_id = $1 AND a.kind = $2), (SELECT created_at FROM seller_profiles WHERE user_id = $1), now())`, sellerID,
		enum.AgreementSeller).Scan(&start); err != nil {
		return nil, err
	}
	c.WindowEnd = start.AddDate(0, 0, int(s.int64Setting(ctx, keyRebateDays, 90)))
	var used int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(base_amount), 0) FROM fee_rebates WHERE seller_id = $1 AND status IN (1, 2) AND period <> $2`,
		sellerID, p.FirstDay()).Scan(&used); err != nil {
		return nil, err
	}
	c.CapLeft = max(0, s.int64Setting(ctx, keyRebateGMVCap, 200_000_000_000)-used)
	rows, err := q.Query(ctx, `SELECT e.gross_amount, e.platform_fee FROM settlement_entries e
		WHERE e.seller_id = $1 AND e.type = 1 AND e.status <> 4 AND e.hold_flags = 0 AND e.settle_at >= $2 AND e.settle_at < $3 AND e.settle_at < $4
		  AND NOT EXISTS (SELECT 1 FROM settlement_entries r WHERE r.reverses_entry_id = e.id AND r.type = 3)
		  AND NOT EXISTS (SELECT 1 FROM related_party_links l WHERE l.buyer_id = e.buyer_id AND l.seller_id = e.seller_id AND l.status <> $5)
		ORDER BY e.settle_at, e.id`, sellerID, p.Start().UTC(), p.EndExclusive(), c.WindowEnd, enum.RiskDismissed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() && c.Base < c.CapLeft {
		var gross, fee int64
		if err := rows.Scan(&gross, &fee); err != nil {
			return nil, err
		}
		floor, err := money.MulPPM(money.Micros(gross), money.PPM(c.MinRatePPM))
		if err != nil {
			return nil, err
		}
		r := max(0, fee-int64(floor))
		take := min(gross, c.CapLeft-c.Base)
		if take < gross && gross > 0 {
			r = money.DivRoundHalfUp(r*take, gross)
		}
		c.Base += take
		c.Rebate += r
		c.Deals++
	}
	return c, rows.Err()
}

// RequestRebate 财务发起服务费返还：按 10.5 计算；amount 非 0 时以它为准（不能超过计算值）。
// 返还在出对账单时由系统按规则直接生成（RunAutoRebate）；这里只用于财务酌情调低的情形。单管理员模式下发起即生效（不再待复核）。
func (s *Service) RequestRebate(ctx context.Context, staff Staff, sellerID int64, p Period, amount int64, note string) (*FeeRebate, error) {
	var out *FeeRebate
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := s.ComputeRebate(ctx, tx, sellerID, p)
		if err != nil {
			return err
		}
		rebate := c.Rebate
		if amount != 0 {
			if amount < 0 || amount > c.Rebate {
				return httpx.BadRequest(fmt.Sprintf("返还金额不能超过按规则计算的 %d 微元", c.Rebate))
			}
			rebate = amount
		}
		if rebate == 0 {
			return httpx.Conflict("本期没有符合条件的返还")
		}
		detail, _ := json.Marshal(rebateDetail(c))
		id := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO fee_rebates (id, seller_id, period, base_amount, rebate_amount, rule_note, detail, status, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8)`, id, sellerID, p.FirstDay(), c.Base, rebate, nilIfEmpty(note), detail, staff.ID)
		if db.IsUniqueViolation(err, "") {
			return httpx.Conflict("该卖家本期已有待复核或已通过的返还")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "fee_rebate.request", ObjectType: "fee_rebate", ObjectID: ids.Format(ids.FeeRebate, id),
			After: map[string]any{"seller_id": ids.Format(ids.User, sellerID), "period": p.String(), "rebate_micros": rebate}}); err != nil {
			return err
		}
		// 发起即生效（复核人记同一人），同一事务生成返还明细；多人模式留待复核
		applied, err := approval.Submit(ctx, tx, "fee_rebate.review", "fee_rebate", ids.Format(ids.FeeRebate, id), func() (e error) {
			out, e = s.reviewRebateTx(ctx, tx, staff, id, Decision{Decision: "approve"}, true)
			return e
		})
		if err != nil || applied {
			return err
		}
		out, err = loadRebate(ctx, tx, id)
		return err
	})
	return out, err
}

func rebateDetail(c *RebateCalc) map[string]any {
	return map[string]any{"min_rate_ppm": c.MinRatePPM, "deals": c.Deals, "cap_left_micros": c.CapLeft,
		"window_end": c.WindowEnd, "computed_micros": c.Rebate, "base_micros": c.Base}
}

// ReviewRebate 超管复核返还；通过时生成 rebate 明细（gross 0、服务费 −r、卖家应结 +r，生成即可用），
// 该期对账单未锁定的立即剔除并重出，使返还随当期应结一起结算。
func (s *Service) ReviewRebate(ctx context.Context, staff Staff, id int64, d Decision) (*FeeRebate, error) {
	if staff.Role != enum.RoleSuper {
		return nil, httpx.E(httpx.CodeForbidden, "复核需要超管")
	}
	if d.Decision != "approve" && d.Decision != "reject" {
		return nil, httpx.BadRequest("decision 取 approve 或 reject")
	}
	var out *FeeRebate
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) (err error) {
		out, err = s.reviewRebateTx(ctx, tx, staff, id, d, false)
		return err
	})
	return out, err
}

// reviewRebateTx 是复核的执行体（oneStep = true 时与发起同一事务：发起即生效，不再写 approval.single_admin_self）。
func (s *Service) reviewRebateTx(ctx context.Context, tx pgx.Tx, staff Staff, id int64, d Decision, oneStep bool) (*FeeRebate, error) {
	var seller, rebate int64
	var cb *int64
	var period time.Time
	var status int16
	err := tx.QueryRow(ctx, `SELECT seller_id, rebate_amount, created_by, period, status FROM fee_rebates WHERE id = $1 FOR UPDATE`, id).
		Scan(&seller, &rebate, &cb, &period, &status)
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("服务费返还不存在")
	}
	if err != nil {
		return nil, err
	}
	if status != enum.ApprovalPending {
		return nil, httpx.Conflict("该返还已复核")
	}
	if cb != nil && *cb == staff.ID && !oneStep {
		if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "fee_rebate.review", "fee_rebate", ids.Format(ids.FeeRebate, id)); err != nil {
			return nil, err
		}
	}
	if d.Decision == "reject" {
		if _, err := tx.Exec(ctx, `UPDATE fee_rebates SET status = 3, reviewed_by = $2, review_note = $3, decided_at = $4 WHERE id = $1`,
			id, staff.ID, nilIfEmpty(d.Note), s.now()); err != nil {
			return nil, err
		}
	} else if err := s.applyRebateTx(ctx, tx, id, seller, rebate, Period{period.Year(), period.Month()}, staff.ID, d.Note, true); err != nil {
		return nil, err
	}
	if err := audit.Write(ctx, tx, audit.Entry{Action: "fee_rebate.review", ObjectType: "fee_rebate", ObjectID: ids.Format(ids.FeeRebate, id),
		After: map[string]any{"decision": d.Decision, "note": d.Note}}); err != nil {
		return nil, err
	}
	return loadRebate(ctx, tx, id)
}

// applyRebateTx 生成返还明细（gross 0、服务费 −r、卖家应结 +r，生成即可用）并把返还置为已通过；reviewer 为 0 = 系统。
// regenerate 为 true 时该期对账单未锁定的立即剔除并重出（出单时由系统生成的不用：紧接着出的对账单会收录这条明细）。
func (s *Service) applyRebateTx(ctx context.Context, tx pgx.Tx, id, seller, rebate int64, p Period, reviewer int64, note string, regenerate bool) error {
	eid := ids.New()
	now := s.now()
	if _, err := tx.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, gross_amount, platform_fee, seller_income, status,
		release_at, settle_at, released_at) VALUES ($1, $2, $3, 0, $4, $5, $6, $7, $8, $7)`,
		eid, seller, enum.EntryRebate, -rebate, rebate, enum.EntryReleased, now, p.Start().UTC()); err != nil {
		return err
	}
	e, err := lockEntry(ctx, tx, eid)
	if err != nil {
		return err
	}
	if err := s.postEntries(ctx, tx, []*Entry{e}); err != nil {
		return err
	}
	var rv any
	if reviewer != 0 {
		rv = reviewer
	}
	if _, err := tx.Exec(ctx, `UPDATE fee_rebates SET status = 2, reviewed_by = $2, review_note = $3, decided_at = $4, entry_id = $5 WHERE id = $1`,
		id, rv, nilIfEmpty(note), now, eid); err != nil {
		return err
	}
	if !regenerate {
		return nil
	}
	var sid int64
	err = tx.QueryRow(ctx, `SELECT id FROM statements WHERE seller_id = $1 AND period_start = $2 AND status IN (1, 2, 3)`, seller, p.FirstDay()).Scan(&sid)
	if err == nil {
		_, err = s.regenerateTx(ctx, tx, sid, "服务费返还入账")
		return err
	}
	if db.IsNoRows(err) {
		return nil
	}
	return err
}

// ruleAutoRebate：出对账单时系统按 10.5 计算并直接生成服务费返还。
var ruleAutoRebate = automation.Define(automation.Rule{Name: "fee_rebate.auto", Version: 1,
	Desc:  "每月出对账单时，系统按服务费返还规则（生效费率高于平台最低费率的部分 × 符合条件的成交额，限前若干成交额或开通后若干天）计算并直接生成返还，随当期对账单结算；卖家有未排除的关联交易线索或进行中的违约认定的跳过，由财务核实后发起。",
	Label: "服务费返还按规则自动生成", Fund: true})

// autoRebateTx 在出对账单的事务里（buildStatement 之前）为卖家生成本期服务费返还。
// 本期已出过对账单的、已有待复核 / 已通过的、计算为 0 的、缺平台默认费率的不生成；有未排除的关联交易线索或进行中的违约认定的跳过并记审计（财务核实后手动发起）。
func (s *Service) autoRebateTx(ctx context.Context, tx pgx.Tx, sellerID int64, p Period) error {
	var exists, related, investigation bool
	if err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM fee_rebates WHERE seller_id = $1 AND period = $2 AND status IN (1, 2))
			  OR EXISTS (SELECT 1 FROM statements WHERE seller_id = $1 AND period_start = $2 AND status <> $4),
			EXISTS (SELECT 1 FROM related_party_links WHERE seller_id = $1 AND status <> $3),
			EXISTS (SELECT 1 FROM seller_case_holds h JOIN settlement_entries e ON e.id = h.entry_id WHERE e.seller_id = $1 AND h.released_at IS NULL)`,
		sellerID, p.FirstDay(), enum.RiskDismissed, enum.StatementVoided).Scan(&exists, &related, &investigation); err != nil {
		return err
	}
	if exists {
		return nil
	}
	c, err := s.ComputeRebate(ctx, tx, sellerID, p)
	var he *httpx.Error
	if errors.As(err, &he) {
		return nil // 缺生效的平台默认费率：没有可比的最低费率，不生成
	}
	if err != nil {
		return err
	}
	if c.Rebate <= 0 {
		return nil
	}
	if related || investigation {
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "fee_rebate.auto_skip", ObjectType: "user",
			ObjectID: ids.Format(ids.User, sellerID), After: map[string]any{"period": p.String(), "computed_micros": c.Rebate,
				"related_party_lead": related, "investigation": investigation, "note": "有关联交易线索或进行中的违约认定，返还待财务核实后发起"}})
	}
	detail := rebateDetail(c)
	dj, _ := json.Marshal(detail)
	id := ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO fee_rebates (id, seller_id, period, base_amount, rebate_amount, rule_note, detail, status)
		VALUES ($1, $2, $3, $4, $5, '系统按规则生成', $6, 1)`, id, sellerID, p.FirstDay(), c.Base, c.Rebate, dj); err != nil {
		return err
	}
	if err := s.applyRebateTx(ctx, tx, id, sellerID, c.Rebate, p, 0, "", false); err != nil {
		return err
	}
	_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleAutoRebate, ObjectType: "fee_rebate", ObjectID: ids.Format(ids.FeeRebate, id),
		UserID: sellerID, Amount: c.Rebate, AuditAction: "fee_rebate.auto", Basis: detail,
		After: map[string]any{"seller_id": ids.Format(ids.User, sellerID), "period": p.String(), "rebate_micros": c.Rebate, "status": "approved"}}, s.now())
	return err
}

// ---- 保证金 ----

// RegisterDeposit 登记保证金缴纳（in）或退还（out）。金额到分；退还不超过当前保证金。
func (s *Service) RegisterDeposit(ctx context.Context, staff Staff, userID int64, direction string, amount int64, note string) (Balances, error) {
	if amount <= 0 || !money.IsFenMultiple(money.Micros(amount)) {
		return Balances{}, httpx.BadRequest("金额须为正数且精确到分")
	}
	if strings.TrimSpace(note) == "" {
		return Balances{}, httpx.BadRequest("必须填写说明（凭证、协议依据）")
	}
	var typ int16
	signed := amount
	switch direction {
	case "in":
		typ = enum.SLDepositIn
	case "out":
		typ, signed = enum.SLDepositOut, -amount
	default:
		return Balances{}, httpx.BadRequest("direction 取 in 或 out")
	}
	var out Balances
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return httpx.NotFound("用户不存在")
		}
		k, err := openBook(ctx, tx, userID)
		if err != nil {
			return err
		}
		ref := ids.New()
		if err := k.post(ctx, enum.SADeposit, typ, signed, enum.RefDeposit, ref); err != nil {
			if errors.Is(err, ErrInsufficient) {
				return httpx.Conflict("退还金额超过当前保证金")
			}
			return err
		}
		out = k.bal
		return audit.Write(ctx, tx, audit.Entry{Action: "seller.deposit_" + direction, ObjectType: "user", ObjectID: ids.Format(ids.User, userID),
			After: map[string]any{"amount_micros": amount, "note": note, "deposit_micros": k.bal.Deposit}})
	})
	return out, err
}

// ---- 平台科目过账 ----

// platformLag 是平台科目过账的安全延迟：只过账 created_at 早于它的 platform_ledgers（长事务晚提交的行不会被跳过）。
const platformLag = 2 * time.Minute

// PostPlatformAccounts 按「科目 × 分钟」把 platform_ledgers 过账到 platform_accounts（单写者）。
func (s *Service) PostPlatformAccounts(ctx context.Context) error {
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT code, posted_through FROM platform_accounts ORDER BY code FOR UPDATE`)
		if err != nil {
			return err
		}
		marks := map[string]int64{}
		var codes []string
		for rows.Next() {
			var c string
			var p int64
			if err := rows.Scan(&c, &p); err != nil {
				rows.Close()
				return err
			}
			marks[c] = p
			codes = append(codes, c)
		}
		rows.Close()
		cut := s.now().Add(-platformLag)
		for _, c := range codes {
			var sum, maxID int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0), COALESCE(max(id), 0) FROM platform_ledgers
				WHERE account_code = $1 AND id > $2 AND created_at < $3`, c, marks[c], cut).Scan(&sum, &maxID); err != nil {
				return err
			}
			if maxID == 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE platform_accounts SET balance = balance + $2, posted_through = $3, updated_at = now() WHERE code = $1`,
				c, sum, maxID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- 不变量 ----

// Violation 是一条不变量不一致。
type Violation struct {
	Check    string `json:"check"`
	Subject  string `json:"subject"`
	Expected int64  `json:"expected"`
	Actual   int64  `json:"actual"`
}

// CheckInvariants 核对：
//  1. 卖家每个科目：seller_balances = seller_ledgers 之和；
//  2. 卖家资金恒等式：pending + payable + requested + settled + transferred + deposit − debt = Σ 已过账明细 seller_income + 保证金登记 + 卖家侧调账；
//  3. 平台科目：platform_accounts.balance = 已过账的 platform_ledgers 之和；
//  4. 服务费收入（本模块按批次写的部分）= Σ 已过账明细的 platform_fee；
//  5. 未被占用的可用额不为负（对账单应结不超过可用）。
func (s *Service) CheckInvariants(ctx context.Context) ([]Violation, error) {
	var out []Violation
	add := func(check, subject string, exp, act int64) {
		out = append(out, Violation{check, subject, exp, act})
	}
	rows, err := s.DB.Query(ctx, `SELECT b.seller_id, a.account, b.pending, b.payable, b.requested, b.settled, b.transferred, b.debt, b.deposit,
		COALESCE(a.total, 0) FROM seller_balances b
		LEFT JOIN (SELECT seller_id, account, sum(amount) total FROM seller_ledgers GROUP BY seller_id, account) a ON a.seller_id = b.seller_id
		ORDER BY b.seller_id`)
	if err != nil {
		return nil, err
	}
	sums := map[int64]map[int16]int64{}
	bals := map[int64]Balances{}
	for rows.Next() {
		var sid int64
		var account *int16
		var b Balances
		var total int64
		if err := rows.Scan(&sid, &account, &b.Pending, &b.Payable, &b.Requested, &b.Settled, &b.Transferred, &b.Debt, &b.Deposit, &total); err != nil {
			rows.Close()
			return nil, err
		}
		bals[sid] = b
		if sums[sid] == nil {
			sums[sid] = map[int16]int64{}
		}
		if account != nil {
			sums[sid][*account] = total
		}
	}
	rows.Close()
	for sid, b := range bals {
		for a := range accountCol {
			if v := *b.ptr(a); v != sums[sid][a] {
				add("seller_balance_vs_ledger:"+enum.SellerAccount(a).Code(), ids.Format(ids.User, sid), sums[sid][a], v)
			}
		}
	}
	rows, err = s.DB.Query(ctx, `SELECT b.seller_id, b.pending + b.payable + b.requested + b.settled + b.transferred + b.deposit - b.debt,
		COALESCE((SELECT sum(seller_income) FROM settlement_entries e WHERE e.seller_id = b.seller_id AND e.posted_batch_id IS NOT NULL), 0)
		+ COALESCE((SELECT sum(amount) FROM seller_ledgers l WHERE l.seller_id = b.seller_id AND l.type IN ($1, $2)), 0)
		+ COALESCE((SELECT sum(CASE WHEN l.account = $4 THEN -l.amount ELSE l.amount END) FROM seller_ledgers l
		            WHERE l.seller_id = b.seller_id AND l.ref_type = $3), 0)
		FROM seller_balances b`, enum.SLDepositIn, enum.SLDepositOut, enum.RefAdjustment, enum.SADebt)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sid, lhs, rhs int64
		if err := rows.Scan(&sid, &lhs, &rhs); err != nil {
			rows.Close()
			return nil, err
		}
		if lhs != rhs {
			add("seller_funds_identity", ids.Format(ids.User, sid), rhs, lhs)
		}
	}
	rows.Close()
	rows, err = s.DB.Query(ctx, `SELECT a.code, a.balance, COALESCE((SELECT sum(amount) FROM platform_ledgers l WHERE l.account_code = a.code
		AND l.id <= a.posted_through), 0) FROM platform_accounts a`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var code string
		var bal, sum int64
		if err := rows.Scan(&code, &bal, &sum); err != nil {
			rows.Close()
			return nil, err
		}
		if bal != sum {
			add("platform_account_vs_ledger", code, sum, bal)
		}
	}
	rows.Close()
	var feeLedger, feeEntries int64
	if err := s.DB.QueryRow(ctx, `SELECT COALESCE((SELECT sum(amount) FROM platform_ledgers WHERE account_code = $1 AND ref_type = $2), 0),
		COALESCE((SELECT sum(platform_fee) FROM settlement_entries WHERE posted_batch_id IS NOT NULL), 0)`, enum.PAFeeIncome, enum.RefPostBatch).
		Scan(&feeLedger, &feeEntries); err != nil {
		return nil, err
	}
	if feeLedger != feeEntries {
		add("fee_income_vs_entries", enum.PAFeeIncome, feeEntries, feeLedger)
	}
	for sid := range bals {
		used, err := committedNetOfHolds(ctx, s.DB, sid)
		if err != nil {
			return nil, err
		}
		if b := bals[sid]; b.Payable < used {
			add("payable_covers_statements", ids.Format(ids.User, sid), used, b.Payable)
		}
	}
	return out, nil
}

// RunInvariants 是 settlement.invariants：不一致时记错误日志并返回错误（任务失败计入告警）。
func (s *Service) RunInvariants(ctx context.Context) error {
	v, err := s.CheckInvariants(ctx)
	if err != nil {
		return err
	}
	invariantViolations.Add(float64(len(v)))
	for _, x := range v {
		s.Log.Error("settlement invariant violated", "check", x.Check, "subject", x.Subject, "expected", x.Expected, "actual", x.Actual)
	}
	if len(v) > 0 {
		return fmt.Errorf("settlement: %d 项不变量不一致", len(v))
	}
	return nil
}
