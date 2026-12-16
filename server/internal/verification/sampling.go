package verification

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/tokencount"
)

// 上架后持续抽检。全部在 probe 进程。

func jitter(maxD time.Duration) time.Duration {
	if maxD <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(maxD)))
}

// budgetExceeded 判断该 listing 今日例行探针是否已超预算；超了告警一次（每 listing 每天一次）。
func (s *Service) budgetExceeded(ctx context.Context, listingID int64, p params) (bool, error) {
	spent, err := routineSpendToday(ctx, s.DB, listingID, s.now())
	if err != nil {
		return false, err
	}
	if int64(spent) < p.ProbeDailyBudget {
		return false, nil
	}
	first := true
	if s.Redis != nil {
		key := redisx.Key("verification", "budget_alert", ids.Encode(listingID), beijingDayStart(s.now()).Format("20060102"))
		ok, err := s.Redis.SetNX(ctx, key, "1", 26*time.Hour).Result()
		if err == nil {
			first = ok
		}
	}
	if first {
		err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			return currentHooks().RaiseRisk(ctx, tx, RiskEvent{RuleCode: "probe_budget_exceeded", ListingID: listingID, Action: enum.RiskAlert,
				Evidence: map[string]any{"spent_micros": int64(spent), "budget_micros": p.ProbeDailyBudget}})
		})
	}
	return true, err
}

type sampleCand struct {
	id                                int64
	listedAt                          time.Time
	lastFull, lastIdentity, lastMeter *time.Time
	lowPrice                          bool
	// overheadUnmeasured：在售中转挂牌还没有附加量实测（overhead_measured_at IS NULL，功能上线前的挂牌），需要回填补测（O3）；
	// 基线是 升级前旧口径的（overhead_baseline_legacy）同样按回填排，部署后 24 小时内重新定基
	overheadUnmeasured bool
	// newSellerWatch：新卖家免审上架、抽查还没出结论（listing_audits reason = 1 且 result IS NULL），
	// 指纹抽检同低价观察期加密到每 2 小时；窗口与结算暂挂同一个（listing_new_seller_days 天，含顺延）
	newSellerWatch bool
}

// ScheduleSampling 是 verification.sampling：为中转挂牌排定全量复验、指纹抽检、计量抽检，并做轻量探活。返回新建报告数。
func (s *Service) ScheduleSampling(ctx context.Context) (int, error) {
	s.init()
	p := s.params(ctx)
	now := s.now()
	rows, err := s.DB.Query(ctx, `
		SELECT l.id, COALESCE(l.listed_at, l.created_at),
		       (SELECT max(r.created_at) FROM verification_reports r WHERE r.listing_id = l.id AND r.scope = 1 AND r.state IN (1, 2, 3, 5)),
		       (SELECT max(r.created_at) FROM verification_reports r WHERE r.listing_id = l.id AND r.scope IN (1, 3, 4) AND r.state IN (1, 2, 3, 5)),
		       (SELECT max(r.created_at) FROM verification_reports r WHERE r.listing_id = l.id AND r.scope IN (1, 5) AND r.state IN (1, 2, 3, 5)),
		       COALESCE(p.price_in * 1000000 < m.ref_price_in * m.floor_ratio_ppm OR p.price_out * 1000000 < m.ref_price_out * m.floor_ratio_ppm
		                OR (ms.min_price_in IS NOT NULL AND p.price_in * 1000000 < ms.min_price_in * $1), false),
		       l.overhead_measured_at IS NULL OR l.overhead_baseline_legacy,
		       EXISTS (SELECT 1 FROM listing_audits la WHERE la.listing_id = l.id AND la.reason = 1 AND la.result IS NULL)
		  FROM listings l
		  JOIN models_catalog m ON m.model_code = l.model_code
		  LEFT JOIN listing_prices p ON p.id = l.current_price_id
		  LEFT JOIN market_model_stats ms ON ms.model_code = l.model_code
		 WHERE l.status = $2 AND l.source_tag = $3
		   AND NOT EXISTS (SELECT 1 FROM verification_reports a WHERE a.listing_id = l.id AND a.state IN (1, 2))
		 ORDER BY l.id LIMIT 500`, p.SuspiciousDiscountPPM, enum.ListingListed, enum.SourceRelay)
	if err != nil {
		return 0, err
	}
	var cands []sampleCand
	for rows.Next() {
		var c sampleCand
		if err := rows.Scan(&c.id, &c.listedAt, &c.lastFull, &c.lastIdentity, &c.lastMeter, &c.lowPrice, &c.overheadUnmeasured, &c.newSellerWatch); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	created := 0
	for _, c := range cands {
		scope, nb := dueScope(c, p, now)
		if scope == 0 {
			continue
		}
		over, err := s.budgetExceeded(ctx, c.id, p)
		if err != nil {
			return created, err
		}
		if over {
			continue
		}
		if _, err := Start(ctx, s.DB, StartInput{ListingID: c.id, Trigger: enum.TriggerSample, Scope: scope, NotBefore: nb}); err != nil {
			if errors.Is(err, ErrActive) {
				continue
			}
			return created, err
		}
		created++
	}
	return created, nil
}

// dueScope 决定一个中转挂牌现在该排哪种抽检（全量复验 > 指纹 > 附加量回填 > 计量），以及随机的执行时刻。
// 全量、指纹、计量都含 V17，附加量随这些抽检复测。附加量回填（O3）：还没实测过的挂牌按挂牌 ID 散列到一天 24 个整点之一，
// 只在自己的那个小时里排计量抽检（再加 0～1 小时随机延迟），相当于 0～24 小时的随机延迟，回填不会在同一时刻集中占用探针；
// 每个挂牌仍受当日 probe_daily_budget 约束（ScheduleSampling 排之前检查），超了顺延到第二天。到期的指纹抽检同样会测出附加量，直接复用。
func dueScope(c sampleCand, p params, now time.Time) (Scope, time.Time) {
	since := func(t *time.Time) time.Duration {
		if t == nil {
			return now.Sub(c.listedAt)
		}
		return now.Sub(*t)
	}
	idInterval := 24 * time.Hour / time.Duration(p.FingerprintDaily)
	if c.lowPrice && now.Sub(c.listedAt) < time.Duration(p.LowPriceWatchDays)*24*time.Hour {
		idInterval = 2 * time.Hour // 低价观察期
	}
	if c.newSellerWatch {
		idInterval = 2 * time.Hour // 新卖家免审上架、抽查未出结论期间（复用低价观察期机制）
	}
	switch {
	case since(c.lastFull) >= time.Duration(p.FullIntervalDays)*24*time.Hour:
		return ScopeFull, now.Add(jitter(time.Hour))
	case since(c.lastIdentity) >= idInterval:
		return ScopeIdentity, now.Add(jitter(min(idInterval/4, time.Hour)))
	case since(c.lastMeter) >= 24*time.Hour:
		return ScopeMeter, now.Add(jitter(time.Hour))
	case c.overheadUnmeasured && backfillHour(c.id) == now.UTC().Hour():
		return ScopeMeter, now.Add(jitter(time.Hour))
	}
	return 0, time.Time{}
}

// backfillHour 把挂牌散列到一天中的某个整点（UTC，0～23），用于附加量回填分批（O3）。
func backfillHour(listingID int64) int {
	h := fnv.New32a()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(listingID))
	_, _ = h.Write(b[:])
	return int(h.Sum32() % 24)
}

// FingerprintDaily 是 verification.fingerprint_daily：官方直连挂牌每天一次分词指纹抽样（只跑 V5）。
func (s *Service) FingerprintDaily(ctx context.Context) (int, error) {
	s.init()
	p := s.params(ctx)
	rows, err := s.DB.Query(ctx, `
		SELECT l.id FROM listings l
		 WHERE l.status = $1 AND l.source_tag = $2
		   AND NOT EXISTS (SELECT 1 FROM verification_reports a WHERE a.listing_id = l.id AND a.state IN (1, 2))
		   AND COALESCE((SELECT max(r.created_at) FROM verification_reports r WHERE r.listing_id = l.id AND r.scope IN (1, 6) AND r.state IN (1, 2, 3, 5)),
		                COALESCE(l.listed_at, l.created_at)) < now() - interval '24 hours'
		 ORDER BY l.id LIMIT 500`, enum.ListingListed, enum.SourceOfficial)
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		if over, err := s.budgetExceeded(ctx, id, p); err != nil || over {
			if err != nil {
				return n, err
			}
			continue
		}
		if _, err := Start(ctx, s.DB, StartInput{ListingID: id, Trigger: enum.TriggerSample, Scope: ScopeOfficialToken,
			NotBefore: s.now().Add(jitter(time.Hour))}); err != nil && !errors.Is(err, ErrActive) {
			return n, err
		}
		n++
	}
	return n, nil
}

// ---- 轻量探活（每 5 分钟；近 5 分钟已有成功真实请求的跳过；连续 3 次失败暂停 unavailable，401/402 暂停 upstream_auth）----

// Liveness 对到期的在售挂牌各发一次最小请求（正式 deployment，model = 挂牌 ID，内部验真 Key）。返回探测数。
func (s *Service) Liveness(ctx context.Context) (int, error) {
	s.init()
	if s.Prober == nil {
		return 0, errors.New("verification: 当前进程没有探针通道")
	}
	p := s.params(ctx)
	interval := time.Duration(p.LivenessMinutes) * time.Minute
	rows, err := s.DB.Query(ctx, `
		SELECT l.id FROM listings l
		 WHERE l.status = $1 AND l.engine_state = $2
		   AND NOT EXISTS (SELECT 1 FROM listing_stats_5m b WHERE b.listing_id = l.id AND b.bucket_start >= now() - $3::interval AND b.success_n > 0)
		   AND NOT EXISTS (SELECT 1 FROM verification_probe_calls c WHERE c.listing_id = l.id AND c.purpose = $4 AND c.created_at > now() - $3::interval)
		   AND NOT EXISTS (SELECT 1 FROM verification_reports a WHERE a.listing_id = l.id AND a.state = $5)
		 ORDER BY l.id LIMIT 200`, enum.ListingListed, enum.EngineActive, fmt.Sprintf("%d seconds", int(interval.Seconds())), PurposeLiveness, StateRunning)
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	var mu sync.Mutex
	var firstErr error
	n := 0
	for _, id := range list {
		over, err := s.budgetExceeded(ctx, id, p)
		if err != nil {
			return n, err
		}
		if over {
			continue
		}
		n++
		wg.Add(1)
		sem <- struct{}{}
		go func(id int64) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := s.livenessOne(ctx, id); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	return n, firstErr
}

func (s *Service) livenessOne(ctx context.Context, listingID int64) error {
	l, err := loadListing(ctx, s.DB, listingID)
	if err != nil {
		return err
	}
	if l.Status != enum.ListingListed {
		return nil
	}
	// 探活在 okPrompt 与 V17 的短提示词之间轮换（按挂牌与时间段错开），每次的「上游 − 平台计数」记进 overhead_observed，
	// 由 overhead_stats 汇总进附加量分布（只更新 min / 中位数，上限仍由验真按「明显变大」规则管）
	prompt := livenessPrompt(listingID + s.now().Unix()/max(s.params(ctx).LivenessMinutes*60, 60))
	res := s.Prober.Call(ctx, ProbeRequest{Check: CheckLiveness, Model: l.PublicID(), Protocol: l.Protocol, Kind: l.ModelKind,
		Messages: []Message{{Role: "user", Content: prompt}}, MaxTokens: 1, Timeout: 30 * time.Second})
	if res.Reason == ReasonChannel {
		return nil // 平台侧（引擎未同步、内部 Key 不可用）：不计入卖家的探活失败
	}
	var cost money.Micros
	var adj int64
	var observed *int64
	if res.HasUsage {
		// 与验真 V17、网关同一个计数器（模型当前基线的 meter_coef）
		var coef tokencount.Coef
		if b, err := LoadBaseline(ctx, s.DB, l.ModelCode); err == nil && b != nil {
			coef = b.Count
		}
		ref := countProbeIn(coef, ProbeRequest{Messages: []Message{{Role: "user", Content: prompt}}})
		o := res.Usage.InputTotal() - ref
		observed = &o
		// 附加提示词：探活成本按扣除挂牌生效附加量后的 usage 计，probe_daily_budget 不会被附加量吃光
		if l.OverheadIn != nil {
			adj = overhead.Adj(*l.OverheadIn, res.Usage.InputTotal(), ref)
		}
		cost, _ = money.Cost(deductUsage(res.Usage, adj, l.Prices).Tokens(), l.Prices)
	}
	if embedKind(l.ModelKind) {
		observed = nil // 向量、重排没有提示词，不进附加量分布
	}
	if err := insertProbeCall(ctx, s.DB, probeCall{LivenessEpoch: &l.StatusChangedAt, ListingID: l.ID, SellerID: l.SellerID, Purpose: PurposeLiveness, Check: CheckLiveness,
		ViaEngine: true, Res: res, PriceID: l.PriceID, Cost: cost, Settle: true, OverheadTokens: adj, OverheadObserved: observed}); err != nil {
		return err
	}
	if res.OK {
		return nil
	}
	reason := ""
	if res.Reason == ReasonAuth || res.Reason == ReasonPayment {
		reason = enum.PauseUpstreamAuth
	} else {
		var fails int
		if err := s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE NOT success) FROM (
			SELECT success FROM verification_probe_calls WHERE listing_id = $1 AND purpose = $2
			AND (liveness_epoch=$3 OR (liveness_epoch IS NULL AND created_at >= $3))
			ORDER BY created_at DESC,id DESC LIMIT 3) t
			HAVING count(*) = 3`, l.ID, PurposeLiveness, l.StatusChangedAt).Scan(&fails); err != nil && !db.IsNoRows(err) {
			return err
		}
		if fails == 3 {
			reason = enum.PauseUnavailable
		}
	}
	if reason == "" {
		return nil
	}
	paused := false
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		// 旧探活的用量照常入账，但不能跨过暂停、恢复或换凭据后再次停用挂牌。
		var current bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM listings l JOIN assets a ON a.id=l.asset_id
			WHERE l.id=$1 AND l.status=$2 AND l.status_changed_at=$3 AND a.current_version_id IS NOT DISTINCT FROM $4::bigint FOR UPDATE OF l)`,
			l.ID, enum.ListingListed, l.StatusChangedAt, l.AssetVersionID).Scan(&current); err != nil || !current {
			return err
		}
		h := currentHooks()
		ok, err := h.PauseListing(ctx, tx, l.ID, reason)
		if err != nil || !ok {
			return err
		}
		paused = true
		if err := h.RaiseRisk(ctx, tx, RiskEvent{RuleCode: "liveness_failed", ListingID: l.ID, Action: enum.RiskPauseListing,
			Evidence: map[string]any{"reason": res.Reason, "status_code": res.Status}}); err != nil {
			return err
		}
		return h.Notify(ctx, tx, Notice{UserID: l.SellerID, Event: "listing_paused", Title: "挂牌已被系统暂停",
			Body: "挂牌 " + l.PublicID() + " 连通性检查失败（" + ReasonText(res.Reason) + "），已暂停接单。请在「我的挂牌」查看恢复方式和进度。"})
	})
	if err == nil && paused {
		s.refreshMarket(ctx, l.ModelCode)
	}
	return err
}

// ---- 每日地址复查（4.5 S2、S4、S9）----

// 地址复查结果码（verification_address_checks.result）。
const (
	addrOK          int16 = 1
	addrForbidden   int16 = 2
	addrRedirect    int16 = 3
	addrUnreachable int16 = 4
	addrInvalid     int16 = 5
)

type addrAsset struct {
	id, seller    int64
	baseURL       string
	proto         int16
	cipher, dek   []byte
	kek           string
	upstreamModel string
	listing       int64
	prevIPs       []string
	changeDay     *time.Time
	changesToday  int
	proxy         *proxyaddr.Addr // 卖家出站代理（正式配置，不含凭证）
	proxyRev      int64           // assets.proxy_rev：反代地址槽位段 f<rev> 的版本号
}

// AddressRecheck 是 verification.address_recheck：对有在售或暂停挂牌的资产每天复查一次：重新解析并按 S2 检查，
// 用不跟随重定向的客户端经上游出站代理直连发一次最小请求；命中禁止网段或返回 3xx 的，暂停该资产下全部在售挂牌（pause_reason=address）。
func (s *Service) AddressRecheck(ctx context.Context) (int, error) {
	s.init()
	if s.RequireEgressProxy && s.EgressProxy == "" && s.DirectTransport == nil {
		// 非开发环境必须经上游出站代理直连卖家地址（S3）；未配置时不发任何直连请求，也不改挂牌状态
		return 0, errors.New("verification: 非开发环境未配置 ST_EGRESS_UPSTREAM_PROXY，拒绝直连卖家地址")
	}
	p := s.params(ctx)
	rows, err := s.DB.Query(ctx, `
		SELECT a.id, a.seller_id, a.base_url, a.protocol, a.api_key_cipher, a.dek_wrapped, a.kek_version,
		       l.upstream_model, l.id, COALESCE(c.resolved_ips, '{}'), c.change_day, COALESCE(c.changes_today, 0),
		       a.proxy_scheme, a.proxy_host, a.proxy_port, a.proxy_user_set, a.proxy_rev
		  FROM assets a
		  JOIN LATERAL (SELECT id, upstream_model FROM listings WHERE asset_id = a.id AND status IN ($1, $2)
		                 ORDER BY (status = $1) DESC, id LIMIT 1) l ON true
		  LEFT JOIN verification_address_checks c ON c.asset_id = a.id
		 WHERE a.deleted_at IS NULL AND (c.checked_at IS NULL OR c.checked_at < now() - interval '24 hours')
		 ORDER BY c.checked_at NULLS FIRST LIMIT 50`, enum.ListingListed, enum.ListingPaused)
	if err != nil {
		return 0, err
	}
	var list []addrAsset
	for rows.Next() {
		var a addrAsset
		var pxScheme *int16
		var pxHost *string
		var pxPort *int
		var pxUser bool
		if err := rows.Scan(&a.id, &a.seller, &a.baseURL, &a.proto, &a.cipher, &a.dek, &a.kek, &a.upstreamModel, &a.listing,
			&a.prevIPs, &a.changeDay, &a.changesToday, &pxScheme, &pxHost, &pxPort, &pxUser, &a.proxyRev); err != nil {
			rows.Close()
			return 0, err
		}
		a.proxy = proxyOf(pxScheme, pxHost, pxPort, pxUser)
		list = append(list, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, a := range list {
		if err := s.recheckAsset(ctx, a, p); err != nil {
			return 0, err
		}
	}
	return len(list), nil
}

func (s *Service) upstreamKey(ctx context.Context, a addrAsset) (string, error) {
	if s.Opener == nil {
		return "", errors.New("verification: 当前进程不能解密卖家 Key")
	}
	sealed := crypto.Sealed{Ciphertext: a.cipher, WrappedDEK: a.dek, KEKVersion: a.kek}
	var lastErr error
	for _, aad := range []string{"asset:" + ids.Format(ids.Asset, a.id), "asset:" + strconv.FormatInt(a.id, 10)} {
		b, err := s.Opener.OpenFor(ctx, crypto.PurposeUpstreamKey, sealed, aad)
		if err == nil {
			k := string(b)
			crypto.Zero(b)
			return k, nil
		}
		lastErr = err
	}
	return "", lastErr
}

// directProbe 直连上游发一次最小请求，不跟随重定向。返回结果码与原因类别、HTTP 状态。
func (s *Service) directProbe(ctx context.Context, a addrAsset, key string, p params) (int16, string, int) {
	base := strings.TrimRight(a.baseURL, "/")
	var path string
	var body []byte
	if a.proto == enum.ProtocolAnthropic {
		path = "/v1/messages"
		body, _ = json.Marshal(map[string]any{"model": a.upstreamModel, "max_tokens": 1, "messages": []Message{{Role: "user", Content: "hi"}}})
	} else {
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		path = "/chat/completions"
		body, _ = json.Marshal(map[string]any{"model": a.upstreamModel, "max_tokens": 1, "messages": []Message{{Role: "user", Content: "hi"}}})
	}
	timeout := time.Duration(p.ConnectTimeoutSecs+20) * time.Second
	target := base + path
	var cl *http.Client
	if a.proxy != nil {
		// 配了卖家出站代理：经 egress 反代（f 槽位）走卖家代理访问上游，不走 CONNECT；egress 在内网，不做 IP 校验
		if s.ReverseBase == "" {
			return addrUnreachable, ReasonUnreachable, 0
		}
		u, err := proxyaddr.ViaReverse(proxyaddr.ReversePrefix(s.ReverseBase, ids.Format(ids.Asset, a.id), proxyaddr.SlotFormal, a.proxyRev), target)
		if err != nil {
			return addrInvalid, ReasonInvalidAddress, 0
		}
		target, cl = u, newReverseClient(timeout, s.DirectTransport)
	} else {
		cl = newDirectClient(s.EgressProxy, ParsePlatformIPs(s.PlatformIPs), timeout, s.DirectTransport)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(string(body)))
	if err != nil {
		return addrInvalid, ReasonInvalidAddress, 0
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		if a.proto == enum.ProtocolAnthropic {
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	resp, err := cl.Do(req)
	if err != nil {
		if errors.Is(err, errForbiddenDial) {
			return addrForbidden, ReasonForbiddenIP, 0
		}
		return addrUnreachable, ReasonUnreachable, 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return addrRedirect, ReasonRedirect, resp.StatusCode
	}
	if reason := resp.Header.Get(egressReasonHeader); a.proxy != nil && reason != "" && resp.StatusCode >= 400 {
		// egress 反代自己判的失败（不是上游应答）：上游 3xx 被改写成 502；代理地址落到禁止网段；其余按连不上（交给探活规则，不在这里暂停）
		switch reason {
		case "upstream_redirect":
			return addrRedirect, ReasonRedirect, resp.StatusCode
		case "proxy_forbidden":
			return addrForbidden, ReasonProxyForbidden, resp.StatusCode
		}
		return addrUnreachable, ReasonUnreachable, resp.StatusCode
	}
	return addrOK, "", resp.StatusCode
}

func (s *Service) recheckAsset(ctx context.Context, a addrAsset, p params) error {
	ar := ValidateAddress(ctx, a.baseURL, AddrPolicy{AllowedPorts: p.AllowedPorts, PlatformIPs: ParsePlatformIPs(s.PlatformIPs), PlatformHosts: s.PlatformHosts, Resolver: s.Resolver, DevHosts: s.DevHosts})
	result, reason, status := addrOK, "", 0
	decrypted := false
	_, _, isDev := devHost(a.baseURL, s.DevHosts)
	proxyReason := ""
	if a.proxy != nil {
		// 卖家出站代理地址每天再查一次：解析到禁止网段与上游地址不安全同档（暂停该资产全部在售挂牌）
		_, proxyReason = checkProxy(ctx, s.ProxyPolicy, *a.proxy)
	}
	switch {
	case proxyReason == ReasonProxyForbidden || proxyReason == ReasonProxyInvalid:
		result, reason = addrForbidden, proxyReason
		if proxyReason == ReasonProxyInvalid {
			result = addrInvalid
		}
	case isDev && a.proxy == nil:
		// 开发白名单地址（容器内主机名，宿主机不可直连）：不做直连复查
	case ar.Reason == ReasonInvalidAddress:
		result, reason = addrInvalid, ReasonInvalidAddress
	case ar.Reason == ReasonForbiddenIP:
		result, reason = addrForbidden, ReasonForbiddenIP
	case ar.Reason == ReasonUnreachable:
		result, reason = addrUnreachable, ReasonUnreachable
	default:
		key, err := s.upstreamKey(ctx, a)
		if err != nil {
			s.Log.Warn("verification: 地址复查解不开卖家 Key，改为不带 Key 探测", "asset", ids.Format(ids.Asset, a.id))
		}
		decrypted = err == nil
		result, reason, status = s.directProbe(ctx, a, key, p)
	}
	day := beijingDayStart(s.now())
	changed := len(a.prevIPs) > 0 && len(ar.IPs) > 0 && !slices.Equal(a.prevIPs, ar.IPs)
	changes := a.changesToday
	if a.changeDay == nil || !a.changeDay.Equal(day) {
		changes = 0
	}
	if changed {
		changes++
	}
	var pausedModels []string
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		pausedModels = nil
		ips := ar.IPs
		if len(ips) == 0 {
			ips = a.prevIPs
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO verification_address_checks (asset_id, checked_at, resolved_ips, result, detail, change_day, changes_today)
			VALUES ($1, now(), $2, $3, $4, $5, $6)
			ON CONFLICT (asset_id) DO UPDATE SET checked_at = EXCLUDED.checked_at, resolved_ips = EXCLUDED.resolved_ips, result = EXCLUDED.result,
			       detail = EXCLUDED.detail, change_day = EXCLUDED.change_day, changes_today = EXCLUDED.changes_today, updated_at = now()`,
			a.id, ips, result, nullStr(reason), day, changes); err != nil {
			return err
		}
		if decrypted {
			// 每次解密有审计
			if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "kms.decrypt", ObjectType: "asset",
				ObjectID: ids.Format(ids.Asset, a.id), After: map[string]any{"purpose": "address_recheck"}}); err != nil {
				return err
			}
		}
		h := currentHooks()
		if changed {
			s.Log.Info("verification: 资产解析结果变化", "asset", ids.Format(ids.Asset, a.id), "changes_today", changes)
			if int64(changes) > p.DNSChangeAlert {
				if err := h.RaiseRisk(ctx, tx, RiskEvent{RuleCode: "dns_change", ListingID: a.listing, Action: enum.RiskAlert,
					Evidence: map[string]any{"asset_id": ids.Format(ids.Asset, a.id), "changes_today": changes}}); err != nil {
					return err
				}
			}
		}
		if result != addrForbidden && result != addrRedirect && result != addrInvalid {
			return nil
		}
		lrows, err := tx.Query(ctx, `SELECT id, model_code FROM listings WHERE asset_id = $1 AND status = $2 FOR UPDATE`, a.id, enum.ListingListed)
		if err != nil {
			return err
		}
		var lst []int64
		models := map[int64]string{}
		for lrows.Next() {
			var id int64
			var m string
			if err := lrows.Scan(&id, &m); err != nil {
				lrows.Close()
				return err
			}
			lst = append(lst, id)
			models[id] = m
		}
		lrows.Close()
		if err := lrows.Err(); err != nil {
			return err
		}
		for _, id := range lst {
			ok, err := h.PauseListing(ctx, tx, id, enum.PauseAddress)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			pausedModels = append(pausedModels, models[id])
			if err := h.RaiseRisk(ctx, tx, RiskEvent{RuleCode: "address_unsafe", ListingID: id, Action: enum.RiskPauseListing,
				Evidence: map[string]any{"asset_id": ids.Format(ids.Asset, a.id), "reason": reason, "status_code": status}}); err != nil {
				return err
			}
			if err := h.Notify(ctx, tx, Notice{UserID: a.seller, Event: "listing_paused", Title: "挂牌已被系统暂停",
				Body: "挂牌 " + ids.Format(ids.Listing, id) + " 地址复查未通过（" + ReasonText(reason) + "），已暂停。"}); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "asset.address_recheck_failed", ObjectType: "asset",
			ObjectID: ids.Format(ids.Asset, a.id), After: map[string]any{"reason": reason, "paused_listings": len(lst)}})
	})
	if err == nil {
		for _, m := range dedupe(pausedModels) {
			s.refreshMarket(ctx, m)
		}
	}
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
