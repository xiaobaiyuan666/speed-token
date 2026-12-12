package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 对账差异自动 + 例外人工。
//
// 独立任务 billing.diff_autoclose（每 5 分钟），只读已记下的差异、不进入账热路径；差异记下满 15 分钟（给下一轮增量对账补录的时间）后：
//
//	补录一致（reconcile_diff.backfilled）：unpriced（找不到挂牌 / 价格 / 买家）的差异，之后已有这次请求的用量记录、待补录队列里也没有了，
//	    说明下一轮已补录入账，自动关闭（处理方式「仅记录」）。
//	容差关闭（reconcile_diff.tolerance）：单条金额差 ≤ 1 分且 token 差 ≤ 1——
//	    token_mismatch：两路 token 逐项之差合计 ≤ 1，且按该请求价格版本最高单价折算的金额差 ≤ 1 分 → 关闭并解除 mismatch 暂挂（同人工「解除暂挂」）；
//	    amount_mismatch：引擎成本与业务金额差 ≤ 1 分（没有 token 差）→ 关闭（仅记录）；
//	    listing_sum：日对账按挂牌汇总的成本差 ≤ 1 分 → 关闭（仅记录）。
//	持续不一致、要重记、两路缺数的一律留给财务，不自动修、不自动重记。
//	单日合计：当天（北京）「容差关闭」的金额差合计加上这一条超过 reconcile_tolerance_daily_total（1 元）时，当天其余差异全部转人工
//	    （记 automation.breaker_manual 审计；auto_breaker_trips 记一行 recon_tolerance，进「自动处理熔断」待办），次日恢复。
//	内置（原开关 auto_reconcile_diff_close 已删除）。差异不是对用户的结论，不开放人工复核申请。
var (
	ruleDiffBackfilled = automation.Define(automation.Rule{Name: "reconcile_diff.backfilled", Version: 1, Desc: "对账差异在后续已补录入账的自动关闭；单条金额差不超过 1 分且 token 差不超过 1 的标记为「容差关闭」。",
		Label: "对账差异之后已补录一致自动关闭"})
	ruleDiffTolerance = automation.Define(automation.Rule{Name: "reconcile_diff.tolerance", Version: 1, Desc: "对账差异在后续已补录入账的自动关闭；单条金额差不超过 1 分且 token 差不超过 1 的标记为「容差关闭」。",
		Label: "对账差异在容差内自动关闭"})
)

const (
	diffAutoDelay        = 15 * time.Minute
	diffTolMicros        = int64(money.MicrosPerFen) // 单条金额差上限：1 分
	diffTolTokens        = 1
	diffTolDailyKey      = "reconcile_tolerance_daily_total"
	diffTolDailyDefault  = 1_000_000 // 1 元
	diffTolBreakerGroup  = "recon_tolerance"
	diffAutoWindow       = 7 * 24 * time.Hour // 只看近 7 天记下的差异（更早的留给财务，不每轮重扫）
	diffResolveNote      = "note"
	diffResolveRelease   = "release_hold"
	diffResolutionPrefix = "系统核对："
)

// diffAutoBatch 是每轮最多看的差异条数（变量，测试里调小）。
var diffAutoBatch = 2000

// diffCursor 是 AutoCloseDiffs 的续扫位置（created_at, id）：每轮从上一轮停下的地方往后取一批，扫到尽头再从头开始。
// 不这样做的话，留给人工的旧差异（一直找不到价格的 unpriced、超出容差的、缺数的）会每轮占满名额，后面能关的新差异一直轮不到。
// 只存在进程内存里（Service.diffScan）：重启后从头扫，多实例各扫各的也不出错（逐条 FOR UPDATE 判状态）。
type diffCursor struct {
	mu sync.Mutex
	at time.Time
	id int64
}

// DiffAutoResult 是一轮的结果。
type DiffAutoResult struct {
	Backfilled int `json:"backfilled"`
	Tolerance  int `json:"tolerance"`
	Manual     int `json:"manual"`
}

func (s *Service) tolDailyCap(ctx context.Context) int64 {
	if s.Settings == nil {
		return diffTolDailyDefault
	}
	if v, err := s.Settings.Int64(ctx, diffTolDailyKey); err == nil && v >= 0 {
		return v
	}
	return diffTolDailyDefault
}

type openDiff struct {
	id      int64
	kind    int16
	callID  string
	rec     *int64
	detail  []byte
	created time.Time
}

// AutoCloseDiffs 是 billing.diff_autoclose 的一轮。
func (s *Service) AutoCloseDiffs(ctx context.Context) (DiffAutoResult, error) {
	var res DiffAutoResult
	if !automation.Enabled(ctx, s.Settings, ruleDiffTolerance) {
		return res, nil
	}
	now := s.now()
	s.diffScan.mu.Lock()
	defer s.diffScan.mu.Unlock()
	lo := now.Add(-diffAutoWindow)
	curAt, curID := s.diffScan.at, s.diffScan.id
	if curAt.Before(lo) {
		curAt, curID = lo, 0
	}
	rows, err := s.DB.Query(ctx, `SELECT id, kind, litellm_call_id, usage_record_id, detail, created_at FROM reconcile_diffs
		WHERE status = 1 AND created_at < $1 AND created_at > $3 AND (created_at, id) > ($4, $5) ORDER BY created_at, id LIMIT $2`,
		now.Add(-diffAutoDelay), diffAutoBatch, lo, curAt, curID)
	if err != nil {
		return res, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (openDiff, error) {
		var x openDiff
		return x, r.Scan(&x.id, &x.kind, &x.callID, &x.rec, &x.detail, &x.created)
	})
	if err != nil {
		return res, err
	}
	if len(list) < diffAutoBatch {
		s.diffScan.at, s.diffScan.id = time.Time{}, 0 // 扫到尽头：下一轮从头开始
	} else {
		s.diffScan.at, s.diffScan.id = list[len(list)-1].created, list[len(list)-1].id
	}
	for _, d := range list {
		var outcome string
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var st int16
			if err := tx.QueryRow(ctx, `SELECT status FROM reconcile_diffs WHERE id = $1 FOR UPDATE`, d.id).Scan(&st); err != nil || st != 1 {
				return err
			}
			var err error
			outcome, err = s.autoCloseOne(ctx, tx, d, now)
			return err
		})
		if err != nil {
			return res, err
		}
		switch outcome {
		case "backfilled":
			res.Backfilled++
		case "tolerance":
			res.Tolerance++
		case "manual":
			res.Manual++
		}
	}
	return res, nil
}

func absI(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// autoCloseOne 判断一条差异：返回 backfilled / tolerance / manual（熔断转人工）/ 空（不符合，留给财务）。
func (s *Service) autoCloseOne(ctx context.Context, tx pgx.Tx, d openDiff, now time.Time) (string, error) {
	objID := ids.Format(DiffKind, d.id)
	switch d.kind {
	case 3: // unpriced：之后已补录入账
		var recID *int64
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT (SELECT id FROM usage_records WHERE litellm_call_id = $1 ORDER BY request_time DESC LIMIT 1),
				EXISTS (SELECT 1 FROM usage_pending WHERE call_id = $1)`, d.callID).Scan(&recID, &pending); err != nil {
			return "", err
		}
		if recID == nil || pending {
			return "", nil
		}
		note := fmt.Sprintf("%s之后已补录入账（用量记录 %s），差异关闭", diffResolutionPrefix, ids.Format(ids.UsageRecord, *recID))
		if err := closeDiff(ctx, tx, d.id, note, diffResolveNote, ruleDiffBackfilled.Name, now); err != nil {
			return "", err
		}
		_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleDiffBackfilled, ObjectType: "reconcile_diff", ObjectID: objID,
			AuditAction: "reconcile.resolve", Before: map[string]any{"status": "open", "kind": diffKindCodes[d.kind]},
			After: map[string]any{"action": diffResolveNote, "resolution": note},
			Basis: map[string]any{"request_id": d.callID, "usage_record_id": ids.Format(ids.UsageRecord, *recID), "pending": false}}, now)
		return "backfilled", err
	case 1, 2, 4:
		amt, tokens, ok, err := diffSize(ctx, tx, d)
		if err != nil || !ok || amt > diffTolMicros || tokens > diffTolTokens {
			return "", err
		}
		act := automation.Action{Rule: ruleDiffTolerance, ObjectType: "reconcile_diff", ObjectID: objID, Amount: amt, AuditAction: "reconcile.resolve",
			Before: map[string]any{"status": "open", "kind": diffKindCodes[d.kind]},
			Basis:  map[string]any{"amount_diff_micros": amt, "token_diff": tokens, "tolerance_micros": diffTolMicros, "tolerance_tokens": diffTolTokens}}
		over, err := s.tolBreaker(ctx, tx, act, now)
		if err != nil {
			return "", err
		}
		if over {
			return "manual", nil
		}
		action := diffResolveNote
		if d.kind == 1 {
			if d.rec == nil {
				return "", nil
			}
			action = diffResolveRelease
			if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET hold_flags = hold_flags & ~$2::smallint WHERE usage_record_id = $1 AND type IN (1, 2)`,
				*d.rec, enum.HoldMismatch); err != nil {
				return "", err
			}
		}
		note := fmt.Sprintf("%s金额差 %d 微元（≤ 1 分）、token 差 %d（≤ 1），容差关闭", diffResolutionPrefix, amt, tokens)
		if d.kind == 1 {
			note += "，已解除对账暂挂"
		}
		if err := closeDiff(ctx, tx, d.id, note, action, ruleDiffTolerance.Name, now); err != nil {
			return "", err
		}
		act.After = map[string]any{"action": action, "resolution": note}
		_, err = automation.Done(ctx, tx, act, now)
		return "tolerance", err
	}
	return "", nil
}

func closeDiff(ctx context.Context, tx pgx.Tx, id int64, note, action, rule string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE reconcile_diffs SET status = 2, resolution = $2, resolve_action = $3, resolved_by = NULL, resolved_at = $4, auto_rule = $5
		WHERE id = $1`, id, note, action, now, rule)
	return err
}

// diffSize 从差异明细算金额差（微元，向上取整）与 token 差；缺数（两路有一路没 token、找不到价格）返回 ok = false。
func diffSize(ctx context.Context, tx pgx.Tx, d openDiff) (amt, tokens int64, ok bool, err error) {
	switch d.kind {
	case 2:
		var x struct {
			Buyer  *int64 `json:"buyer_cost_micros"`
			Engine *int64 `json:"engine_cost_micros"`
		}
		if json.Unmarshal(d.detail, &x) != nil || x.Buyer == nil || x.Engine == nil {
			return 0, 0, false, nil
		}
		return absI(*x.Buyer - *x.Engine), 0, true, nil
	case 4:
		var x struct {
			Biz *int64 `json:"business_engine_cost_micros"`
			Eng *int64 `json:"spendlogs_spend_micros"`
		}
		if json.Unmarshal(d.detail, &x) != nil || x.Biz == nil || x.Eng == nil {
			return 0, 0, false, nil
		}
		return absI(*x.Biz - *x.Eng), 0, true, nil
	case 1:
		var x struct {
			Booked struct {
				In  *int64 `json:"upstream_in_tokens"`
				Out *int64 `json:"upstream_out_tokens"`
				CR  int64  `json:"cache_read_tokens"`
				CW  int64  `json:"cache_write_tokens"`
			} `json:"booked"`
			Other struct {
				In  int64 `json:"input_tokens"`
				Out int64 `json:"output_tokens"`
				CR  int64 `json:"cache_read_tokens"`
				CW  int64 `json:"cache_write_tokens"`
			} `json:"other"`
		}
		if json.Unmarshal(d.detail, &x) != nil || x.Booked.In == nil || x.Booked.Out == nil || x.Other.In < 0 {
			return 0, 0, false, nil
		}
		tokens = absI(*x.Booked.In-x.Other.In) + absI(*x.Booked.Out-x.Other.Out) + absI(x.Booked.CR-x.Other.CR) + absI(x.Booked.CW-x.Other.CW)
		var top *int64
		if err := tx.QueryRow(ctx, `SELECT GREATEST(p.price_in, p.price_out, p.price_cache_read, p.price_cache_write) FROM usage_records u
			JOIN listing_prices p ON p.id = u.price_id WHERE u.litellm_call_id = $1 ORDER BY u.request_time DESC LIMIT 1`, d.callID).Scan(&top); err != nil {
			if db.IsNoRows(err) {
				return 0, tokens, false, nil
			}
			return 0, 0, false, err
		}
		if top == nil {
			return 0, tokens, false, nil
		}
		// 价格是「微元 / 百万 token」：金额差 = token 差 × 最高单价 ÷ 1,000,000，向上取整
		return (tokens**top + 999_999) / 1_000_000, tokens, true, nil
	}
	return 0, 0, false, nil
}

// tolBreaker 是「容差关闭」的单日合计：超过当天上限返回 true（这一条转人工，记审计；当天第一次时写 auto_breaker_trips）。
func (s *Service) tolBreaker(ctx context.Context, tx pgx.Tx, a automation.Action, now time.Time) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "auto_breaker:"+diffTolBreakerGroup); err != nil {
		return false, err
	}
	day := automation.BeijingDayStart(now)
	limit := s.tolDailyCap(ctx)
	var used int64
	var tripped bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint,
			EXISTS (SELECT 1 FROM auto_breaker_trips WHERE breaker_group = $2 AND day = ($3 AT TIME ZONE 'Asia/Shanghai')::date)
		FROM auto_actions WHERE rule = $1 AND outcome = $4 AND created_at >= $3`, ruleDiffTolerance.Name, diffTolBreakerGroup, day, automation.OutcomeDone).Scan(&used, &tripped); err != nil {
		return false, err
	}
	if !tripped && used+a.Amount <= limit {
		return false, nil
	}
	if !tripped {
		if _, err := tx.Exec(ctx, `INSERT INTO auto_breaker_trips (breaker_group, day, total, cap, tripped_at)
			VALUES ($1, ($2 AT TIME ZONE 'Asia/Shanghai')::date, $3, $4, $5) ON CONFLICT DO NOTHING`, diffTolBreakerGroup, day, used, limit, now); err != nil {
			return false, err
		}
		s.log().Warn("billing.diff_autoclose: 当天容差关闭合计已到上限，其余差异转人工", "used_micros", used, "cap_micros", limit)
		basis := map[string]any{"breaker_group": diffTolBreakerGroup, "daily_used_micros": used, "daily_cap_micros": limit, "amount_micros": a.Amount}
		for k, v := range a.Basis {
			basis[k] = v
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "automation.breaker_manual", ObjectType: a.ObjectType, ObjectID: a.ObjectID,
			After:    map[string]any{"note": "当天「容差关闭」的金额差合计已到上限，当天其余对账差异转财务处理，北京时间次日 0 点恢复"},
			AutoRule: a.Rule.Name, AutoVersion: a.Rule.Version, AutoBasis: basis}); err != nil {
			return false, err
		}
	}
	return true, nil
}
