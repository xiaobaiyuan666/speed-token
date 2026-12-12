package egress

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Allowlist 从业务层 GET /internal/egress/allowlist（asset 实现）拉取登记主机名单并缓存。
// 定时刷新（带 ETag，未变化回 304）；名单未命中时补拉一次（两次补拉至少间隔 MinRefetch），
// 这样快速上架第一步刚建的草稿主机不用等下一个刷新周期。拉取失败沿用上一份名单；从未成功过则一律拒绝。
type Allowlist struct {
	URL        string
	Client     *http.Client
	Interval   time.Duration // 定时刷新，默认 15 秒
	MinRefetch time.Duration // 未命中补拉的最小间隔，默认 1 秒
	Log        *slog.Logger

	mu        sync.RWMutex
	hosts     map[string]map[int]bool
	version   string
	loadedAt  time.Time
	fetchMu   sync.Mutex
	lastFetch time.Time
}

// AllowHost 是名单的一项（asset 的 allowlist 响应还带 source，这里不用）。
type AllowHost struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type allowlistBody struct {
	Version string      `json:"version"`
	Hosts   []AllowHost `json:"hosts"`
}

// NewAllowlist 构造名单缓存。
func NewAllowlist(url string, log *slog.Logger) *Allowlist {
	if log == nil {
		log = slog.Default()
	}
	return &Allowlist{URL: url, Client: &http.Client{Timeout: 5 * time.Second}, Interval: 15 * time.Second, MinRefetch: time.Second, Log: log}
}

// Run 定时刷新，直到 ctx 结束。
func (a *Allowlist) Run(ctx context.Context) {
	iv := a.Interval
	if iv <= 0 {
		iv = 15 * time.Second
	}
	_ = a.Refresh(ctx, true)
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = a.Refresh(ctx, true)
		}
	}
}

// Refresh 拉一次名单。force 为假时受 MinRefetch 限制（未命中补拉用）。
func (a *Allowlist) Refresh(ctx context.Context, force bool) error {
	missAt := time.Now()
	a.fetchMu.Lock()
	defer a.fetchMu.Unlock()
	min := a.MinRefetch
	if min <= 0 {
		min = time.Second
	}
	if !force {
		// 未命中补拉。排队期间别人已经在本次未命中之后拉过了，直接用那次的结果（防并发未命中一齐打 api）；
		// 上次拉取不到 min 时，等到间隔满再拉，而不是直接放弃——否则上次拉取后不到 1 秒新建的条目会被判「找不到」
		// （e2e h 步偶发「出站代理暂不可用」即此：配置刚保存、探测立即走反代，路由表 1 秒内刚拉过）。
		if a.lastFetch.After(missAt) {
			return nil
		}
		if wait := min - time.Since(a.lastFetch); wait > 0 {
			tm := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				tm.Stop()
				return ctx.Err()
			case <-tm.C:
			}
		}
	}
	a.lastFetch = time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	a.mu.RLock()
	ver := a.version
	a.mu.RUnlock()
	if ver != "" {
		req.Header.Set("If-None-Match", `"`+ver+`"`)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		a.Log.Warn("egress allowlist fetch failed", "err", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		a.mu.Lock()
		a.loadedAt = time.Now()
		a.mu.Unlock()
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("egress allowlist: status %d", resp.StatusCode)
		a.Log.Warn("egress allowlist fetch failed", "err", err)
		return err
	}
	var b allowlistBody
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&b); err != nil {
		a.Log.Warn("egress allowlist decode failed", "err", err)
		return err
	}
	a.Set(b.Version, b.Hosts)
	return nil
}

// Set 直接替换名单（测试与 Refresh 用）。
func (a *Allowlist) Set(version string, hosts []AllowHost) {
	m := map[string]map[int]bool{}
	for _, h := range hosts {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h.Host)), ".")
		if host == "" {
			continue
		}
		port := h.Port
		if port == 0 {
			port = 443
		}
		if m[host] == nil {
			m[host] = map[int]bool{}
		}
		m[host][port] = true
	}
	a.mu.Lock()
	changed := a.version != version
	a.hosts, a.version, a.loadedAt = m, version, time.Now()
	a.mu.Unlock()
	if changed {
		a.Log.Info("egress allowlist loaded", "version", version, "hosts", len(m))
	}
}

func (a *Allowlist) lookup(host string, port int) (ok, loaded bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.hosts == nil {
		return false, false
	}
	ports := a.hosts[host]
	if port == 0 {
		return len(ports) > 0, true
	}
	return ports[port], true
}

// Allowed 实现 HostList。未命中时补拉一次再判。
func (a *Allowlist) Allowed(ctx context.Context, host string, port int) (bool, bool) {
	ok, loaded := a.lookup(host, port)
	if ok || port == 0 {
		return ok, loaded
	}
	if err := a.Refresh(ctx, false); err != nil && !loaded {
		return false, false
	}
	return a.lookup(host, port)
}

// Version 返回当前名单版本与加载时间。
func (a *Allowlist) Version() (string, time.Time) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.version, a.loadedAt
}
