package gateway

import (
	"net/http"
	"sync"
	"time"

	"speedtoken/server/internal/platform/httpx"
)

// 只改变智能路由的短期选择，不写挂牌状态。引擎组外的定向请求
// 也能避开已知故障。按挂牌、调用类型和流式模式分开，不存请求或用户标识。
const (
	lineFailureWindow = time.Minute
	lineFailureLimit  = 3
	lineCooldown      = 30 * time.Second
	lineMaxCooldown   = 5 * time.Minute
	lineProbation     = 2 * time.Minute
	lineIdleExpiry    = 10 * time.Minute
	lineStateLimit    = 4096
)

type lineKey struct {
	id       int64
	callType int16
	stream   bool
}

type lineState struct {
	failures   int
	delay      time.Duration
	until      time.Time // 冷却或单次恢复尝试截止时间。零值表示正常参与路由
	window     time.Time // 连续故障或恢复后加倍的截止时间
	expires    time.Time // 保留代次，直至此前在途的调用都已超时
	generation uint64
	probing    bool // 自然选中后已持有恢复名额

	// 只用于本机降级。共享缓存缺失该键时仍沿用本机独立观测，绝不补写。
	localOnly bool
	observed  uint64 // 避免迟到的快照覆盖本机最近一次判断
}

type lineHealth struct {
	mu         sync.Mutex
	states     map[lineKey]*lineState
	nextSweep  time.Time
	noMirrors  bool // 满载且没有可让位的镜像时避免每次失败重复扫描
	generation uint64
}

// 仅在首次失败时分配。长时间无流量的线路按期失效，不启动后台轮询。
func (h *lineHealth) get(key lineKey, now time.Time) *lineState {
	s := h.states[key]
	if s != nil && !now.Before(s.expires) {
		delete(h.states, key)
		return nil
	}
	return s
}

func (h *lineHealth) add(key lineKey, now time.Time) *lineState {
	if len(h.states) >= lineStateLimit && !now.Before(h.nextSweep) {
		for k, s := range h.states {
			if !now.Before(s.expires) {
				delete(h.states, k)
			}
		}
		h.nextSweep = now.Add(time.Minute)
	}
	if len(h.states) >= lineStateLimit {
		return nil
	}
	if h.states == nil {
		h.states = make(map[lineKey]*lineState)
	}
	s := &lineState{expires: now.Add(lineFailureWindow)}
	h.states[key] = s
	return s
}

// 本机独有观测无法从 Redis 重新读取。满载时只淘汰一条可重读的共享镜像，
// 试回中的名额和本机独有的冷却都要保留。调用方已持锁。
func (h *lineHealth) reserveLocal() {
	if len(h.states) < lineStateLimit || h.noMirrors {
		return
	}
	for k, s := range h.states {
		if s.observed != 0 && !s.localOnly && !s.probing {
			delete(h.states, k)
			return
		}
	}
	h.noMirrors = true
}

func (h *lineHealth) advance(s *lineState) {
	h.generation++
	s.generation = h.generation
}

// 冷却结束只代表可以验证。预检不取得试回资格，正在验证时不展示租约倒计时。
func (r *routeSummary) noteLine(s *lineState, now time.Time, shared, pinned bool) {
	if r == nil || s == nil {
		return
	}
	// 指定报价与备选可能来自两次不同的读取。只对有状态的线路标记范围。
	hadState := r.PinnedCooling || r.CoolingCheckSeconds > 0 || r.Recovering > 0 || r.CoolingDue > 0 || r.CoolingProbation > 0
	switch {
	case s.until.IsZero():
		if s.delay == 0 || !now.Before(s.window) {
			return
		}
		r.CoolingProbation++
		if pinned {
			r.PinnedRecovery = "probation"
		}
	case !now.Before(s.until):
		r.CoolingDue++
		if pinned {
			r.PinnedRecovery = "due"
		}
	default:
		if pinned {
			r.PinnedCooling = true
		}
		if s.probing {
			r.Recovering++
		} else {
			seconds := int((s.until.Sub(now) + time.Second - 1) / time.Second)
			if r.CoolingCheckSeconds == 0 || seconds < r.CoolingCheckSeconds {
				r.CoolingCheckSeconds = seconds
			}
		}
	}
	shared = shared && !s.localOnly
	if hadState && r.CoolingShared != shared {
		r.CoolingMixed = true
	}
	r.CoolingShared = shared && !r.CoolingMixed
}

// 只在已通过能力、预算、在售状态等约束的本批候选内避开故障。
// 指定、自定义、唯一供给和全部冷却时仍按原方案转发。
func (h *lineHealth) filter(p *plan, key lineKey, now time.Time, preview *routeSummary, shared bool) bool {
	if len(h.states) == 0 {
		return false
	}
	if p.pinned != nil {
		if preview != nil {
			key.id = p.pinned.ID
			preview.noteLine(h.get(key, now), now, shared, true)
		}
		return false
	}
	var skip, probing []int64
	trialReady := false
	for _, l := range p.cands {
		key.id = l.ID
		s := h.get(key, now)
		preview.noteLine(s, now, shared, false)
		if s == nil || s.until.IsZero() {
			continue
		}
		if now.Before(s.until) {
			skip = append(skip, l.ID)
			if s.probing {
				probing = append(probing, l.ID)
			}
		} else {
			trialReady = true
		}
	}
	// 若仅余冷却中的报价，优先保留未被其他请求试回的线路。
	if !p.custom && len(skip) == len(p.cands) && len(probing) > 0 && len(probing) < len(skip) {
		if preview != nil {
			preview.CoolingKept = len(skip) - len(probing)
		}
		skip = probing
	}
	if p.custom || len(skip) == len(p.cands) || len(p.cands) < 2 {
		if preview != nil {
			preview.CoolingKept = len(skip)
		}
		return false
	}
	if len(skip) > 0 {
		for _, id := range skip {
			p.tried[id] = true
		}
		p.cands = keepL(p.cands, func(l *Listing) bool { return !p.tried[l.ID] })
		if preview != nil {
			preview.Cooling = len(skip)
		} else {
			lineEvents.Inc("bypass")
		}
	}
	if len(skip) > 0 || trialReady {
		p.group, p.restricted = false, true
	}
	return trialReady
}

func (p *plan) nextTarget(generation uint64) target {
	t := target{listing: p.pinned, pinned: p.pinned != nil, generation: generation}
	if !t.pinned && !p.group {
		t.listing = p.pick()
		if t.listing != nil {
			p.tried[t.listing.ID] = true
		}
	}
	return t
}

func (x *exchange) selectLine(p *plan, preview *routeSummary) target {
	key := lineKey{callType: x.ct, stream: x.stream}
	if view := x.g.readLines(p, key); view != nil {
		return view.selectLine(x.g, p, key, preview)
	}
	h := &x.g.lines
	h.mu.Lock()
	now := x.g.now()
	trialReady := h.filter(p, key, now, preview, false)
	gen := h.generation
	if preview != nil || !trialReady {
		h.mu.Unlock()
		if preview != nil {
			return target{}
		}
		return p.nextTarget(gen)
	}
	defer h.mu.Unlock()
	// 不把恢复线路提到更高优先级。自然选中时才占名额，避免并发涌入。
	t := p.nextTarget(gen)
	if t.listing != nil {
		key.id = t.listing.ID
		if s := h.get(key, now); s != nil && !s.until.IsZero() && !now.Before(s.until) {
			x.g.claimLocal(s, now)
			t.trial = true
			t.generation = s.generation
			lineEvents.Inc("trial")
		}
	}
	return t
}

// 调用方已持有本机锁。
func (g *Gateway) claimLocal(s *lineState, now time.Time) {
	g.lines.claim(s, now, g.tMax)
	s.localOnly = true
	s.observed = g.lineIO.sequence.Add(1)
}

func (h *lineHealth) claim(s *lineState, now time.Time, timeout time.Duration) {
	h.advance(s)
	s.probing = true
	s.until = now.Add(max(timeout, lineCooldown))
	s.expires = s.until.Add(lineIdleExpiry)
}

func (g *Gateway) observeLine(t target, m *Meter) {
	key := lineKey{id: m.ListingID, callType: m.CallType, stream: m.IsStream}
	// 不使用整组失败的推测归因，不把客户端、平台审核、预算、引擎密钥错误算到线路。
	limited := m.ErrorCode == string(httpx.CodeRateLimitExceeded)
	failed := limited || m.ErrorCode == string(httpx.CodeUpstreamError) || m.ErrorCode == string(httpx.CodeNoAvailableChannel)
	success := m.StatusCode == http.StatusOK && m.ErrorCode == ""
	ignore := key.id == 0 || m.GroupFailed || m.responseLimit || m.ClientDisconnect || m.SafetyBlocked != SafetyNone || (!failed && !success)
	if ignore && !t.trial {
		return
	}

	release := t.trial && (ignore || key.id != t.listing.ID)
	if release {
		key.id = t.listing.ID
	}
	result := lineResult{key: key, trial: t.trial, success: success, limited: limited, release: release, now: m.EndedAt, timeout: g.tMax, generation: t.generation}
	if t.shared != nil {
		t.shared.commit(g, result)
		return
	}
	g.observeLocal(result)
}

func (g *Gateway) observeLocal(r lineResult) {
	h := &g.lines
	h.mu.Lock()
	if g.rdb != nil && !r.release && !r.success && h.get(r.key, r.now) == nil {
		h.reserveLocal()
	}
	event := h.observe(r)
	if s := h.states[r.key]; s != nil && (event != "" || r.generation >= s.generation) {
		s.localOnly = true
		s.observed = g.lineIO.sequence.Add(1)
	}
	h.mu.Unlock()
	recordLineEvent(event)
}

// 保留原有的累计指标。分钟汇总只写具体结果，同一结果不会在 Redis 重复计数。
func recordLineEvent(event string) {
	if event == "" {
		return
	}
	lineEvents.Inc(event)
	switch event {
	case "trial_success":
		lineEvents.Inc("recovered")
	case "trial_failed", "relapse":
		lineEvents.Inc("reopen")
	}
}

type lineResult struct {
	key                              lineKey
	trial, success, limited, release bool
	now                              time.Time
	timeout                          time.Duration
	generation                       uint64
}

// 本地与跨实例共用同一个状态机。仅在写入成功后记指标，竞争失败重算不会重复计数。
func (h *lineHealth) observe(t lineResult) (event string) {
	now, key := t.now, t.key
	s := h.get(key, now)
	if t.release {
		if s != nil && s.probing && s.generation == t.generation {
			h.advance(s)
			event = "trial_released"
			s.until = now
			s.probing = false
		}
		return
	}
	if s != nil && s.probing && !t.trial && now.Before(s.until) {
		return
	}
	// 较早发出的并发请求晚到，不能覆盖更新的冷却或恢复决定。
	if s != nil && t.generation < s.generation {
		return
	}
	if t.success {
		if s == nil {
			return
		}
		if !s.until.IsZero() {
			h.advance(s)
			s.until = time.Time{}
			s.probing = false
			s.window = now.Add(lineProbation)
			// 长流可能在复发窗口结束后才返回。清除加倍条件时仍要保留恢复代次。
			s.expires = now.Add(max(lineProbation, t.timeout))
			event = "recovered"
			if t.trial {
				event = "trial_success"
			}
		} else if s.failures > 0 {
			s.failures = 0
			if s.generation == 0 {
				delete(h.states, key)
			}
		}
		return
	}
	if s == nil {
		s = h.add(key, now)
		if s == nil {
			return
		}
	}
	if s.until.IsZero() && !now.Before(s.window) {
		s.delay, s.failures = 0, 0
	}
	if s.delay == 0 {
		if s.failures == 0 {
			s.window = now.Add(lineFailureWindow)
			if s.expires.Before(s.window) {
				s.expires = s.window
			}
		}
		s.failures++
		if !t.limited && s.failures < lineFailureLimit {
			return
		}
		s.delay = lineCooldown
		if t.limited {
			event = "limited"
		} else {
			event = "open"
		}
	} else {
		// 指定挂牌或没有备选时仍可能收到失败，不因冷却中的重复失败无限续时。
		if !t.trial && now.Before(s.until) {
			return
		}
		s.delay = min(s.delay*2, lineMaxCooldown)
		switch {
		case t.trial:
			event = "trial_failed"
		case s.until.IsZero():
			event = "relapse"
		default:
			event = "reopen"
		}
	}
	h.advance(s)
	s.failures = 0
	s.until = now.Add(s.delay)
	s.expires = now.Add(max(s.delay+lineIdleExpiry, t.timeout))
	s.probing = false
	return
}
