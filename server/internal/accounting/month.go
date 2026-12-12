package accounting

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 月度凭证导出包。
//
//	每月 1 日起（任务 accounting.month_package 每小时一轮），上月每一天都已按全天生成、最近一次核对平衡、试算平衡表借贷相等时，
//	系统备好上月的导出包（acct_month_exports 一行：凭证张数、借贷合计、默认格式 = 财务上次导出用的格式，没导出过用通用格式），
//	备好后给财务发一次通知（员工通知中心，带下载入口；不再进待办）。下载由财务点（GET …/month-package，
//	zip 里是凭证 CSV + 试算平衡表 CSV），下载记「已导出」。
//	系统不自动锁月（请注意「导出后不要再重新生成那个月」；月初常有补进上月的台账）：
//	导出后又重新生成该月任何一天时，页面先要确认（rebuild 带 confirm_exported），生成后该月标「导出后有改动，须整月重导」
//	（stale_days 留作记录）；核对平衡后系统自动按最新数据重备导出包（凭证张数、借贷合计、备好时间更新），再通知财务一次重新下载，
//	不进待办；财务重新下载后清掉标记。核对不平照旧推财务待办（每日核对不平），不备包、不自动修。
//	规则内置，没有开关。
var ruleMonthPackage = automation.Define(automation.Rule{Name: "accounting.month_package", Version: 1, Desc: "每月 1 日上月凭证生成并核对平衡后，系统备好导出包并提醒财务下载。",
	Label: "上月凭证核对平衡后自动备好导出包"})

// MonthExport 是 acct_month_exports 的一行。
type MonthExport struct {
	Month          string     `json:"month"` // YYYY-MM
	ReadyAt        time.Time  `json:"ready_at"`
	Vouchers       int        `json:"vouchers"`
	Debit          int64      `json:"debit_micros"`
	Credit         int64      `json:"credit_micros"`
	Balanced       bool       `json:"balanced"`
	Format         string     `json:"format"`
	ExportedAt     *time.Time `json:"exported_at"`
	ExportedFormat *string    `json:"exported_format"`
	StaleAt        *time.Time `json:"stale_at"`   // 导出后有改动，须整月重导
	StaleDays      []string   `json:"stale_days"` // 导出后重新生成过的日子
}

const monthCols = `month, ready_at, vouchers, debit, credit, balanced, format, exported_at, exported_format, stale_at, stale_days`

func scanMonth(row pgx.Row) (*MonthExport, error) {
	var x MonthExport
	var m time.Time
	var days []byte
	if err := row.Scan(&m, &x.ReadyAt, &x.Vouchers, &x.Debit, &x.Credit, &x.Balanced, &x.Format, &x.ExportedAt, &x.ExportedFormat, &x.StaleAt, &days); err != nil {
		return nil, err
	}
	x.Month = m.Format("2006-01")
	x.StaleDays = []string{}
	_ = json.Unmarshal(days, &x.StaleDays)
	return &x, nil
}

func monthStart(d time.Time) time.Time {
	return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// exportedMonths 返回 [from, to] 覆盖到的、已导出过的月份（YYYY-MM）。
func exportedMonths(ctx context.Context, q db.Querier, from, to time.Time) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT to_char(month, 'YYYY-MM') FROM acct_month_exports WHERE exported_at IS NOT NULL AND month >= $1::date AND month <= $2::date ORDER BY 1`,
		monthStart(from).Format(time.DateOnly), monthStart(to).Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// markStale 在生成某天凭证的事务里：该月已导出过、且这次生成在导出之后，标「导出后有改动」并记下这一天。
// stale_at 取最近一次改动的时间（不是第一次）：自动重备（ready_at 更新）之后又改动时，才能再次触发重备。
func markStale(ctx context.Context, tx pgx.Tx, day, now time.Time) error {
	ds := day.Format(time.DateOnly)
	_, err := tx.Exec(ctx, `UPDATE acct_month_exports SET stale_at = $2,
		stale_days = CASE WHEN stale_days ? $3 THEN stale_days ELSE stale_days || to_jsonb($3::text) END, updated_at = now()
		WHERE month = $1::date AND exported_at IS NOT NULL AND exported_at < $2`, monthStart(day).Format(time.DateOnly), now, ds)
	return err
}

// lastFormat 是财务上次导出凭证用的格式（月度导出包或手工导出），没有用 generic。
func lastFormat(ctx context.Context, q db.Querier) string {
	var f *string
	_ = q.QueryRow(ctx, `SELECT f FROM (
			SELECT exported_format AS f, exported_at AS at FROM acct_month_exports WHERE exported_at IS NOT NULL
			UNION ALL
			SELECT after->>'format', created_at FROM audit_logs WHERE action = 'accounting.export' AND object_type = 'acct_voucher'
		) x WHERE f IS NOT NULL ORDER BY at DESC LIMIT 1`).Scan(&f)
	if f != nil {
		if _, ok := exportFormats[*f]; ok {
			return *f
		}
	}
	return "generic"
}

// RunMonthPackage 是 accounting.month_package 的一轮：上月还没备包、全部按全天生成且核对平衡时备包。返回是否备了包。
func (s *Service) RunMonthPackage(ctx context.Context) (bool, error) {
	if err := s.rebuildStalePackages(ctx); err != nil {
		return false, err
	}
	now := s.now()
	first := monthStart(bjDay(now)).AddDate(0, -1, 0)
	last := first.AddDate(0, 1, -1)
	done := false
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct_month_exports WHERE month = $1::date)`, first.Format(time.DateOnly)).Scan(&exists); err != nil || exists {
			return err
		}
		var full, vouchers int
		var debit, credit int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE NOT partial), COALESCE(sum(vouchers), 0)::int, COALESCE(sum(debit), 0)::bigint, COALESCE(sum(credit), 0)::bigint
			FROM acct_days WHERE day >= $1::date AND day <= $2::date`, first.Format(time.DateOnly), last.Format(time.DateOnly)).Scan(&full, &vouchers, &debit, &credit); err != nil {
			return err
		}
		// 应有天数：上月从「最早有台账的那天」起算（之前没有台账、也不会生成）
		fd, err := s.firstDay(ctx, tx)
		if err != nil || fd.IsZero() || fd.After(last) {
			return err
		}
		start := first
		if fd.After(start) {
			start = fd
		}
		if want := int(last.Sub(start).Hours()/24) + 1; full < want {
			return nil // 还有日子没按全天生成
		}
		// 最近一次核对要覆盖到上月最后一天、在该月最后一次生成之后、并且平衡（核对是「截止到某天」的累计口径）
		g, err := monthGateCheck(ctx, tx, first, last)
		if err != nil || g.Reason != "" {
			return err // 核对不平或还没核对到月末：不备包（不平的进「每日核对不平」待办）
		}
		checked, tb := g.CheckDay, g.TB
		format := lastFormat(ctx, tx)
		if _, err := tx.Exec(ctx, `INSERT INTO acct_month_exports (month, ready_at, vouchers, debit, credit, balanced, format) VALUES ($1::date, $2, $3, $4, $5, true, $6)
			ON CONFLICT (month) DO NOTHING`, first.Format(time.DateOnly), now, vouchers, debit, credit, format); err != nil {
			return err
		}
		done = true
		_, err = automation.Done(ctx, tx, automation.Action{Rule: ruleMonthPackage, ObjectType: "acct_month", ObjectID: first.Format("2006-01"),
			AuditAction: "accounting.month_package", After: map[string]any{"vouchers": vouchers, "format": format},
			Basis: map[string]any{"days_full": full, "days_from": start.Format(time.DateOnly), "check_day": checked.Format(time.DateOnly), "check_ok": true,
				"trial_balanced": tb.Balanced, "debit_micros": debit, "credit_micros": credit}}, now)
		return err
	})
	return done, err
}

// rebuildStalePackages：导出后又有改动（stale_at）、改动之后还没重备、现在整月核对平衡的月份，按最新数据重备导出包
// （更新凭证张数、借贷合计、备好时间；stale_at / stale_days 保留到财务重新下载）。员工通知按 stale_at 去重，只推一次。
func (s *Service) rebuildStalePackages(ctx context.Context) error {
	rows, err := s.d.DB.Query(ctx, `SELECT month FROM acct_month_exports WHERE stale_at IS NOT NULL AND ready_at < stale_at ORDER BY month`)
	if err != nil {
		return err
	}
	months, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return err
	}
	for _, m := range months {
		first := monthStart(m)
		last := first.AddDate(0, 1, -1)
		now := s.now()
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			g, err := monthGateCheck(ctx, tx, first, last)
			if err != nil || g.Reason != "" {
				return err // 还没核对平衡：等下一轮
			}
			var vouchers int
			var debit, credit int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(vouchers), 0)::int, COALESCE(sum(debit), 0)::bigint, COALESCE(sum(credit), 0)::bigint
				FROM acct_days WHERE day >= $1::date AND day <= $2::date`, first.Format(time.DateOnly), last.Format(time.DateOnly)).Scan(&vouchers, &debit, &credit); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE acct_month_exports SET ready_at = $2, vouchers = $3, debit = $4, credit = $5, balanced = true, updated_at = now()
				WHERE month = $1::date AND stale_at IS NOT NULL AND ready_at < stale_at`, first.Format(time.DateOnly), now, vouchers, debit, credit)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, AutoRule: ruleMonthPackage.Name, AutoVersion: ruleMonthPackage.Version,
				Action: "accounting.month_package_rebuild", ObjectType: "acct_month", ObjectID: first.Format("2006-01"),
				After: map[string]any{"vouchers": vouchers, "debit_micros": debit, "credit_micros": credit, "check_day": g.CheckDay.Format(time.DateOnly)},
				AutoBasis: map[string]any{"rebuild": true, "vouchers": vouchers, "debit_micros": debit, "credit_micros": credit,
					"check_day": g.CheckDay.Format(time.DateOnly)}})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// monthGate 是一个月的导出包能不能备 / 能不能下载的核对结果（备包时和下载时同一口径）。
type monthGate struct {
	Reason   string // 为空 = 可以；否则是给财务看的原因
	CheckDay time.Time
	TB       *TrialBalance
}

// monthGateCheck：最近一次核对覆盖到 last、晚于该月任何一天的最后一次生成、结果平衡，且该月试算平衡表借贷相等。
func monthGateCheck(ctx context.Context, q db.Querier, first, last time.Time) (monthGate, error) {
	var g monthGate
	var checked, checkedAt, lastGen *time.Time
	var ok *bool
	err := q.QueryRow(ctx, `SELECT day, check_ok, checked_at FROM acct_days WHERE checked_at IS NOT NULL ORDER BY checked_at DESC, day DESC LIMIT 1`).Scan(&checked, &ok, &checkedAt)
	if err != nil && !db.IsNoRows(err) {
		return g, err
	}
	if err := q.QueryRow(ctx, `SELECT max(generated_at) FROM acct_days WHERE day >= $1::date AND day <= $2::date`,
		first.Format(time.DateOnly), last.Format(time.DateOnly)).Scan(&lastGen); err != nil {
		return g, err
	}
	switch {
	case checked == nil || checked.UTC().Before(last):
		g.Reason = "本月尚未核对完成"
		return g, nil
	case lastGen != nil && checkedAt.Before(*lastGen):
		g.Reason = "本月存在未核对的重新生成记录，核对后可下载"
		return g, nil
	case ok == nil || !*ok:
		g.Reason = "最近一次核对不一致，排查并重新生成、核对一致后可下载"
		return g, nil
	}
	g.CheckDay = checked.UTC()
	tb, err := trialBalance(ctx, q, first)
	if err != nil {
		return g, err
	}
	g.TB = tb
	if !tb.Balanced {
		g.Reason = "试算平衡表借贷不平，排查后可下载"
	}
	return g, nil
}

// MonthStatus 是会计分录首页「本月状态」。
type MonthStatus struct {
	Month         string         `json:"month"`          // 本月 YYYY-MM
	GeneratedTo   *string        `json:"generated_to"`   // 已按全天生成到哪天
	PartialDay    *string        `json:"partial_day"`    // 当天未结束、只生成到当时的那天
	MissingDays   []string       `json:"missing_days"`   // 本月到昨天为止还没生成的日子
	LastCheck     *CheckResult   `json:"last_check"`     // 最近一次核对
	LastMonth     string         `json:"last_month"`     // 上月 YYYY-MM
	Package       *MonthExport   `json:"package"`        // 上月导出包（没备好为空）
	PackageNote   string         `json:"package_note"`   // 没备好的原因
	PackageBlock  string         `json:"package_block"`  // 备好了但现在不能下载的原因（备包后又重新生成、核对不平等）
	Recent        []*MonthExport `json:"recent"`         // 近 6 个月的导出包
	DefaultFormat string         `json:"default_format"` // 导出默认格式（记住上次）
	AutoPackage   bool           `json:"auto_package"`   // 自动备包（内置，恒为 true；保留字段兼容）
}

// GET /api/admin/accounting/month-status（本月状态）
func (s *Service) handleMonthStatus(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	now := s.now()
	today := bjDay(now)
	first := monthStart(today)
	out := MonthStatus{Month: first.Format("2006-01"), LastMonth: first.AddDate(0, -1, 0).Format("2006-01"), MissingDays: []string{}, Recent: []*MonthExport{},
		AutoPackage: true}
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT max(day) FILTER (WHERE NOT partial)::text, max(day) FILTER (WHERE partial)::text FROM acct_days WHERE day >= $1::date`,
			first.Format(time.DateOnly)).Scan(&out.GeneratedTo, &out.PartialDay); err != nil {
			return err
		}
		fd, err := s.firstDay(ctx, tx)
		if err != nil {
			return err
		}
		if !fd.IsZero() && today.After(first) {
			rows, err := tx.Query(ctx, `SELECT g::date::text FROM generate_series(GREATEST($1::date, $3::date), $2::date, interval '1 day') g
				WHERE NOT EXISTS (SELECT 1 FROM acct_days d WHERE d.day = g::date AND NOT d.partial) ORDER BY 1`,
				first.Format(time.DateOnly), today.AddDate(0, 0, -1).Format(time.DateOnly), fd.Format(time.DateOnly))
			if err != nil {
				return err
			}
			if out.MissingDays, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
		}
		var detail []byte
		err = tx.QueryRow(ctx, `SELECT check_detail FROM acct_days WHERE checked_at IS NOT NULL ORDER BY checked_at DESC, day DESC LIMIT 1`).Scan(&detail)
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if len(detail) > 0 {
			out.LastCheck = &CheckResult{}
			_ = json.Unmarshal(detail, out.LastCheck)
		}
		rows, err := tx.Query(ctx, `SELECT `+monthCols+` FROM acct_month_exports ORDER BY month DESC LIMIT 6`)
		if err != nil {
			return err
		}
		for rows.Next() {
			x, err := scanMonth(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out.Recent = append(out.Recent, x)
			if x.Month == out.LastMonth {
				out.Package = x
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out.DefaultFormat = lastFormat(ctx, tx)
		if out.Package != nil {
			lm := first.AddDate(0, -1, 0)
			g, err := monthGateCheck(ctx, tx, lm, first.AddDate(0, 0, -1))
			if err != nil {
				return err
			}
			out.PackageBlock = g.Reason
		}
		if out.Package == nil {
			switch {
			case out.LastCheck != nil && !out.LastCheck.OK:
				out.PackageNote = "最近一次核对不平，查明后才会备好导出包"
			default:
				out.PackageNote = "上月凭证尚未完成核对，完成后将自动生成导出包"
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// GET /api/admin/accounting/month-package?month=YYYY-MM[&format=]（财务下载月度导出包 zip：凭证 CSV + 试算平衡表 CSV；记「已导出」，清掉「导出后有改动」）
func (s *Service) handleMonthPackage(w http.ResponseWriter, r *http.Request) error {
	actor, err := staffID(r)
	if err != nil {
		return err
	}
	m, err := time.Parse("2006-01", r.URL.Query().Get("month"))
	if err != nil {
		return httpx.BadRequest("month 格式为 YYYY-MM")
	}
	first := monthStart(m)
	last := first.AddDate(0, 1, -1)
	ctx := r.Context()
	x, err := scanMonth(s.d.DB.QueryRow(ctx, `SELECT `+monthCols+` FROM acct_month_exports WHERE month = $1::date`, first.Format(time.DateOnly)))
	if db.IsNoRows(err) {
		return httpx.NotFound("这个月的导出包还没备好（要整月按全天生成且核对平衡）")
	}
	if err != nil {
		return err
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = x.Format
	}
	header, ok := exportFormats[format]
	if !ok {
		return httpx.BadRequest("format 取 generic、kingdee 或 yonyou")
	}
	// 读数据到记「已导出」全程拿生成凭证的咨询锁：中间不会有哪天被重新生成，
	// 否则财务拿到的是旧数据、标记却被清成「已导出、没有改动」。
	var buf bytes.Buffer
	var tb *TrialBalance
	err = s.locked(ctx, func(b db.Beginner) error {
		sk, err := s.unstableDays(ctx, first, last)
		if err != nil {
			return err
		}
		if len(sk) > 0 {
			return httpx.Conflict(fmt.Sprintf("这个月还有 %d 天没按全天生成（如 %s：%s），生成后再下载", len(sk), sk[0].Day, sk[0].Reason))
		}
		// 备包之后又重新生成、核对不平的，下载时照样拦（备包那一刻的核对结果不算数）
		g, err := monthGateCheck(ctx, s.d.DB, first, last)
		if err != nil {
			return err
		}
		if g.Reason != "" {
			return httpx.Conflict(g.Reason)
		}
		tb = g.TB
		vouchers, n, err := voucherCSV(ctx, s.d.DB, voucherFilter{from: first, to: last}, format, header, nil)
		if err != nil {
			return err
		}
		if err := writeZip(&buf, s.now(), []zipFile{{fmt.Sprintf("凭证_%s_%s.csv", first.Format("200601"), format), vouchers}, {"试算平衡表_" + tb.Month + ".csv", trialCSV(tb)}}); err != nil {
			return err
		}
		now := s.now()
		return db.InTx(ctx, b, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE acct_month_exports SET exported_at = $2, exported_by = $3, exported_format = $4, stale_at = NULL, stale_days = '[]', updated_at = now()
				WHERE month = $1::date`, first.Format(time.DateOnly), now, actor, format); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "accounting.export", ObjectType: "acct_voucher", ObjectID: first.Format(time.DateOnly) + "~" + last.Format(time.DateOnly),
				After: map[string]any{"format": format, "vouchers": n, "month_package": true, "trial_balanced": tb.Balanced, "was_stale": x.StaleAt != nil}})
		})
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vouchers.zip"; filename*=UTF-8''%s`, urlEscape("凭证导出包_"+tb.Month+".zip")))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
	return nil
}

type zipFile struct {
	name string
	data []byte
}

func writeZip(buf *bytes.Buffer, mod time.Time, files []zipFile) error {
	zw := zip.NewWriter(buf)
	for _, f := range files {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: mod, Flags: 0x800}) // 0x800：文件名 UTF-8
		if err != nil {
			return err
		}
		if _, err := fw.Write(f.data); err != nil {
			return err
		}
	}
	return zw.Close()
}
