package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/risk/riskcore"
)

// RuleInvariant 是每日不变式第 14 项不平时的风控规则码。
const RuleInvariant = "acct_invariant"

const (
	// settleLag：一天结束满这么久才按全天生成（最后一笔长事务也提交了；入账事务的 created_at 是事务开始时刻）。
	settleLag = 30 * time.Minute
	// partialLag：当天手工生成时截止到生成时刻往前这么久。
	partialLag = 2 * time.Minute
	// jobBatch：任务每轮最多补生成的天数。
	jobBatch = 31
	// MaxRebuildDays：手工重新生成一次最多的天数。
	MaxRebuildDays = 92
	// defaultVATPPM：acct_output_vat_rate_ppm 读不到时的默认值（6%）。
	defaultVATPPM = 60_000
)

// Service 是会计分录服务。
type Service struct {
	d *app.Deps
	// ledgerFirst：最早有台账那天的 Unix 秒（0 = 还没扫过或没有台账）。台账只追加，本进程扫一次就够
	ledgerFirst atomic.Int64
}

// New 构造服务。
func New(d *app.Deps) *Service { return &Service{d: d} }

func (s *Service) now() time.Time {
	if s.d != nil && s.d.Clock != nil {
		return s.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) log() *slog.Logger {
	if s.d != nil && s.d.Log != nil {
		return s.d.Log
	}
	return slog.Default()
}

func (s *Service) vatRate(ctx context.Context) int64 {
	if s.d != nil && s.d.Settings != nil {
		if v, err := s.d.Settings.Int64(ctx, "acct_output_vat_rate_ppm"); err == nil && v >= 0 && v <= 1_000_000 {
			return v
		}
	}
	return defaultVATPPM
}

// ErrFutureDay 表示要生成的日子还没开始。
var ErrFutureDay = errors.New("accounting: 不能生成还没到的日子")

// GenerateDay 生成（或重新生成）北京时间某天的凭证，返回这一天的汇总。当天未结束时截止到 now − 2 分钟（partial）。
func (s *Service) GenerateDay(ctx context.Context, day time.Time, actor *int64) (*DayDTO, error) {
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	now := s.now()
	from, to := dayRange(day)
	partial := false
	cutoff := to
	if now.Before(to.Add(settleLag)) {
		partial, cutoff = true, now.Add(-partialLag)
		if cutoff.After(to) { // 刚过零点：前一天还没结束满 30 分钟，先截到当天结束，任务稍后按全天重算
			cutoff = to
		}
		if !cutoff.After(from) {
			return nil, ErrFutureDay
		}
	}
	rate := s.vatRate(ctx)
	var out *DayDTO
	err := s.locked(ctx, func(b db.Beginner) error {
		return db.InTxOpts(ctx, b, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
			b, err := collect(ctx, tx, from, cutoff)
			if err != nil {
				return err
			}
			order, err := roleOrder(ctx, tx)
			if err != nil {
				return err
			}
			vs := b.vouchers(order)
			if err := writeDay(ctx, tx, day, cutoff, partial, b, vs, actor, now); err != nil {
				return err
			}
			if err := refreshVAT(ctx, tx, day, rate); err != nil {
				return err
			}
			if err := markStale(ctx, tx, day, now); err != nil { // 导出后又重新生成，标「须整月重导」
				return err
			}
			out, err = getDay(ctx, tx, day)
			return err
		})
	})
	return out, err
}

// genLockKey 是生成凭证的会话级咨询锁（任务在 worker、手工重新生成在 api，同一时刻只有一个在写凭证表）。
const genLockKey int64 = 0x4143435444415953 // "ACCTDAYS"

// locked 在一条独占连接上拿会话级咨询锁后执行 fn（锁在快照之前拿，REPEATABLE READ 的事务看得到前一个写完的结果）。
func (s *Service) locked(ctx context.Context, fn func(b db.Beginner) error) error {
	conn, err := s.d.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, genLockKey); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, genLockKey) }()
	return fn(conn)
}

// pendingDays 是任务该生成的日子：从最早有台账的那天到「结束满 30 分钟」的最近一天，没生成过或只生成过当天未结束版本的。
func (s *Service) pendingDays(ctx context.Context, limit int) ([]time.Time, error) {
	now := s.now()
	var out []time.Time
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		first, err := s.firstDay(ctx, tx)
		if err != nil || first.IsZero() {
			return err
		}
		last := bjDay(now.Add(-settleLag)).AddDate(0, 0, -1) // 结束满 30 分钟的最近一天
		if last.Before(first) {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT g::date FROM generate_series($1::date, $2::date, interval '1 day') g
			WHERE NOT EXISTS (SELECT 1 FROM acct_days d WHERE d.day = g::date AND NOT d.partial) ORDER BY 1 LIMIT $3`,
			first.Format(time.DateOnly), last.Format(time.DateOnly), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d time.Time
			if err := rows.Scan(&d); err != nil {
				return err
			}
			out = append(out, d.UTC())
		}
		return rows.Err()
	})
	return out, err
}

// RunJournal 是 accounting.journal 的一轮：按顺序补生成没生成的日子（每轮最多 31 天），生成了就核对一次。
func (s *Service) RunJournal(ctx context.Context) (int, error) {
	days, err := s.pendingDays(ctx, jobBatch)
	if err != nil || len(days) == 0 {
		return 0, err
	}
	for _, d := range days {
		if _, err := s.GenerateDay(ctx, d, nil); err != nil {
			return 0, fmt.Errorf("生成 %s 的凭证: %w", d.Format(time.DateOnly), err)
		}
	}
	if _, err := s.CheckLatest(ctx); err != nil {
		return len(days), err
	}
	return len(days), nil
}

// ErrRange 是重新生成的日期范围不对（接口返回 400）。
type ErrRange struct{ msg string }

func (e *ErrRange) Error() string { return e.msg }

// Rebuild 手工重新生成 [from, to]（北京时间日期，含两端，最多 92 天；to 可以是今天），之后核对一次。
func (s *Service) Rebuild(ctx context.Context, from, to time.Time, actor int64) ([]DayDTO, *CheckResult, error) {
	if to.Before(from) {
		return nil, nil, &ErrRange{"结束日期不能早于开始日期"}
	}
	if n := int(to.Sub(from).Hours()/24) + 1; n > MaxRebuildDays {
		return nil, nil, &ErrRange{fmt.Sprintf("一次最多重新生成 %d 天", MaxRebuildDays)}
	}
	today := bjDay(s.now())
	if to.After(today) {
		return nil, nil, ErrFutureDay
	}
	var out []DayDTO
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		x, err := s.GenerateDay(ctx, d, &actor)
		if errors.Is(err, ErrFutureDay) {
			break
		}
		if err != nil {
			return out, nil, err
		}
		out = append(out, *x)
	}
	res, err := s.CheckLatest(ctx)
	return out, res, err
}

// CheckLatest 核对截止到最近一个已生成的日子，结果写进 acct_days；不平记风控告警（每天一条）。没有生成过任何日子返回 nil。
func (s *Service) CheckLatest(ctx context.Context) (*CheckResult, error) {
	now := s.now()
	var res *CheckResult
	err := db.InTxOpts(ctx, s.d.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		var day *time.Time
		// 核对到最近一天；中间有「当天未结束」的日子（刚过零点、任务还没按全天重算）时只核对到那一天，免得把过渡状态报成不平
		if err := tx.QueryRow(ctx, `SELECT LEAST(max(day), min(day) FILTER (WHERE partial)) FROM acct_days`).Scan(&day); err != nil || day == nil {
			return err
		}
		var err error
		if res, err = runCheck(ctx, tx, day.UTC(), now); err != nil {
			return err
		}
		detail, _ := json.Marshal(res)
		_, err = tx.Exec(ctx, `UPDATE acct_days SET check_ok = $2, check_detail = $3, checked_at = $4 WHERE day = $1::date`, res.Day, res.OK, detail, now)
		return err
	})
	if err != nil || res == nil || res.OK {
		return res, err
	}
	bad := []map[string]any{}
	for _, it := range res.Items {
		if !it.OK {
			bad = append(bad, map[string]any{"item": it.Name, "ledger_micros": it.Ledger, "gl_micros": it.GL, "diff_micros": it.Diff, "note": it.Note})
		}
	}
	s.log().Error("accounting.invariants: 会计分录与台账不平", "day", res.Day, "failed", bad)
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var subject int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(min(user_id), 0) FROM seller_profiles WHERE is_self_operated`).Scan(&subject); err != nil || subject == 0 {
			return err // 没有平台自营卖家（开发库初始状态）时只记日志、页面标红
		}
		_, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleInvariant, SubjectType: enum.SubjectUser, SubjectID: subject,
			Action: enum.RiskAlert, DedupeKey: "acct:" + now.In(clock.Shanghai).Format(time.DateOnly),
			Evidence: map[string]any{"day": res.Day, "cutoff": res.Cutoff, "failed": bad, "gaps": res.Gaps}})
		return err
	})
	return res, err
}
