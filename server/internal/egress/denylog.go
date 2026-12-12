package egress

import (
	"context"
	"log/slog"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// DenyLog 把拒绝记录异步写进 risk 的 egress_denied_logs（按表契约：id、host、port、ip、reason、asset_id、listing_id、
// route_slot、route_rev（反代模式的槽位与路由版本号）、created_at；
// risk 只读并在 GET /api/admin/egress/denied 展示）。反代模式（卖家出站代理）的失败记录 asset_id 直接取路由；
// CONNECT 模式的 asset_id / listing_id 按 host 尽力关联在册资产（DNS 重绑定、
// 换地址后解析到内网这类「名单内主机被拒」能落到具体资产）；IP 字面量与名单外主机关联不到，留空。
//
// 写库不阻塞代理：缓冲满了丢弃并记日志。同一 (host, port, ip, reason) 在 Dedupe 窗口内只写一行，防止被刷爆；
// 访问日志里每次拒绝都有。
type DenyLog struct {
	DB     db.Querier
	Log    *slog.Logger
	Dedupe time.Duration // 默认 5 秒

	ch     chan Denial
	mu     sync.Mutex
	recent map[string]time.Time
}

// NewDenyLog 构造写入器；q 为 nil 时只打日志。
func NewDenyLog(q db.Querier, log *slog.Logger) *DenyLog {
	if log == nil {
		log = slog.Default()
	}
	return &DenyLog{DB: q, Log: log, Dedupe: 5 * time.Second, ch: make(chan Denial, 1024), recent: map[string]time.Time{}}
}

// Add 是 Options.OnDeny。
func (l *DenyLog) Add(d Denial) {
	if l == nil || l.DB == nil {
		return
	}
	key := d.Host + "|" + strconv.Itoa(d.Port) + "|" + ipStr(d.IP) + "|" + d.Reason + "|" + strconv.FormatInt(d.AssetID, 10) +
		"|" + d.Slot + "|" + strconv.FormatInt(d.Rev, 10)
	l.mu.Lock()
	if t, ok := l.recent[key]; ok && d.Time.Sub(t) < l.Dedupe {
		l.mu.Unlock()
		return
	}
	l.recent[key] = d.Time
	if len(l.recent) > 4096 {
		for k, t := range l.recent {
			if d.Time.Sub(t) >= l.Dedupe {
				delete(l.recent, k)
			}
		}
	}
	l.mu.Unlock()
	select {
	case l.ch <- d:
	default:
		l.Log.Warn("egress denied log buffer full, dropped", "host", d.Host, "reason", d.Reason)
	}
}

// Run 消费缓冲并写库，直到 ctx 结束（结束前把已缓冲的写完，最多 3 秒）。
func (l *DenyLog) Run(ctx context.Context) {
	if l == nil || l.DB == nil {
		return
	}
	for {
		select {
		case d := <-l.ch:
			l.write(ctx, d)
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for {
				select {
				case d := <-l.ch:
					l.write(fctx, d)
				default:
					return
				}
			}
		}
	}
}

func (l *DenyLog) write(ctx context.Context, d Denial) {
	wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var ip *string
	if d.IP.IsValid() {
		s := d.IP.WithZone("").String()
		ip = &s
	}
	var port *int
	if d.Port > 0 {
		port = &d.Port
	}
	host := d.Host
	if host == "" {
		host = "-"
	}
	if len(host) > 255 {
		host = host[:255]
	}
	var assetID, listingID *int64
	if d.AssetID > 0 {
		// 反代模式：资产直接取路由，挂牌取该资产最新的一个
		a := d.AssetID
		assetID = &a
		var li *int64
		if err := l.DB.QueryRow(wctx, `SELECT (SELECT l.id FROM listings l WHERE l.asset_id = $1 ORDER BY l.id DESC LIMIT 1)`, a).Scan(&li); err == nil {
			listingID = li
		}
	} else if _, err := netip.ParseAddr(host); err != nil && host != "-" {
		// 尽力关联：同 base_host（或待生效新地址）的最新在册资产，及其最新挂牌
		var a, li *int64
		err := l.DB.QueryRow(wctx, `
			SELECT a.id, (SELECT l.id FROM listings l WHERE l.asset_id = a.id ORDER BY l.id DESC LIMIT 1)
			  FROM assets a
			 WHERE a.deleted_at IS NULL AND (a.base_host = $1 OR a.pending_base_host = $1)
			 ORDER BY a.id DESC LIMIT 1`, host).Scan(&a, &li)
		if err == nil {
			assetID, listingID = a, li
		}
	}
	slot, rev := routeSlotOf(d)
	if _, err := l.DB.Exec(wctx, `INSERT INTO egress_denied_logs (id, host, port, ip, reason, asset_id, listing_id, route_slot, route_rev, created_at)
		VALUES ($1, $2, $3, $4::inet, $5, $6, $7, $8, $9, $10)`, ids.New(), host, port, ip, d.Reason, assetID, listingID, slot, rev, d.Time); err != nil {
		l.Log.Error("egress denied log write failed", "host", host, "reason", d.Reason, "err", err)
	}
}

// routeSlotOf 把反代失败的槽位与版本号换成库里的 route_slot（enum.RouteSlot*）/ route_rev；CONNECT 模式或路径没带版本号时为 NULL。
func routeSlotOf(d Denial) (*int16, *int64) {
	var slot *int16
	switch d.Slot {
	case SlotFormal:
		v := enum.RouteSlotFormal
		slot = &v
	case SlotPending:
		v := enum.RouteSlotPending
		slot = &v
	default:
		return nil, nil
	}
	if d.Rev < 0 {
		return slot, nil
	}
	r := d.Rev
	return slot, &r
}
