package account

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/wallet"
)

// 新用户体验额度。
// 注册事务里发：手机号验证（注册要短信验证码）即发、不要求首次实付；其余照赠送余额规则（只能用于自营挂牌、不可退、不可结算）。
// 防薅：同一设备只发一次（含该设备已登录过其他账号）、同一注册 IP 每天上限、全平台每天合计封顶；不符合的照常注册、不发，
// 原因只记在 trial_credit_grants.skip_reason（运营总览看被拦次数），不告诉用户具体原因。

// trialLockKey 是发放判断的事务级咨询锁，保证单日合计与单 IP 计数在并发注册下不超。
const trialLockKey int64 = 0x5452_4941_4c00 // "TRIAL"

// TrialSkip 是没发体验额度的原因。
const (
	TrialSkipDisabled   = "disabled"
	TrialSkipNoDevice   = "no_device"
	TrialSkipDevice     = "device"
	TrialSkipIPDaily    = "ip_daily"
	TrialSkipDailyTotal = "daily_total"
	// TrialSkipRelated：与已领过体验额度的账号相关（同组、疑似关联、同设备或现算弱信号得分达到 60），不发
	TrialSkipRelated = "related"
)

// grantTrial 在注册事务里判断并发放体验额度，返回实际发放额（微元，0 = 没发）。
// userTask 是本次注册入队的 user.create 任务：额度同步到引擎（user.budget）要等引擎用户建好。
// ua、inviter（邀请人，0 = 没有）用于的关联拦截：与已领过体验额度的账号弱信号现算得分达到阈值的不发。
func (h *handlers) grantTrial(ctx context.Context, tx pgx.Tx, uid int64, deviceRaw, ip string, now time.Time, userTask int64, ua string, inviter int64) (int64, error) {
	amount, ipDaily, dailyTotal := h.trialSettings(ctx)
	devHash := signals.Hash(h.d.Hasher, enum.SignalDevice, deviceRaw)
	ipHash := trialIPHash(h.d.Hasher, ip)
	reason := ""
	switch {
	case amount <= 0:
		reason = TrialSkipDisabled
	case devHash == "":
		reason = TrialSkipNoDevice
	}
	if reason == "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, trialLockKey); err != nil {
			return 0, err
		}
		dayStart := startOfDay(now)
		var devUsed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trial_credit_grants WHERE device_hash = $1 AND amount > 0)
			OR EXISTS (SELECT 1 FROM identity_signals WHERE kind = $2 AND value_hash = $1 AND user_id <> $3)`,
			devHash, enum.SignalDevice, uid).Scan(&devUsed); err != nil {
			return 0, err
		}
		var ipCount, total int64
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE ip_hash = $2), COALESCE(SUM(amount), 0)
			FROM trial_credit_grants WHERE amount > 0 AND created_at >= $1`, dayStart, ipHash).Scan(&ipCount, &total); err != nil {
			return 0, err
		}
		switch {
		case devUsed:
			reason = TrialSkipDevice
		case ipHash != "" && ipCount >= ipDaily:
			reason = TrialSkipIPDaily
		case total+amount > dailyTotal:
			reason = TrialSkipDailyTotal
		}
	}
	if reason == "" {
		related, err := h.trialRelated(ctx, tx, ip, ua, inviter, now)
		if err != nil {
			return 0, err
		}
		if related {
			reason = TrialSkipRelated
		}
	}
	granted := amount
	if reason != "" {
		granted = 0
	}
	var dev, iph, why any
	if devHash != "" {
		dev = devHash
	}
	if ipHash != "" {
		iph = ipHash
	}
	if reason != "" {
		why = reason
	}
	if _, err := tx.Exec(ctx, `INSERT INTO trial_credit_grants (user_id, amount, skip_reason, device_hash, ip_hash, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, uid, granted, why, dev, iph, now); err != nil {
		return 0, err
	}
	if granted == 0 {
		return 0, nil
	}
	b, err := wallet.Open(ctx, tx, uid)
	if err != nil {
		return 0, err
	}
	b.SyncAfter(userTask)
	if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: granted, RefType: enum.RefGiftGrant,
		RefID: uid, Remark: "新用户体验额度"}); err != nil {
		return 0, err
	}
	if _, err := b.Commit(ctx); err != nil {
		return 0, err
	}
	return granted, nil
}

// trialSettings 读三个设置；读不到时用迁移里的默认值（1 元 / 3 次 / 300 元）。
func (h *handlers) trialSettings(ctx context.Context) (amount, ipDaily, dailyTotal int64) {
	amount, ipDaily, dailyTotal = 1_000_000, 3, 300_000_000
	if h.d.Settings == nil {
		return
	}
	if v, err := h.d.Settings.Int64(ctx, settings.TrialCreditAmount); err == nil {
		amount = v
	}
	if v, err := h.d.Settings.Int64(ctx, settings.TrialCreditIPDaily); err == nil {
		ipDaily = v
	}
	if v, err := h.d.Settings.Int64(ctx, settings.TrialCreditDailyTotal); err == nil {
		dailyTotal = v
	}
	return
}

// startOfDay 返回 now 所在北京时间自然日的 0 点。
func startOfDay(now time.Time) time.Time {
	t := now.In(clock.Shanghai)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, clock.Shanghai)
}

// GET /api/auth/trial-credit：注册页、登录页当场注册弹窗显示「新用户送 ¥x 体验额度，可用于平台自营模型」用。
// 只给当前设置的金额（0 = 关闭，页面不显示这句）；能不能领到由注册时的防薅规则决定，这里不说。
func (h *handlers) trialCreditInfo(w http.ResponseWriter, r *http.Request) error {
	amount, _, _ := h.trialSettings(r.Context())
	if amount < 0 {
		amount = 0
	}
	httpx.OK(w, map[string]int64{"amount_micros": amount})
	return nil
}

// trialIPHash 是「同一注册 IP」的计数键：IPv4 按完整地址；IPv6 按所在 /64 网段（同一用户通常分到整段 /64，
// 段内换地址不能绕开单 IP 每天上限）。哈希算法与 identity_signals 的登录 IP / IP 网段信号相同。
func trialIPHash(hasher *crypto.Hasher, ip string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ""
	}
	if a.Unmap().Is4() {
		return signals.Hash(hasher, enum.SignalLoginIP, ip)
	}
	return signals.Hash(hasher, enum.SignalIPPrefix, signals.IPPrefix(ip))
}

// trialRelated 判断新账号是否与已领过体验额度的账号相关：注册事务里新账号的信号还没落库，
// 用本次请求的 IP、网段、UA 摘要与邀请人现算弱信号得分（acctgroup.FreshMatches），得分达到阈值的账号里有人领过就不发。
// 同设备已由上面的 device 规则挡住，同一 IPv4 地址 / IPv6 /64 由 ip_daily 管；这里补上「换了浏览器存储、换着同一网段里的地址、
// 同一浏览器先后注册」的批量小号，以及「邀请人领过、被邀请人同网段同浏览器紧接着注册」的自邀。
func (h *handlers) trialRelated(ctx context.Context, tx pgx.Tx, ip, ua string, inviter int64, now time.Time) (bool, error) {
	if h.d.Hasher == nil {
		return false, nil
	}
	f := acctgroup.Fresh{
		IPHash:     signals.Hash(h.d.Hasher, enum.SignalLoginIP, ip),
		PrefixHash: signals.Hash(h.d.Hasher, enum.SignalIPPrefix, signals.IPPrefix(ip)),
		UAHash:     signals.Hash(h.d.Hasher, enum.SignalUA, signals.UADigest(ua)),
		InvitedBy:  inviter,
		At:         now,
	}
	// 与单 IP 每天上限同一个键（IPv4 完整地址、IPv6 /64）的账号交给 ip_daily 管，这里不再按关联挡
	if a, err := netip.ParseAddr(strings.TrimSpace(ip)); err == nil && a.Unmap().Is4() {
		f.ExcludeKind, f.ExcludeHash = enum.SignalLoginIP, f.IPHash
	} else {
		f.ExcludeKind, f.ExcludeHash = enum.SignalIPPrefix, f.PrefixHash
	}
	hits, err := acctgroup.FreshMatches(ctx, tx, f)
	if err != nil || len(hits) == 0 {
		return false, err
	}
	var any bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trial_credit_grants WHERE user_id = ANY($1) AND amount > 0)`, acctgroup.HitUsers(hits)).Scan(&any)
	return any, err
}
