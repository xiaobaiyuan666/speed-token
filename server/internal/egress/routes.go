package egress

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"speedtoken/server/internal/platform/ids"
)

// Route 是反向代理模式的一条路由（asset 的 GET /internal/egress/routes 一项）。Sealed 是 egress 公钥封装的代理配置，
// 只在建连接池时解封。
type Route struct {
	AssetID  int64
	Asset    string // ast_…
	Slot     string // f 正式 / p 待生效
	Origin   string // https://host:port
	BasePath string
	Rev      int64 // f：proxy_rev；p：pending_version_id（proxyaddr 槽位段的版本号）
	Sealed   []byte
}

// RouteSource 是路由表。rev 是请求路径槽位段里的版本号（proxyaddr.ParseSlotSegment），≥ 0 时按 (资产, 槽位, rev) 精确查；
// < 0（旧写法，不带版本号）取该槽位版本号最大的一条。loaded 为 false 表示从未成功加载。
type RouteSource interface {
	Route(ctx context.Context, assetID int64, slot string, rev int64) (r Route, ok, loaded bool)
}

type routeJSON struct {
	Asset    string `json:"asset"`
	Slot     string `json:"slot"`
	Origin   string `json:"origin"`
	BasePath string `json:"base_path"`
	Rev      int64  `json:"rev"`
	Sealed   []byte `json:"sealed"`
}

type routesBody struct {
	Version string      `json:"version"`
	Routes  []routeJSON `json:"routes"`
}

type routeKey struct {
	asset int64
	slot  string
}

// RouteTable 从业务层 GET /internal/egress/routes（asset 实现）拉取反代路由表并缓存。刷新与补拉策略与 Allowlist 相同：
// 定时刷新（ETag，未变化回 304）；查不到时补拉一次（两次补拉至少间隔 MinRefetch），刚上架第一步配了代理的草稿马上可用；
// 拉取失败沿用上一份；从未成功过则一律按「缺路由」处理。
//
// 同一 (资产, 槽位) 可以同时有多条不同版本号的路由：正式代理或正式地址刚切换时，业务层把旧的 f 路由保留一段过渡期
// （LiteLLM 多进程切到新 api_base 之前，旧地址的正式流量继续走旧代理 / 旧 origin）。请求按路径里的版本号精确命中，
// 缓存里没有这个版本号就补拉——上一次待生效变更留下的旧路由不会被当成新的。
type RouteTable struct {
	URL        string
	Client     *http.Client
	Interval   time.Duration // 默认 15 秒
	MinRefetch time.Duration // 默认 1 秒
	Log        *slog.Logger

	mu        sync.RWMutex
	routes    map[routeKey][]Route // 按 Rev 从大到小
	version   string
	loadedAt  time.Time
	fetchMu   sync.Mutex
	lastFetch time.Time
}

// NewRouteTable 构造路由表缓存。
func NewRouteTable(url string, log *slog.Logger) *RouteTable {
	if log == nil {
		log = slog.Default()
	}
	return &RouteTable{URL: url, Client: &http.Client{Timeout: 5 * time.Second}, Interval: 15 * time.Second, MinRefetch: time.Second, Log: log}
}

// Run 定时刷新，直到 ctx 结束。
func (t *RouteTable) Run(ctx context.Context) {
	iv := t.Interval
	if iv <= 0 {
		iv = 15 * time.Second
	}
	_ = t.Refresh(ctx, true)
	tk := time.NewTicker(iv)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			_ = t.Refresh(ctx, true)
		}
	}
}

// Refresh 拉一次路由表。force 为假时受 MinRefetch 限制（未命中补拉用）。
func (t *RouteTable) Refresh(ctx context.Context, force bool) error {
	missAt := time.Now()
	t.fetchMu.Lock()
	defer t.fetchMu.Unlock()
	min := t.MinRefetch
	if min <= 0 {
		min = time.Second
	}
	if !force {
		// 未命中补拉。排队期间别人已经在本次未命中之后拉过了，直接用那次的结果（防并发未命中一齐打 api）；
		// 上次拉取不到 min 时，等到间隔满再拉，而不是直接放弃——否则上次拉取后不到 1 秒新建的条目会被判「找不到」
		// （e2e h 步偶发「出站代理暂不可用」即此：配置刚保存、探测立即走反代，路由表 1 秒内刚拉过）。
		if t.lastFetch.After(missAt) {
			return nil
		}
		if wait := min - time.Since(t.lastFetch); wait > 0 {
			tm := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				tm.Stop()
				return ctx.Err()
			case <-tm.C:
			}
		}
	}
	t.lastFetch = time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return err
	}
	t.mu.RLock()
	ver := t.version
	t.mu.RUnlock()
	if ver != "" {
		req.Header.Set("If-None-Match", `"`+ver+`"`)
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		t.Log.Warn("egress routes fetch failed", "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		t.mu.Lock()
		t.loadedAt = time.Now()
		t.mu.Unlock()
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("egress routes: status %d", resp.StatusCode)
		t.Log.Warn("egress routes fetch failed", "err", err)
		return err
	}
	var b routesBody
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&b); err != nil {
		t.Log.Warn("egress routes decode failed", "err", err)
		return err
	}
	t.Set(b.Version, b.Routes)
	return nil
}

// Set 直接替换路由表（测试与 Refresh 用）。资产 ID 解析不了或槽位不认识的项丢弃并记日志。
func (t *RouteTable) Set(version string, items []routeJSON) {
	m := make(map[routeKey][]Route, len(items))
	bad, n := 0, 0
	for _, it := range items {
		id, err := ids.Parse(ids.Asset, it.Asset)
		if err != nil || (it.Slot != SlotFormal && it.Slot != SlotPending) || it.Rev < 0 {
			bad++
			continue
		}
		k := routeKey{id, it.Slot}
		dup := false
		for _, x := range m[k] {
			dup = dup || x.Rev == it.Rev
		}
		if dup { // 同版本号重复：留第一条
			bad++
			continue
		}
		m[k] = append(m[k], Route{AssetID: id, Asset: it.Asset, Slot: it.Slot, Origin: it.Origin, BasePath: it.BasePath, Rev: it.Rev, Sealed: it.Sealed})
		n++
	}
	for k := range m {
		rs := m[k]
		sort.Slice(rs, func(i, j int) bool { return rs[i].Rev > rs[j].Rev })
	}
	t.mu.Lock()
	changed := t.version != version
	t.routes, t.version, t.loadedAt = m, version, time.Now()
	t.mu.Unlock()
	if changed {
		// 只打条数，不打代理信息
		t.Log.Info("egress routes loaded", "version", version, "routes", n, "skipped", bad)
	}
}

func (t *RouteTable) lookup(assetID int64, slot string, rev int64) (Route, bool, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.routes == nil {
		return Route{}, false, false
	}
	rs := t.routes[routeKey{assetID, slot}]
	if len(rs) == 0 {
		return Route{}, false, true
	}
	if rev < 0 {
		return rs[0], true, true
	}
	for _, r := range rs {
		if r.Rev == rev {
			return r, true, true
		}
	}
	return Route{}, false, true
}

// Route 实现 RouteSource。未命中（含缓存里只有别的版本号）时补拉一次再查。
func (t *RouteTable) Route(ctx context.Context, assetID int64, slot string, rev int64) (Route, bool, bool) {
	r, ok, loaded := t.lookup(assetID, slot, rev)
	if ok {
		return r, true, true
	}
	if err := t.Refresh(ctx, false); err != nil && !loaded {
		return Route{}, false, false
	}
	return t.lookup(assetID, slot, rev)
}

// Version 返回当前版本与加载时间。
func (t *RouteTable) Version() (string, time.Time) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.version, t.loadedAt
}
