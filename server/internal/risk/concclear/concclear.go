// Package concclear 是集中度复核的「白名单」：引用 30 天内的人工放行结论自动放行。
//
//	人工放行结论（concentration_clearances）：对账单集中度复核（财务发起、超管复核）结论 pass 且复核通过时，按命中的每个买家各记一条；
//	收入转入集中度命中、财务复核通过时，按超过阈值的每个买家各记一条。金额是原放行那一笔里这个买家的金额。
//
//	再次命中时（对账单锁定前检查 settlement.concentrationCheck、收入转入 wallet.CreateTransfer；内置，没有开关），
//	每个命中的买家都满足下列条件才整笔自动放行（任一买家不满足 = 整笔照旧人工，两人）：
//	  ① 同一买卖对 concentration_clear_days（35，方案写 30：月度对账单相隔 30～31 天，30 天会让相邻两期刚好错过）天内有人工放行结论；
//	     对账单（原本两人复核）只认两人结论，收入转入的一人结论不能拿来放行对账单；
//	     单管理员模式下没有两人结论，按一人结论引用；
//	  ② 结论之后没有新关联信号：四项强信号（riskcore.MatchPair，含同一关联账户组）为空；这对买卖没有未排除的关联线索；
//	     没有待确认 / 已确认的疑似关联；买卖任一方在结论之后没有新加入关联账户组；
//	  ③ 本笔这个买家的金额 ≤ 原放行金额 × concentration_clear_single_ppm（1.5 倍）；
//	  ④ 引用同一结论自动放行的累计 + 本笔 ≤ 原放行金额 × concentration_clear_total_ppm（3 倍）；
//	  ⑤ 第 2 节第 4 条：同一买卖对 7 天内被这条规则自动放行 3 次，第 4 次起转人工（反复出现）。
//	放行记 auto_actions（规则 concentration.auto_clear，资金类）+ 审计（actor=系统、引用的结论、倍数与累计）。
//	内置规则；原「上月集中度自动放行汇总」待办删除（是报表不是待办，处理记录里可查）。
//
// 只依赖 platform、automation、riskcore，settlement 与 wallet 都能引用。
package concclear

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
)

// Rule 的规则。
var Rule = automation.Define(automation.Rule{Name: "concentration.auto_clear", Version: 1, Desc: "集中度检查命中时，若同一买卖双方在有效期内有人工放行结论、无新的关联迹象，且本笔不超过原放行金额 1.5 倍、累计不超过 3 倍，系统沿用原结论自动放行。",
	Label: "沿用近期人工复核结论自动通过", Fund: true})

// 放行结论的来源（concentration_clearances.source）。
const (
	SourceStatement int16 = 1 // 对账单集中度复核
	SourceTransfer  int16 = 2 // 收入转入集中度复核
)

// Clearance 是一条人工放行结论。
type Clearance struct {
	SellerID, BuyerID int64
	Source            int16
	SourceID          int64
	Amount            int64
	ApplicantID       int64 // 0 = 没有发起人（收入转入复核是一人）
	ReviewerID        int64
	DecidedAt         time.Time
}

// Record 记一条人工放行结论（同一来源同一买家只记一次）。
func Record(ctx context.Context, q db.Querier, c Clearance) error {
	if c.Amount <= 0 || c.ReviewerID == 0 {
		return nil
	}
	var app any
	if c.ApplicantID != 0 {
		app = c.ApplicantID
	}
	_, err := q.Exec(ctx, `INSERT INTO concentration_clearances (id, seller_id, buyer_id, source, source_id, amount, applicant_id, reviewer_id, decided_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (source, source_id, buyer_id) DO NOTHING`,
		ids.New(), c.SellerID, c.BuyerID, c.Source, c.SourceID, c.Amount, app, c.ReviewerID, c.DecidedAt)
	return err
}

// Params 是自动放行的阈值。
type Params struct {
	Days      int64
	SinglePPM int64
	TotalPPM  int64
}

// LoadParams 读阈值（缺设置用 35 天、1.5 倍、3 倍）。
func LoadParams(ctx context.Context, st *settings.Store) Params {
	p := Params{Days: 35, SinglePPM: 1_500_000, TotalPPM: 3_000_000}
	if st == nil {
		return p
	}
	if v, err := st.Int64(ctx, "concentration_clear_days"); err == nil && v >= 1 && v <= 90 {
		p.Days = v
	}
	if v, err := st.Int64(ctx, "concentration_clear_single_ppm"); err == nil && v >= 0 && v <= 10_000_000 {
		p.SinglePPM = v
	}
	if v, err := st.Int64(ctx, "concentration_clear_total_ppm"); err == nil && v >= 0 && v <= 20_000_000 {
		p.TotalPPM = v
	}
	return p
}

// Input 是一次命中里的一个买家。
type Input struct {
	SellerID, BuyerID int64
	Amount            int64  // 本笔里这个买家的金额（对账单 = 本单该买家成交额；转入 = 本次动用的该买家收入）
	ObjectType        string // statement / income_transfer
	ObjectID          string
}

// Decision 是一个买家的判定。
type Decision struct {
	Input
	OK          bool
	Reason      string // 不能自动放行的原因（中文）
	ClearanceID int64
	Basis       map[string]any
}

// ObjectStatement 是对账单集中度复核的对象类型（Input.ObjectType）。
const ObjectStatement = "statement"

// RequiresTwoPerson 返回这类对象原本的集中度复核是不是两人（对账单 = 财务发起、超管复核）。
// 两人场景只能引用两人做出的结论，一人结论不能顶替两人复核（方案第 2 节「系统不能算双人复核里的一个人」、「其余保留两人」）。
// 单管理员模式下不按两人要求（见 Evaluate）。
func RequiresTwoPerson(objectType string) bool { return objectType == ObjectStatement }

// ppmOf 返回 amount × ppm ÷ 1,000,000（向下取整，大数不溢出）。
func ppmOf(amount, ppm int64) int64 {
	v := new(big.Int).Mul(big.NewInt(amount), big.NewInt(ppm))
	return v.Quo(v, big.NewInt(1_000_000)).Int64()
}

func yuan(v int64) string { return "¥" + money.FormatYuan(money.Micros(v), 2) }

// Evaluate 判一个买家能不能自动放行；q 必须是业务事务（引用的结论行加锁，防并发把累计冲过 3 倍）。
// 是内置规则，没有开关。只有「反复出现」会写记录（automation.Escalate）。
func Evaluate(ctx context.Context, q db.Querier, st *settings.Store, in Input, now time.Time) (Decision, error) {
	d := Decision{Input: in, Basis: map[string]any{"seller_id": ids.Format(ids.User, in.SellerID), "buyer_id": ids.Format(ids.User, in.BuyerID),
		"amount_micros": in.Amount}}
	p := LoadParams(ctx, st)
	d.Basis["clear_days"], d.Basis["single_ppm"], d.Basis["total_ppm"] = p.Days, p.SinglePPM, p.TotalPPM
	// 审查修正：引用的结论不能比本次场景要求的复核人数少。对账单集中度复核原本是「财务发起、超管复核」两人，
	// 只认两人结论（applicant_id 不为空且与 reviewer_id 不同）；收入转入原本一人复核，两种来源的结论都能引用（从严到宽）。
	// 单管理员模式下对账单集中度复核也是一个人点一次（发起即生效），两人结论不存在，按一人结论引用，否则规则永远放行不了。
	twoPerson := RequiresTwoPerson(in.ObjectType) && !approval.SingleAdmin(ctx, q)
	d.Basis["requires_two_person"] = twoPerson
	rows, err := q.Query(ctx, `SELECT id, amount, used_amount, decided_at, source, source_id FROM concentration_clearances
		WHERE seller_id = $1 AND buyer_id = $2 AND decided_at > $3
		  AND (NOT $4::boolean OR (applicant_id IS NOT NULL AND applicant_id <> reviewer_id))
		ORDER BY decided_at DESC, id DESC LIMIT 5 FOR UPDATE`,
		in.SellerID, in.BuyerID, now.Add(-time.Duration(p.Days)*24*time.Hour), twoPerson)
	if err != nil {
		return d, err
	}
	type cl struct {
		id, amount, used, srcID int64
		at                      time.Time
		src                     int16
	}
	var list []cl
	for rows.Next() {
		var c cl
		if err := rows.Scan(&c.id, &c.amount, &c.used, &c.at, &c.src, &c.srcID); err != nil {
			rows.Close()
			return d, err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return d, err
	}
	if len(list) == 0 {
		d.Reason = fmt.Sprintf("这对买卖 %d 天内没有人工复核放行的结论", p.Days)
		if twoPerson {
			d.Reason = fmt.Sprintf("这对买卖 %d 天内没有两人复核放行的结论（收入转入的一人复核结论不能用来放行对账单）", p.Days)
		}
		return d, nil
	}
	var pick *cl
	for i := range list {
		c := &list[i]
		if in.Amount > ppmOf(c.amount, p.SinglePPM) {
			if d.Reason == "" {
				d.Reason = fmt.Sprintf("本笔 %s 超过原放行 %s 的 %.1f 倍", yuan(in.Amount), yuan(c.amount), float64(p.SinglePPM)/1e6)
			}
			continue
		}
		if c.used+in.Amount > ppmOf(c.amount, p.TotalPPM) {
			if d.Reason == "" {
				d.Reason = fmt.Sprintf("引用同一结论自动放行的累计 %s 加本笔会超过原放行 %s 的 %.1f 倍", yuan(c.used), yuan(c.amount), float64(p.TotalPPM)/1e6)
			}
			continue
		}
		pick = c
		break
	}
	if pick == nil {
		return d, nil
	}
	d.Reason = ""
	d.Basis["clearance_id"], d.Basis["clearance_amount_micros"], d.Basis["clearance_used_micros"] = ids.Format(ids.ConcClearance, pick.id), pick.amount, pick.used
	d.Basis["clearance_decided_at"], d.Basis["clearance_source"] = pick.at, map[int16]string{SourceStatement: "statement_review", SourceTransfer: "transfer_review"}[pick.src]
	// ② 新关联信号
	matches, err := riskcore.MatchPair(ctx, q, in.BuyerID, in.SellerID)
	if err != nil {
		return d, err
	}
	if len(matches) > 0 {
		d.Reason = "买卖双方命中关联强信号：" + matches[0].Detail
		return d, nil
	}
	var links, suspects, joined bool
	if err := q.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM related_party_links WHERE buyer_id = $1 AND seller_id = $2 AND status <> $4),
			EXISTS (SELECT 1 FROM account_suspects WHERE user_a = LEAST($1::bigint, $2::bigint) AND user_b = GREATEST($1::bigint, $2::bigint) AND status IN (1, 2)),
			EXISTS (SELECT 1 FROM account_group_members WHERE node_kind = 1 AND node_id IN ($1, $2) AND joined_at > $3)`,
		in.BuyerID, in.SellerID, pick.at, enum.RiskDismissed).Scan(&links, &suspects, &joined); err != nil {
		return d, err
	}
	switch {
	case links:
		d.Reason = "这对买卖有未排除的关联交易线索"
	case suspects:
		d.Reason = "这对买卖在疑似关联名单里"
	case joined:
		d.Reason = "放行结论之后，买家或卖家新加入了关联账户组"
	}
	if d.Reason != "" {
		return d, nil
	}
	// ⑤ 反复出现
	key := fmt.Sprintf("pair:%d:%d", in.SellerID, in.BuyerID)
	rep, err := automation.Repeated(ctx, q, st, Rule, key, now)
	if err != nil {
		return d, err
	}
	if rep.Over() {
		if err := automation.Escalate(ctx, q, automation.Action{Rule: Rule, ObjectType: in.ObjectType, ObjectID: in.ObjectID, RepeatKey: key,
			UserID: in.SellerID, Amount: in.Amount, Basis: d.Basis}, rep, now); err != nil {
			return d, err
		}
		d.Reason = fmt.Sprintf("反复出现：%d 天内这对买卖已被系统自动放行 %d 次", rep.WindowDays, rep.Count)
		return d, nil
	}
	d.OK, d.ClearanceID = true, pick.id
	d.Basis["single_cap_micros"], d.Basis["total_cap_micros"] = ppmOf(pick.amount, p.SinglePPM), ppmOf(pick.amount, p.TotalPPM)
	return d, nil
}

// Apply 对判定通过的买家记自动放行：引用的结论累计加本笔、auto_actions + 审计（actor=系统）。
func Apply(ctx context.Context, q db.Querier, d Decision, now time.Time) error {
	if !d.OK || d.ClearanceID == 0 {
		return fmt.Errorf("concclear: 没有通过判定")
	}
	if _, err := q.Exec(ctx, `UPDATE concentration_clearances SET used_amount = used_amount + $2, used_count = used_count + 1 WHERE id = $1`,
		d.ClearanceID, d.Amount); err != nil {
		return err
	}
	_, err := automation.Done(ctx, q, automation.Action{Rule: Rule, ObjectType: d.ObjectType, ObjectID: d.ObjectID,
		RepeatKey: fmt.Sprintf("pair:%d:%d", d.SellerID, d.BuyerID), UserID: d.SellerID, Amount: d.Amount,
		AuditAction: "concentration.auto_clear", After: map[string]any{"buyer_id": ids.Format(ids.User, d.BuyerID), "cleared": true}, Basis: d.Basis}, now)
	return err
}

// EvaluateAll 判一次命中里的全部买家：全部通过才返回 ok；否则 reasons 列出每个没通过的买家与原因。
func EvaluateAll(ctx context.Context, q db.Querier, st *settings.Store, list []Input, now time.Time) (ok bool, decisions []Decision, reasons []string, err error) {
	if len(list) == 0 {
		return false, nil, nil, nil
	}
	ok = true
	for _, in := range list {
		d, err := Evaluate(ctx, q, st, in, now)
		if err != nil {
			return false, nil, nil, err
		}
		decisions = append(decisions, d)
		if !d.OK {
			ok = false
			reasons = append(reasons, ids.Format(ids.User, in.BuyerID)+"："+d.Reason)
		}
	}
	return ok, decisions, reasons, nil
}
