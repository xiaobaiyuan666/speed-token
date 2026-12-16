package gateway

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/redisx"
)

// 读当前计划涉及的键。Redis 的统一时钟消除实例间时差。只读不续期，预检不占试回名额。
// 没有异常的正常请求只多一次批量读取。所有键使用同一个 hash tag。
var readLinesScript = redis.NewScript(`
local rows=redis.call("mget",unpack(KEYS))
local now=redis.call("time")
table.insert(rows,now[1]*1000000+now[2])
return rows`)

// 对比完整旧值，不能用晚到的结果覆盖其他实例的决定。每条状态独立过期，
// 有序集合只用于限制总量，正常请求不增加键。返回冲突值可直接重算，免去一次往返。
var writeLineScript = redis.NewScript(`
local old=redis.call("get",KEYS[1]) or ""
if old~=ARGV[1] then return old end
if ARGV[2]=="" then
 redis.call("del",KEYS[1])
 redis.call("zrem",KEYS[2],KEYS[1])
` + lineOutcomeLua + `
 return "+"
end
local now=redis.call("time")
local ms=now[1]*1000+math.floor(now[2]/1000)
local ttl=tonumber(ARGV[3])
redis.call("zremrangebyscore",KEYS[2],"-inf",ms)
if old=="" and redis.call("zcard",KEYS[2])>=tonumber(ARGV[4]) then return "-" end
redis.call("zadd",KEYS[2],ms+ttl,KEYS[1])
if redis.call("pttl",KEYS[2])<ttl then redis.call("pexpire",KEYS[2],ttl) end
redis.call("set",KEYS[1],ARGV[2],"PX",ttl)
` + lineOutcomeLua + `
return "+"`)

func (k lineKey) redisKey() string {
	return redisx.Key("gw", "{lines-v1}", strconv.FormatInt(k.id, 10), strconv.Itoa(int(k.callType)), strconv.FormatBool(k.stream))
}

// Redis 连接池本身可能有重试，限制等待时间和仍在等待响应的协程数。
// 短暂故障后在本机继续观测，恢复后重新读取共享状态，不把分区期间的旧结果补写到集群。
type lineRedisGate struct {
	once     sync.Once
	slots    chan struct{}
	retryAt  atomic.Int64
	sequence atomic.Uint64
}

func (g *Gateway) lineScript(script *redis.Script, keys []string, args ...any) any {
	gate := &g.lineIO
	if time.Now().UnixNano() < gate.retryAt.Load() {
		return nil
	}
	gate.once.Do(func() { gate.slots = make(chan struct{}, 64) })
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	select {
	case gate.slots <- struct{}{}:
	case <-ctx.Done():
		lineEvents.Inc("local")
		return nil
	}
	done := make(chan any, 1)
	go func() {
		defer func() { <-gate.slots }()
		result, err := script.Run(ctx, g.rdb, keys, args...).Result()
		if err != nil {
			result = nil
		}
		done <- result
	}()
	select {
	case r := <-done:
		if r != nil {
			return r
		}
	case <-ctx.Done():
	}
	gate.retryAt.Store(time.Now().Add(time.Second).UnixNano())
	lineEvents.Inc("local")
	return nil
}

// 仅序列化内部状态，索引是挂牌、接口和流式模式。不保存请求、凭据或买家信息。
type storedLine struct {
	Failures               int
	Delay                  time.Duration
	Until, Window, Expires time.Time
	Generation             uint64
	Probing                bool
}

func encodeLine(s *lineState) string {
	if s == nil {
		return ""
	}
	b, _ := json.Marshal(storedLine{s.failures, s.delay, s.until, s.window, s.expires, s.generation, s.probing})
	return string(b)
}
func decodeLine(raw string) *lineState {
	var r storedLine
	if raw == "" || json.Unmarshal([]byte(raw), &r) != nil {
		return nil
	}
	return &lineState{failures: r.Failures, delay: r.Delay, until: r.Until, window: r.Window, expires: r.Expires, generation: r.Generation, probing: r.Probing}
}

// 每次选择独立持有，发送给引擎组时要等实际命中的挂牌返回才知道使用哪一个代次。
type lineSnapshot struct {
	health   lineHealth
	at       time.Time
	offset   time.Duration
	sequence uint64
}

func (g *Gateway) readLines(p *plan, key lineKey) *lineSnapshot {
	if g.rdb == nil {
		return nil
	}
	ls := p.cands
	if p.pinned != nil {
		ls = []*Listing{p.pinned}
	}
	if len(ls) == 0 || len(ls) > lineStateLimit {
		return nil
	}
	keys := make([]string, len(ls))
	for i, l := range ls {
		key.id = l.ID
		keys[i] = key.redisKey()
	}
	seq := g.lineIO.sequence.Add(1)
	vals, ok := g.lineScript(readLinesScript, keys).([]any)
	if !ok || len(vals) != len(ls)+1 {
		return nil
	}
	stamp, ok := vals[len(ls)].(int64)
	if !ok {
		return nil
	}
	at := g.now()
	view := &lineSnapshot{at: at, sequence: seq}
	if g.clock.Load() == nil {
		view.at = time.UnixMicro(stamp).UTC()
		view.offset = view.at.Sub(at)
	}
	for i, l := range ls {
		raw, _ := vals[i].(string)
		s := decodeLine(raw)
		if s == nil || !view.at.Before(s.expires) {
			continue
		}
		if view.health.states == nil {
			view.health.states = make(map[lineKey]*lineState)
		}
		key.id = l.ID
		view.health.states[key] = s
	}
	// 容量已满或短暂不可用时，本机可能单独记录了其他线路的故障。
	// 共享记录优先；从本机补入的状态只在本机竞争试回，不参与 Redis 比较写入。
	h := &g.lines
	h.mu.Lock()
	if len(h.states) > 0 {
		for _, l := range ls {
			key.id = l.ID
			if view.health.states[key] != nil {
				continue
			}
			if s := h.get(key, at); s != nil && s.localOnly && (!s.until.IsZero() || at.Before(s.window)) {
				if view.health.states == nil {
					view.health.states = make(map[lineKey]*lineState)
				}
				copy := s.shifted(view.offset)
				view.health.states[key] = &copy
			}
		}
	}
	h.mu.Unlock()
	// 对共享状态的更新以随机代次区分，避免多个进程各自从 1 开始计数。
	view.health.generation = rand.Uint64()
	return view
}

// swap 仅在比较成功时确认本次变更。超时不能推断自己已经持有试回租约。
func (g *Gateway) swapLine(key lineKey, old string, next *lineState, now time.Time, events ...string) (bool, string) {
	var event string
	if len(events) > 0 {
		event = events[0]
	}
	var ttl int64
	if next != nil {
		ttl = max(int64(1), next.expires.Sub(now).Milliseconds())
	}
	keys := []string{key.redisKey(), redisx.Key("gw", "{lines-v1}", "index"),
		redisx.Key("gw", "{lines-v1}", "outcome", strconv.FormatInt(now.Unix()/60, 10))}
	result, ok := g.lineScript(writeLineScript, keys, old, encodeLine(next), ttl, lineStateLimit, event).(string)
	if !ok {
		return false, "-"
	}
	switch result {
	case "+":
		return true, ""
	case "-":
		lineEvents.Inc("full")
	}
	return false, result
}

func (v *lineSnapshot) selectLine(g *Gateway, p *plan, key lineKey, preview *routeSummary) target {
	h := &v.health
	before := p.cands
	trial := h.filter(p, key, v.at, preview, true)
	if preview != nil {
		return target{}
	}
	for k, s := range h.states {
		if !s.localOnly {
			v.remember(g, k, s, false)
		}
	}
	for collisions := 0; ; collisions++ {
		t := p.nextTarget(0)
		t.shared = v
		if trial && t.listing == nil {
			// 唯一到期线路的试回被其他实例取得。回到本次通过实时复核的剩余冷却候选。
			p.cands = keepL(before, func(l *Listing) bool {
				key.id = l.ID
				s := h.states[key]
				if s != nil && !s.probing && v.at.Before(s.until) {
					delete(p.tried, l.ID)
					return true
				}
				return false
			})
			t = p.nextTarget(0)
			t.shared = v
			return t
		}
		if !trial || t.listing == nil {
			return t
		}
		key.id = t.listing.ID
		s := h.get(key, v.at)
		if s == nil || s.until.IsZero() {
			return t
		}
		if s.localOnly {
			// 同进程的另一个请求可能已取得试回名额，必须在锁内重新核对代次。
			local := &g.lines
			local.mu.Lock()
			now := g.now()
			curr := local.get(key, now)
			if curr != nil && curr.localOnly && curr.generation == s.generation && !curr.until.IsZero() && !now.Before(curr.until) {
				g.claimLocal(curr, now)
				t.trial, t.generation, t.shared = true, curr.generation, nil
			}
			local.mu.Unlock()
		} else {
			proposed := *s
			h.claim(&proposed, v.at, g.tMax)
			if ok, _ := g.swapLine(key, encodeLine(s), &proposed, v.at, "trial"); ok {
				*s = proposed
				v.sequence = g.lineIO.sequence.Add(1)
				v.remember(g, key, s, false)
				t.trial = true
			}
		}
		if t.trial {
			lineEvents.Inc("trial")
			return t
		}
		// 正常供给优先。限制同一个请求因竞争失去试回权后的额外等待。
		if collisions >= 1 || g.lineIO.retryAt.Load() > time.Now().UnixNano() {
			for _, l := range p.cands {
				key.id = l.ID
				if held := h.states[key]; held != nil && !held.until.IsZero() {
					p.tried[l.ID] = true
				}
			}
		}
	}
}

func (v *lineSnapshot) commit(g *Gateway, r lineResult) {
	if s := v.health.states[r.key]; s != nil && s.localOnly {
		r.generation = s.generation
		g.observeLocal(r)
		return
	}
	r.now = r.now.Add(v.offset)
	// 各实例的请求超时上限可能不同。短请求网关恢复后也保留默认长流的回写保护。
	r.timeout = max(r.timeout, lineIdleExpiry)
	h, key := &v.health, r.key
	before := h.states[key]
	if before == nil && r.success && !r.release {
		return
	}
	if before != nil {
		r.generation = before.generation
	}
	// 三次并发失败首次读取时可能均为空。代次未变时合并结果，已完成状态切换则忽略迟到回执。
	old := encodeLine(before)
	for range lineFailureLimit {
		event := h.observe(r)
		next := h.states[key]
		if old == encodeLine(next) {
			return
		}
		ok, conflict := g.swapLine(key, old, next, r.now, event)
		if ok {
			v.sequence = g.lineIO.sequence.Add(1)
			v.remember(g, key, next, false)
			recordLineEvent(event)
			return
		}
		if conflict == "-" {
			v.remember(g, key, next, true)
			return
		}
		// 逻辑有效期可能先于键的物理过期。保留实际原值作 CAS 比较，
		// 已在本请求发出前过期的状态则不参与新一轮的故障判定。
		old = conflict
		before = decodeLine(conflict)
		if before == nil || !v.at.Before(before.expires) {
			if r.generation != 0 {
				return
			}
			delete(h.states, key)
		} else {
			if before.generation != r.generation {
				return
			}
			h.states[key] = before
		}
	}
}

// 只转换截止时间，保持零值语义。
func (s lineState) shifted(by time.Duration) lineState {
	if !s.until.IsZero() {
		s.until = s.until.Add(by)
	}
	if !s.window.IsZero() {
		s.window = s.window.Add(by)
	}
	s.expires = s.expires.Add(by)
	return s
}

// 共享缓存短时不可读时沿用本机最近判断，恢复成功后仍保留 2 分钟的复发观察。
func (v *lineSnapshot) remember(g *Gateway, k lineKey, s *lineState, localOnly bool) {
	h := &g.lines
	h.mu.Lock()
	defer h.mu.Unlock()
	now := g.now()
	dst := h.get(k, now)
	if dst != nil && dst.observed > v.sequence {
		return
	}
	if s == nil {
		delete(h.states, k)
		return
	}
	if dst == nil {
		if localOnly {
			h.reserveLocal()
		}
		dst = h.add(k, now)
		if dst == nil {
			return
		}
	}
	*dst = s.shifted(-v.offset)
	dst.localOnly, dst.observed = localOnly, v.sequence
	if !localOnly && !s.probing {
		h.noMirrors = false
	}
	h.advance(dst)
}
