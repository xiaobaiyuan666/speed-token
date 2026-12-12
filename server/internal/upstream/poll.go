package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing/upcost"
)

// upstream.sync_poll（probe；实施细则 3.3，方案 3.7.2）：
//   - 领取到期的平台分组资产（每轮最多 50 个，并发 4），领取时把 sync_next_at 推到 now + 间隔 + 0～10% 随机偏移；
//   - 每个 Key 本轮只解密一次，两个只读接口共用，用完清零；解密审计每个 Key 每个北京日一条（kms.decrypt，use = price_sync），
//     当天其余次数累计在 sync_decrypt_count，次日第一条带上 prev_day_count；
//   - 只解析数字字段（UseNumber），不保存、不记录响应原文；日志只记资产 ID、状态码、类别；上游文字（含时区名）只在内存里用。

const (
	pollBatch      = 50
	pollWorkers    = 4
	bodyMax        = 2 << 20 // 响应体最多读 2 MiB
	nanoUSD        = 1_000_000_000
	ratioMinDelta  = 50_000_000 // 今日增量比值要求 Δcost ≥ $0.05（纳美元）
	ratioDevPPM    = 20_000     // 偏离当前倍率 ≥ 2%
	capsRecheck    = 7 * 24 * time.Hour
	unsupportedFor = 7 * 24 * time.Hour
	unsupportedCon = 24 * time.Hour // 404 发生在拼接路径（base 带 /v1 以外的路径）上时 1 天后再探测
	capBilling     = 1              // supplier_platforms.sync_caps 位 1：倍率接口
	capUsage       = 2              // 位 2：用量接口
	billingPath    = "/v1/sub2api/billing"
	usagePath      = "/v1/usage"
)

// RunSyncPoll 是 upstream.sync_poll。
func RunSyncPoll(ctx context.Context, d *app.Deps) error {
	now := nowOf(d)
	p := loadParams(ctx, d.Settings)
	claimed, err := claimDue(ctx, d, now, p.interval)
	if err != nil || len(claimed) == 0 {
		return err
	}
	jobs := make(chan int64)
	var wg sync.WaitGroup
	for range min(pollWorkers, len(claimed)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if err := pollOne(ctx, d, id, now); err != nil && d.Log != nil {
					d.Log.Error("upstream: sync poll failed", "asset", ids.Format(ids.Asset, id), "category", errCategory(err))
				}
			}
		}()
	}
	for _, id := range claimed {
		jobs <- id
	}
	close(jobs)
	wg.Wait()
	return nil
}

// errCategory 只给日志一个类别（不把上游原文、地址写进日志）。
func errCategory(err error) string {
	switch {
	case errors.Is(err, asset.ErrUpstreamNoEgress):
		return "no_egress"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	}
	return "internal"
}

// claimDue 领取到期资产：平台授权且未关闭同步、资产未删除、Key 未销毁、有验真中 / 待审 / 在售 / 暂停的挂牌（出站白名单内）。
func claimDue(ctx context.Context, d *app.Deps, now time.Time, interval time.Duration) ([]int64, error) {
	var out []int64
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT a.id FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id
			WHERE a.platform_id IS NOT NULL AND a.deleted_at IS NULL AND a.key_destroyed_at IS NULL
			  AND p.deleted_at IS NULL AND p.sync_mode <> $2 AND p.sync_consent_at IS NOT NULL
			  AND (a.sync_next_at IS NULL OR a.sync_next_at <= $1)
			  AND EXISTS (SELECT 1 FROM listings l WHERE l.asset_id = a.id AND l.status IN ($3, $4, $5, $6))
			ORDER BY a.sync_next_at NULLS FIRST, a.id LIMIT $7 FOR UPDATE OF a SKIP LOCKED`,
			now, enum.SyncOff, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused, pollBatch)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			out = append(out, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range out {
			jit := time.Duration(0)
			if interval >= 10 {
				jit = time.Duration(rand.Int64N(int64(interval/10) + 1))
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET sync_next_at = $2 WHERE id = $1`, id, now.Add(interval+jit)); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// syncRow 是一次读取需要的资产与平台字段。
type syncRow struct {
	platformID       int64
	sellerID         int64
	groupName        string
	balanceKey       bool
	caps             int16
	capsCheckedAt    *time.Time
	state            int16
	unsupportedUntil *time.Time
	obsMult, obsPeak *int64
	sameReads        int
	todayDay         *time.Time
	todayCost        *int64
	todayActual      *int64
	devWindows       int16
	keyFP            *string
	costMult         *int64
	costPeak         int64
}

func loadSyncRow(ctx context.Context, q db.Querier, id int64, lock bool) (*syncRow, error) {
	var r syncRow
	var group *string
	sql := `SELECT a.platform_id, a.seller_id, a.group_name, COALESCE(p.balance_key_asset_id = a.id, false), p.sync_caps, p.caps_checked_at,
		a.sync_state, a.sync_unsupported_until, a.sync_obs_mult_ppm, a.sync_obs_peak_ppm, a.sync_obs_same_reads,
		a.sync_today_day, a.sync_today_cost_nano, a.sync_today_actual_nano, a.sync_ratio_dev_windows, a.sync_key_fp, a.cost_mult_ppm, a.cost_peak_ppm
		FROM assets a JOIN supplier_platforms p ON p.id = a.platform_id WHERE a.id = $1`
	if lock {
		sql += ` FOR UPDATE OF a`
	}
	err := q.QueryRow(ctx, sql, id).Scan(&r.platformID, &r.sellerID, &group, &r.balanceKey, &r.caps, &r.capsCheckedAt,
		&r.state, &r.unsupportedUntil, &r.obsMult, &r.obsPeak, &r.sameReads,
		&r.todayDay, &r.todayCost, &r.todayActual, &r.devWindows, &r.keyFP, &r.costMult, &r.costPeak)
	if group != nil {
		r.groupName = *group
	}
	return &r, err
}

// keyMarker 是读取基线对应的 Key 版本（正式 Key 指纹 + 待生效 Key 指纹）：轮换或待生效 Key 变化时重取基线。
func keyMarker(a *asset.Asset) string {
	m := a.KeyFingerprint
	if a.PendingKeyFingerprint != nil {
		m += "|" + *a.PendingKeyFingerprint
	}
	return m
}

func pollOne(ctx context.Context, d *app.Deps, id int64, now time.Time) error {
	a, err := asset.GetAsset(ctx, d.DB, id, false)
	if errors.Is(err, asset.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	row, err := loadSyncRow(ctx, d.DB, id, false)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	key, err := asset.OpenUpstreamKey(ctx, d.DB, d.Opener, id, false)
	if errors.Is(err, asset.ErrKeyDestroyed) {
		return nil
	}
	if err != nil {
		return err
	}
	defer crypto.Zero(key)
	if err := auditDecrypt(ctx, d, id, now); err != nil {
		return err
	}

	var bill billingResult
	billingDue := row.unsupportedUntil == nil || !row.unsupportedUntil.After(now)
	if billingDue {
		bill = readBilling(ctx, d, a, key)
	}
	use := readUsage(ctx, d, a, key)
	crypto.Zero(key)
	return db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		return applyPoll(ctx, tx, d, a, billingDue, bill, use, now)
	})
}

// auditDecrypt：每个 Key 每个北京日只写一条 kms.decrypt（use = price_sync），当天其余次数累计（实施细则 2.9）。
func auditDecrypt(ctx context.Context, d *app.Deps, id int64, now time.Time) error {
	day := now.In(clock.Shanghai).Format(time.DateOnly)
	return db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		var last *time.Time
		var n int64
		if err := tx.QueryRow(ctx, `SELECT sync_decrypt_day, sync_decrypt_count FROM assets WHERE id = $1 FOR UPDATE`, id).Scan(&last, &n); err != nil {
			return err
		}
		if last != nil && last.Format(time.DateOnly) == day {
			_, err := tx.Exec(ctx, `UPDATE assets SET sync_decrypt_count = sync_decrypt_count + 1 WHERE id = $1`, id)
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "kms.decrypt", ObjectType: "asset",
			ObjectID: ids.Format(ids.Asset, id), After: map[string]any{"purpose": string(crypto.PurposeUpstreamKey), "use": "price_sync", "prev_day_count": n}}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE assets SET sync_decrypt_day = $2::date, sync_decrypt_count = 1 WHERE id = $1`, id, day)
		return err
	})
}

// ---- HTTP ----

type readResult struct {
	status      int
	body        []byte
	egress      bool // X-St-Egress-Reason 有值：未读取，不算上游出错
	constructed bool
	err         error
}

func readUpstream(ctx context.Context, d *app.Deps, a *asset.Asset, path string, key []byte) readResult {
	u, constructed := asset.UpstreamReadURL(a.BaseURL, path)
	res := readResult{constructed: constructed}
	if u == "" {
		res.err = errors.New("upstream: 资产地址不合法")
		return res
	}
	target, c, err := asset.UpstreamReadClient(ctx, d, a, u)
	if err != nil {
		res.err = err
		return res
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		res.err = err
		return res
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "SpeedToken-Sync/1")
	req.Header.Set("Authorization", "Bearer "+string(key))
	resp, err := c.Do(req)
	if err != nil {
		res.err = err
		return res
	}
	defer resp.Body.Close()
	res.status = resp.StatusCode
	if resp.Header.Get(asset.UpstreamEgressReasonHeader) != "" {
		res.egress = true
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return res
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, bodyMax+1))
	if err != nil {
		res.err = err
		return res
	}
	if len(b) > bodyMax {
		res.err = errors.New("upstream: 响应体超过 2 MiB")
		return res
	}
	res.body = b
	return res
}

func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(v)
}

// ---- 倍率接口 ----

type billingResult struct {
	state       int16 // 本次结论：OK / NotRead / Unsupported / ShapeChanged
	resolved    int64
	peak        int64 // 写进 sync_obs_peak_ppm：峰时开启时 max(Unit, peak)，否则 Unit
	loc         *time.Location
	constructed bool
	supported   bool // 接口存在（200，不论形状）
	known       bool // 能判断接口是否存在（200 / 404 / 405）
}

type billingBody struct {
	Object        string      `json:"object"`
	SchemaVersion json.Number `json:"schema_version"`
	Resolved      json.Number `json:"resolved_rate_multiplier"`
	Effective     json.Number `json:"effective_rate_multiplier"`
	PeakEnabled   *bool       `json:"peak_rate_enabled"`
	Peak          json.Number `json:"peak_rate_multiplier"`
	Timezone      string      `json:"timezone"`
}

func readBilling(ctx context.Context, d *app.Deps, a *asset.Asset, key []byte) billingResult {
	r := readUpstream(ctx, d, a, billingPath, key)
	defer crypto.Zero(r.body)
	out := billingResult{state: enum.SyncStateNotRead, constructed: r.constructed}
	switch {
	case r.err != nil || r.egress:
		return out
	case r.status == http.StatusNotFound || r.status == http.StatusMethodNotAllowed:
		out.state, out.known = enum.SyncStateUnsupported, true
		return out
	case r.status != http.StatusOK:
		return out
	}
	out.supported, out.known = true, true
	res, peak, loc, ok := parseBilling(r.body)
	if !ok {
		out.state = enum.SyncStateShapeChanged
		return out
	}
	out.state, out.resolved, out.peak, out.loc = enum.SyncStateOK, res, peak, loc
	return out
}

// parseBilling 校验 sub2api.key_billing（schema 1）并取倍率：effective 必须等于 resolved × 当前适用的峰时倍率（未在峰时为 1）。
func parseBilling(b []byte) (resolved, peak int64, loc *time.Location, ok bool) {
	var v billingBody
	if err := decodeNumbers(b, &v); err != nil {
		return 0, 0, nil, false
	}
	if v.Object != "sub2api.key_billing" || v.SchemaVersion.String() != "1" || v.PeakEnabled == nil {
		return 0, 0, nil, false
	}
	res, err1 := upcost.ParseUpstreamNumber(v.Resolved.String(), upcost.Unit)
	eff, err2 := upcost.ParseUpstreamNumber(v.Effective.String(), upcost.Unit)
	if err1 != nil || err2 != nil || !upcost.ValidMult(res) || !upcost.ValidMult(eff) {
		return 0, 0, nil, false
	}
	peak = upcost.Unit
	consistent := upcost.Consistent(res, upcost.Unit, eff)
	if *v.PeakEnabled {
		var pk int64
		if v.Peak.String() != "" {
			var err error
			if pk, err = upcost.ParseUpstreamNumber(v.Peak.String(), upcost.Unit); err != nil || !upcost.ValidMult(pk) {
				return 0, 0, nil, false
			}
		} else {
			// 没给峰时倍率：按 effective ÷ resolved 推（向上取整）
			q := new(big.Int).Mul(big.NewInt(eff), big.NewInt(upcost.Unit))
			q.Add(q, big.NewInt(res-1))
			pk = q.Quo(q, big.NewInt(res)).Int64()
		}
		consistent = consistent || upcost.Consistent(res, pk, eff)
		peak = max(upcost.Unit, pk)
	}
	if !consistent {
		return 0, 0, nil, false
	}
	loc = clock.Shanghai
	if v.Timezone != "" && len(v.Timezone) <= 64 {
		if l, err := time.LoadLocation(v.Timezone); err == nil {
			loc = l
		}
	}
	return res, peak, loc, true
}

// ---- 用量接口 ----

const (
	modeOther int8 = iota
	modeUnrestricted
	modeQuota
)

type usageResult struct {
	ok                         bool // 200 且结构可读
	known, supported           bool
	mode                       int8
	balance                    *int64 // 纳美元；负数 = 不限额或未知
	quotaLimit, quotaRemaining *int64
	todayCost, todayActual     *int64
}

type usageBody struct {
	Mode      string      `json:"mode"`
	Balance   json.Number `json:"balance"`
	Remaining json.Number `json:"remaining"`
	Quota     *struct {
		Limit     json.Number `json:"limit"`
		Remaining json.Number `json:"remaining"`
	} `json:"quota"`
	Usage *struct {
		Today *struct {
			Cost       json.Number `json:"cost"`
			ActualCost json.Number `json:"actual_cost"`
		} `json:"today"`
	} `json:"usage"`
}

func nano(n json.Number) *int64 {
	if n.String() == "" {
		return nil
	}
	v, err := upcost.ParseUpstreamNumber(n.String(), nanoUSD)
	if err != nil {
		return nil
	}
	return &v
}

func readUsage(ctx context.Context, d *app.Deps, a *asset.Asset, key []byte) usageResult {
	r := readUpstream(ctx, d, a, usagePath, key)
	defer crypto.Zero(r.body)
	var out usageResult
	switch {
	case r.err != nil || r.egress:
		return out
	case r.status == http.StatusNotFound || r.status == http.StatusMethodNotAllowed:
		out.known = true
		return out
	case r.status != http.StatusOK:
		return out
	}
	out.known, out.supported = true, true
	var v usageBody
	if err := decodeNumbers(r.body, &v); err != nil {
		return out
	}
	out.ok = true
	switch v.Mode {
	case "unrestricted":
		out.mode = modeUnrestricted
	case "quota_limited":
		out.mode = modeQuota
	}
	out.balance = nano(v.Balance)
	if out.balance == nil {
		out.balance = nano(v.Remaining)
	}
	if v.Quota != nil {
		out.quotaLimit, out.quotaRemaining = nano(v.Quota.Limit), nano(v.Quota.Remaining)
	}
	if out.quotaRemaining == nil && out.mode == modeQuota {
		out.quotaRemaining = nano(v.Remaining)
	}
	if v.Usage != nil && v.Usage.Today != nil {
		out.todayCost, out.todayActual = nano(v.Usage.Today.Cost), nano(v.Usage.Today.ActualCost)
	}
	return out
}

// ---- 写结果 ----

func eqPtr(a *int64, b int64) bool { return a != nil && *a == b }

func applyPoll(ctx context.Context, tx pgx.Tx, d *app.Deps, a *asset.Asset, billingDue bool, bill billingResult, use usageResult, now time.Time) error {
	row, err := loadSyncRow(ctx, tx, a.ID, true)
	if err != nil {
		return err
	}
	prevState := row.state
	state := row.state
	if billingDue {
		state = bill.state
		switch bill.state {
		case enum.SyncStateOK:
			same := 1
			if eqPtr(row.obsMult, bill.resolved) && eqPtr(row.obsPeak, bill.peak) {
				same = row.sameReads + 1
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET sync_obs_mult_ppm = $2, sync_obs_peak_ppm = $3, sync_obs_at = $4, sync_obs_same_reads = $5,
				sync_unsupported_until = NULL WHERE id = $1`, a.ID, bill.resolved, bill.peak, now, same); err != nil {
				return err
			}
		case enum.SyncStateUnsupported:
			wait := unsupportedFor
			if bill.constructed {
				wait = unsupportedCon
			}
			if _, err := tx.Exec(ctx, `UPDATE assets SET sync_unsupported_until = $2 WHERE id = $1`, a.ID, now.Add(wait)); err != nil {
				return err
			}
		case enum.SyncStateShapeChanged:
			// 结构对不上按不支持处理（丢弃本次值），1 天后再探测
			if _, err := tx.Exec(ctx, `UPDATE assets SET sync_unsupported_until = $2 WHERE id = $1`, a.ID, now.Add(unsupportedCon)); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE assets SET sync_state = $2 WHERE id = $1`, a.ID, state); err != nil {
		return err
	}

	// 余额与额度
	if use.ok {
		var ql, qr any
		if use.mode == modeQuota {
			if use.quotaLimit != nil {
				ql = *use.quotaLimit
			}
			if use.quotaRemaining != nil {
				qr = max(*use.quotaRemaining, 0)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE assets SET quota_limit_nano = $2, quota_remaining_nano = $3 WHERE id = $1`, a.ID, ql, qr); err != nil {
			return err
		}
		if row.balanceKey && use.mode == modeUnrestricted {
			var bal any
			if use.balance != nil && *use.balance >= 0 {
				bal = *use.balance
			}
			if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET balance_nano = $2, balance_checked_at = $3 WHERE id = $1`, row.platformID, bal, now); err != nil {
				return err
			}
		}
		if err := applyToday(ctx, tx, a, row, bill, billingDue, use, now); err != nil {
			return err
		}
	}

	// 同步能力：首次读与每 7 天按本次结果更新
	if row.capsCheckedAt == nil || now.Sub(*row.capsCheckedAt) >= capsRecheck {
		caps := row.caps
		if billingDue && bill.known {
			caps &^= capBilling
			if bill.supported {
				caps |= capBilling
			}
		}
		if use.known {
			caps &^= capUsage
			if use.supported {
				caps |= capUsage
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET sync_caps = $2, caps_checked_at = $3 WHERE id = $1`, row.platformID, caps, now); err != nil {
			return err
		}
	}

	// 同步状态变为「不支持」「结构变了」时提醒卖家（消息 37，同一状态每个北京日一条）
	if state != prevState && (state == enum.SyncStateUnsupported || state == enum.SyncStateShapeChanged) {
		day := now.In(clock.Shanghai).Format(time.DateOnly)
		body := "分组「" + row.groupName + "」的 Key 读取上游倍率接口时，上游没有提供该接口；成本将沿用当前记录值，不会自动跟随上游改价。如上游支持，系统 7 天后会再次探测。"
		if state == enum.SyncStateShapeChanged {
			body = "分组「" + row.groupName + "」读取到的上游倍率数据结构与预期不一致，本次结果已丢弃，成本沿用当前记录值；系统 1 天后再次读取。如持续出现，请核对上游平台版本，必要时在成本页签手动填写倍率。"
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: row.sellerID, Kind: notify.KindUpstreamCost, Title: "上游成本同步状态异常：" + row.groupName,
			Body: body, Target: costTarget(a.ID), DedupeKey: fmt.Sprintf("sync:%s:%d:%s", ids.Format(ids.Asset, a.ID), state, day)}); err != nil {
			return err
		}
	}
	return nil
}

// applyToday 维护今日累计基线与增量比值（方案 3.7.2）：计数变小、Key 版本变了、上游日期变了 → 重取基线并清偏离窗口；
// 只有平台没有倍率接口（或本分组倍率接口不支持）时才算 Δactual ÷ Δcost（Δcost ≥ $0.05），与当前成本倍率比较。
func applyToday(ctx context.Context, tx pgx.Tx, a *asset.Asset, row *syncRow, bill billingResult, billingDue bool, use usageResult, now time.Time) error {
	if use.todayCost == nil || use.todayActual == nil {
		return nil
	}
	loc := clock.Shanghai
	if billingDue && bill.loc != nil {
		loc = bill.loc
	}
	day := now.In(loc).Format(time.DateOnly)
	fp := keyMarker(a)
	cost, actual := *use.todayCost, *use.todayActual
	rebase := row.todayDay == nil || row.todayDay.Format(time.DateOnly) != day || row.keyFP == nil || *row.keyFP != fp ||
		row.todayCost == nil || row.todayActual == nil || cost < *row.todayCost || actual < *row.todayActual
	if rebase {
		_, err := tx.Exec(ctx, `UPDATE assets SET sync_today_day = $2::date, sync_today_cost_nano = $3, sync_today_actual_nano = $4, sync_key_fp = $5,
			sync_ratio_dev_windows = 0 WHERE id = $1`, a.ID, day, cost, actual, fp)
		return err
	}
	noBilling := row.caps&capBilling == 0 || (billingDue && bill.state == enum.SyncStateUnsupported) ||
		(!billingDue && row.state == enum.SyncStateUnsupported)
	if !noBilling {
		_, err := tx.Exec(ctx, `UPDATE assets SET sync_today_cost_nano = $2, sync_today_actual_nano = $3, sync_ratio_dev_windows = 0 WHERE id = $1`, a.ID, cost, actual)
		return err
	}
	dc, da := cost-*row.todayCost, actual-*row.todayActual
	if dc < ratioMinDelta {
		return nil // 窗口不够大：保留基线继续累计
	}
	windows := row.devWindows
	if row.costMult != nil && *row.costMult > 0 {
		eff := upcost.EffectiveMultPPM(*row.costMult, row.costPeak)
		ratio := new(big.Int).Mul(big.NewInt(da), big.NewInt(upcost.Unit))
		ratio.Quo(ratio, big.NewInt(dc))
		diff := new(big.Int).Sub(ratio, big.NewInt(eff))
		diff.Abs(diff).Mul(diff, big.NewInt(upcost.Unit))
		if diff.Cmp(new(big.Int).Mul(big.NewInt(ratioDevPPM), big.NewInt(eff))) >= 0 {
			windows = min(windows+1, 100)
		} else {
			windows = 0
		}
	}
	_, err := tx.Exec(ctx, `UPDATE assets SET sync_today_cost_nano = $2, sync_today_actual_nano = $3, sync_ratio_dev_windows = $4 WHERE id = $1`,
		a.ID, cost, actual, windows)
	return err
}

// costTarget 是分组「成本与同步」页签。
func costTarget(assetID int64) string {
	return "/sell/assets/" + ids.Format(ids.Asset, assetID) + "?tab=cost"
}
