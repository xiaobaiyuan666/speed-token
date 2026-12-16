package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// 对账：只按 litellm_call_id 匹配；SpendLogs 不是权威，只核对与补录。
//
//	增量：每分钟，窗口 [now − 15 分钟, now − 1 分钟]，每次全窗重扫，靠幂等键去重；keyset 游标（PullUsage）。
//	日对账：每日 03:00（北京时间）之后，范围「前一自然日 + 当日前 15 分钟」，逐笔比对 + 自动补录；
//	        之后按 listing 汇总比较 Σengine_cost 与 Σspend（只比两边都有的 call id），超过 recon_tolerance 记差异、当日该 listing 不置已对平；
//	        其余当日明细 booked → reconciled（只有 reconciled 才能到期变 released）。

// RunStats 是一次对账的计数（写 reconcile_runs）。
type RunStats struct {
	Scanned      int
	Backfilled   int
	Mismatched   int
	CallbackOnly int
	AmountDiff   int64
}

func (s *Service) startRun(ctx context.Context, kind int16, from, to time.Time) (int64, error) {
	id := ids.New()
	_, err := s.DB.Exec(ctx, `INSERT INTO reconcile_runs (id, kind, window_start, window_end, started_at) VALUES ($1, $2, $3, $4, $5)`,
		id, kind, from, to, s.now())
	return id, err
}

func (s *Service) finishRun(ctx context.Context, id int64, st RunStats) error {
	_, err := s.DB.Exec(ctx, `UPDATE reconcile_runs SET scanned = $2, backfilled = $3, mismatched = $4, callback_only = $5, amount_diff = $6,
		finished_at = $7 WHERE id = $1`, id, st.Scanned, st.Backfilled, st.Mismatched, st.CallbackOnly, st.AmountDiff, s.now())
	return err
}

// Watermark 返回增量对账已完成的水位（最近一次完成的增量对账的 window_end）；没有返回零值。
// payment 的 refund_settle_wait 用它判断「对账水位越过申请时刻 + T_MAX」。
func Watermark(ctx context.Context, q db.Querier) (time.Time, error) {
	var t *time.Time
	err := q.QueryRow(ctx, `SELECT max(window_end) FROM reconcile_runs WHERE kind = $1 AND finished_at IS NOT NULL`, enum.ReconcileIncremental).Scan(&t)
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// scanWindow 扫一个 SpendLogs 窗口：已入账的比对，待补录的补录，两边都没有的（过了宽限期、也没有回调）补录。
func (s *Service) scanWindow(ctx context.Context, runID int64, from, to time.Time) (RunStats, error) {
	var st RunStats
	cursor := ""
	now := s.now()
	for {
		evs, next, err := s.Spend.PullUsage(ctx, from, to, cursor, 1000)
		if err != nil {
			return st, err
		}
		var inputs []billInput
		for _, ev := range evs {
			if ev.CallID == "" || listingOf(ev) == 0 {
				continue
			}
			st.Scanned++
			e, err := loadExisting(ctx, s.DB, ev.CallID)
			if err != nil {
				return st, err
			}
			if e != nil {
				mm, err := s.compare(ctx, &runID, ev)
				if err != nil {
					return st, err
				}
				if mm {
					st.Mismatched++
				}
				if e.EngineCost != nil && e.Billing == enum.BillingCharged {
					if c := parseEngineCost(ev.EngineCost); c != nil {
						st.AmountDiff += *c - *e.EngineCost
					}
				}
				continue
			}
			if !ev.HasUsage || !ev.Success {
				continue
			}
			// 回调优先补录。已确认缺少用量的回调无法入账，应交给 SpendLogs 兜底。
			var cb bool
			if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM usage_events_raw
				WHERE litellm_call_id = $1 AND source = $2 AND (processed_at IS NULL OR error IS DISTINCT FROM 'no_usage'))`,
				ev.CallID, enum.EventCallback).Scan(&cb); err != nil {
				return st, err
			}
			p, err := loadPending(ctx, s.DB, ev.CallID)
			if err != nil {
				return st, err
			}
			if cb && p == nil {
				st.CallbackOnly++
				continue
			}
			if cb {
				continue
			}
			if p != nil {
				inputs = append(inputs, inputFromEvent(*p, ev, enum.RecordFromReconcile))
				continue
			}
			if probe, err := s.isProbeCall(ctx, ev.CallID); err != nil {
				return st, err
			} else if probe {
				continue
			}
			end := now
			if ev.EndTime != nil {
				end = *ev.EndTime
			}
			if now.Before(end.Add(OrphanGrace)) {
				continue
			}
			if has, err := s.unbilledMeter(ctx, ev.CallID); err != nil {
				return st, err
			} else if has {
				continue // 网关记录还在入账队列里，下一轮对账再看
			}
			uid, err := s.resolveUser(ctx, ev)
			if err != nil {
				return st, err
			}
			if uid == 0 {
				continue
			}
			inputs = append(inputs, syntheticInput(inputFromEvent(meterFromEvent(ev, uid), ev, enum.RecordFromReconcile)))
		}
		if len(inputs) > 0 {
			res, err := s.ingest(ctx, inputs)
			if res != nil {
				st.Backfilled += len(res.Ingested)
				for _, r := range res.Ingested {
					_ = s.storeReconcileEvent(ctx, eventFromRecord(r), enum.EventReconcile)
				}
			}
			if err != nil {
				return st, err
			}
		}
		if next == "" {
			return st, nil
		}
		cursor = next
	}
}

func eventFromRecord(r *record) engine.UsageEvent {
	return engine.UsageEvent{Source: "spendlogs", CallID: r.CallID, ListingID: formatListing(r.Input.m.ListingID), HasUsage: r.Input.hasUsage,
		Usage: r.Input.usage, Success: true}
}

// ReconcileIncremental 增量对账一次。没有 SpendLogs 连接时直接返回。
func (s *Service) ReconcileIncremental(ctx context.Context) (RunStats, error) {
	if s.Spend == nil {
		return RunStats{}, nil
	}
	now := s.now()
	from, to := now.Add(-s.window()), now.Add(-time.Minute)
	id, err := s.startRun(ctx, enum.ReconcileIncremental, from, to)
	if err != nil {
		return RunStats{}, err
	}
	st, err := s.scanWindow(ctx, id, from, to)
	if err != nil {
		return st, err
	}
	return st, s.finishRun(ctx, id, st)
}

// DailyWindow 返回日对账的范围：前一自然日（北京时间）+ 当日前 15 分钟。
func DailyWindow(now time.Time, window time.Duration) (dayStart, dayEnd, scanEnd time.Time) {
	l := now.In(clock.Shanghai)
	today := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, clock.Shanghai)
	return today.AddDate(0, 0, -1).UTC(), today.UTC(), today.Add(window).UTC()
}

// dailyCatchUpDays 是日对账补跑的最长天数：worker 停机后恢复时，逐日补跑漏掉的日子（明细只有被日对账显式置为 reconciled 才能放行）。
const dailyCatchUpDays = 35

// ReconcileDaily 在北京时间 03:00 之后执行前一日的日对账（已执行过的当天不再执行）；漏跑的日子（worker 停机）逐日补跑，
// 最多补 dailyCatchUpDays 天。force 为真时不看时刻，且前一日已执行过也重跑。
// 没有 SpendLogs 连接的部署（入账以网关计量为准）没有可比对的数据：仍按日登记一轮日对账，把当日 booked 的明细显式置为 reconciled。
func (s *Service) ReconcileDaily(ctx context.Context, force bool) (RunStats, error) {
	now := s.now()
	if !force && now.In(clock.Shanghai).Hour() < 3 {
		return RunStats{}, nil
	}
	yesterday, _, _ := DailyWindow(now, s.window())
	days, err := s.dailyDays(ctx, yesterday, force)
	if err != nil {
		return RunStats{}, err
	}
	var total RunStats
	for _, d := range days {
		st, err := s.reconcileDay(ctx, d)
		total.Scanned += st.Scanned
		total.Backfilled += st.Backfilled
		total.Mismatched += st.Mismatched
		total.CallbackOnly += st.CallbackOnly
		total.AmountDiff += st.AmountDiff
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// dailyDays 返回要执行日对账的各日起点（北京时间零点，UTC 表示），从早到晚，最后一天是 yesterday。
// 起点：最近一次完成的日对账的下一日；从未跑过时取最早一条 booked 成交、探针明细的请求日；都不早于 yesterday − (dailyCatchUpDays − 1) 天。
func (s *Service) dailyDays(ctx context.Context, yesterday time.Time, force bool) ([]time.Time, error) {
	var last, oldest *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT max(window_start) FROM reconcile_runs WHERE kind = $1 AND finished_at IS NOT NULL`,
		enum.ReconcileDaily).Scan(&last); err != nil {
		return nil, err
	}
	var start time.Time
	if last != nil {
		start = dayOf(*last).AddDate(0, 0, 1)
	} else {
		if err := s.DB.QueryRow(ctx, `SELECT min(u.request_time) FROM settlement_entries e JOIN usage_records u ON u.id = e.usage_record_id
			WHERE e.type IN (1, 2) AND e.status = $1`, enum.EntryBooked).Scan(&oldest); err != nil {
			return nil, err
		}
		start = yesterday
		if oldest != nil && dayOf(*oldest).Before(start) {
			start = dayOf(*oldest)
		}
	}
	if floor := dayOf(yesterday).AddDate(0, 0, -(dailyCatchUpDays - 1)); start.Before(floor) {
		start = floor
	}
	if force && !start.Before(yesterday) {
		start = yesterday
	}
	var days []time.Time
	for d := start; !d.After(yesterday); d = d.AddDate(0, 0, 1) {
		days = append(days, d.UTC())
	}
	return days, nil
}

// dayOf 返回 t 所在北京时间自然日的零点（时区为 Shanghai，便于按日加减）。
func dayOf(t time.Time) time.Time {
	l := t.In(clock.Shanghai)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, clock.Shanghai)
}

// reconcileDay 对一个自然日 [dayStart, dayStart+1 天) 执行日对账。
func (s *Service) reconcileDay(ctx context.Context, dayStart time.Time) (RunStats, error) {
	dayEnd := dayOf(dayStart).AddDate(0, 0, 1).UTC()
	if s.Spend == nil {
		id, err := s.startRun(ctx, enum.ReconcileDaily, dayStart, dayEnd)
		if err != nil {
			return RunStats{}, err
		}
		if err := s.markReconciled(ctx, dayStart, dayEnd, nil); err != nil {
			return RunStats{}, err
		}
		return RunStats{}, s.finishRun(ctx, id, RunStats{})
	}
	scanEnd := dayEnd.Add(s.window())
	id, err := s.startRun(ctx, enum.ReconcileDaily, dayStart, scanEnd)
	if err != nil {
		return RunStats{}, err
	}
	st, err := s.scanWindow(ctx, id, dayStart, scanEnd)
	if err != nil {
		return st, err
	}
	bad, err := s.listingSums(ctx, id, dayStart, dayEnd, scanEnd)
	if err != nil {
		return st, err
	}
	// 缺行监控：网关成功记录 − SpendLogs 行持续为正 → 暂停 reconcile（gap.go）
	if _, err := s.listingGaps(ctx, id, dayStart, dayEnd, scanEnd); err != nil {
		return st, err
	}
	if err := s.markReconciled(ctx, dayStart, dayEnd, bad); err != nil {
		return st, err
	}
	return st, s.finishRun(ctx, id, st)
}

// listingSums 按 listing 汇总比较业务侧 Σengine_cost 与 SpendLogs Σspend（只比两边都有的 call id；缺行计入差值监控，不算差异）。
// 返回差异超过 recon_tolerance 的 listing。
func (s *Service) listingSums(ctx context.Context, runID int64, dayStart, dayEnd, scanEnd time.Time) (map[int64]bool, error) {
	tolPPM := int64(100)
	if s.Settings != nil {
		if v, err := s.Settings.Int64(ctx, "recon_tolerance_ppm"); err == nil {
			tolPPM = v
		}
	}
	type agg struct{ biz, eng int64 }
	sums := map[int64]*agg{}
	cursor := ""
	for {
		// 网关在午夜前收到的请求可能在次日才到引擎。扫描范围包含次日的缓冲窗口，
		// 汇总归属仍以业务请求时间为准，与 markReconciled 使用同一个半开区间。
		evs, next, err := s.Spend.PullUsage(ctx, dayStart, scanEnd, cursor, 2000)
		if err != nil {
			return nil, err
		}
		var callIDs []string
		costs := map[string]int64{}
		for _, ev := range evs {
			if listingOf(ev) == 0 || ev.CallID == "" {
				continue
			}
			if c := parseEngineCost(ev.EngineCost); c != nil {
				callIDs = append(callIDs, ev.CallID)
				costs[ev.CallID] = *c
			}
		}
		if len(callIDs) > 0 {
			rows, err := s.DB.Query(ctx, `SELECT litellm_call_id, listing_id, engine_cost FROM usage_records
				WHERE litellm_call_id = ANY($1) AND engine_cost IS NOT NULL AND listing_id IS NOT NULL
				  AND request_time >= $2 AND request_time < $3`, callIDs, dayStart, dayEnd)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var cid string
				var lid, cost int64
				if err := rows.Scan(&cid, &lid, &cost); err != nil {
					rows.Close()
					return nil, err
				}
				a := sums[lid]
				if a == nil {
					a = &agg{}
					sums[lid] = a
				}
				a.biz += cost
				a.eng += costs[cid]
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	bad := map[int64]bool{}
	day := dayStart.In(clock.Shanghai).Format("2006-01-02")
	for lid, a := range sums {
		diff := a.biz - a.eng
		if diff < 0 {
			diff = -diff
		}
		base := max(a.eng, 1)
		if diff > 1 && diff*1_000_000 > tolPPM*base {
			bad[lid] = true
			l := lid
			detail, _ := json.Marshal(map[string]any{"day": day, "business_engine_cost_micros": a.biz, "spendlogs_spend_micros": a.eng})
			if err := s.addDiff(ctx, s.DB, &runID, 4, fmt.Sprintf("listing:%s:%s", ids.Format(ids.Listing, lid), day), nil, &l, detail); err != nil {
				return nil, err
			}
		}
	}
	return bad, nil
}

// markReconciled 把当日（按 usage_records.request_time）booked 的成交、探针明细置 reconciled，差异超容差的 listing 除外
// （它们留在 booked，settlement 不放行，「当日不置为已对平」）。这是明细变 reconciled 的唯一入口。
func (s *Service) markReconciled(ctx context.Context, from, to time.Time, bad map[int64]bool) error {
	excl := []int64{}
	for k := range bad {
		excl = append(excl, k)
	}
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE settlement_entries e SET status = $1
			FROM usage_records u
			WHERE e.usage_record_id = u.id AND e.type IN (1, 2) AND e.status = $2
			  AND u.request_time >= $3 AND u.request_time < $4 AND NOT (COALESCE(u.listing_id, 0) = ANY($5))`,
			enum.EntryReconciled, enum.EntryBooked, from, to, excl)
		if err != nil {
			return err
		}
		// 同一原明细的冲正跟着原明细一起对平
		_, err = tx.Exec(ctx, `UPDATE settlement_entries r SET status = $1 FROM settlement_entries o
			WHERE r.type = 3 AND r.status = $2 AND r.reverses_entry_id = o.id AND o.status IN ($1, $3)`,
			enum.EntryReconciled, enum.EntryBooked, enum.EntryReversed)
		return err
	})
}

// Cleanup 清理过期数据：usage_events_raw 7 天；usage_ingest_keys 不短于 67 天（max(争议期 + 观察期上限 + 对账单周期 + 7, 60) + 7）。
func (s *Service) Cleanup(ctx context.Context) error {
	now := s.now()
	if _, err := s.DB.Exec(ctx, `DELETE FROM usage_events_raw WHERE received_at < $1 AND processed_at IS NOT NULL`, now.Add(-7*24*time.Hour)); err != nil {
		return err
	}
	keep := 67
	if s.Settings != nil {
		if hm, err := s.Settings.Int64(ctx, settings.HoldDaysMax); err == nil {
			keep = max(67, int(7+hm+31+7)+7)
		}
	}
	_, err := s.DB.Exec(ctx, `DELETE FROM usage_ingest_keys WHERE created_at < $1`, now.AddDate(0, 0, -keep))
	return err
}
