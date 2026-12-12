package moderation

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

// 开发假实现的特征串（ASCII，经 JSON 与分词都不变）。
const (
	MarkerHit         = "ST-MODERATION-HIT"         // 命中：block / high / 标签 contraband（开发种子也把它放进词库，两层都命中）
	MarkerGuardHit    = "ST-GUARD-HIT"              // 只有护栏（Fake）命中，词库里没有：测试与 e2e 区分两层
	MarkerUnavailable = "ST-MODERATION-UNAVAILABLE" // 服务不可用：ErrUnavailable（测失败策略）
	MarkerSlow        = "ST-MODERATION-SLOW"        // 一直等到 ctx 到期，返回 ErrTimeout（测超时）
	MarkerWatch       = "ST-MODERATION-WATCH"       // 不命中但建议 watch / medium（测「只有 block 算命中」）
)

// FakeLabel 是 Fake 命中时给的标签代码。
const FakeLabel = "contraband"

// Fake 是开发与测试用的审核服务：不发任何请求，按文本里的特征串判定（优先级从上到下）：
//
//	超过 MaxChunkRunes 字      ErrTooLong（调用方没切片）
//	含 ST-MODERATION-UNAVAILABLE  服务不可用（ErrUnavailable）
//	含 ST-MODERATION-SLOW         等到 ctx 到期后返回 ErrTimeout
//	含 ST-MODERATION-HIT          命中：block、high、标签 contraband
//	含 ST-GUARD-HIT               同上（这个串不进开发词库，只有护栏层会命中）
//	含 ST-MODERATION-WATCH        不命中：watch、medium
//	其余                          pass、none
//
// 特征串跨分片时各片都不含完整串，判不命中（与真实服务一样，需要调用方带重叠切段）。
// 用指针（&Fake{} 或 NewFake()）；并发安全，记录调用次数与最近 fakeKeep 个请求（只在进程内存里，不落盘；
// 开发环境 api 长时间运行也不会无限增长）。
type Fake struct {
	mu    sync.Mutex
	calls map[Direction]int
	reqs  []Req
}

const fakeKeep = 256

// NewFake 返回一个新的 Fake。
func NewFake() *Fake { return &Fake{} }

// Name 实现 Checker。
func (*Fake) Name() string { return "fake" }

// Check 实现 Checker。
func (f *Fake) Check(ctx context.Context, req Req) (Verdict, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[Direction]int{}
	}
	f.calls[req.Direction]++
	n := 0
	for _, c := range f.calls {
		n += c
	}
	if len(f.reqs) >= fakeKeep {
		f.reqs = append(f.reqs[:0], f.reqs[1:]...)
	}
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if utf8.RuneCountInString(req.Text) > MaxChunkRunes {
		return Verdict{}, ErrTooLong
	}
	pid := fmt.Sprintf("fake-%d", n)
	switch {
	case strings.Contains(req.Text, MarkerUnavailable):
		return Verdict{}, fmt.Errorf("%w（开发假实现：文本含 %s）", ErrUnavailable, MarkerUnavailable)
	case strings.Contains(req.Text, MarkerSlow):
		<-ctx.Done()
		return Verdict{}, fmt.Errorf("%w（开发假实现）: %w", ErrTimeout, ctx.Err())
	case strings.Contains(req.Text, MarkerHit), strings.Contains(req.Text, MarkerGuardHit):
		return Verdict{Hit: true, Suggestion: SuggestBlock, Level: LevelHigh, Labels: []string{FakeLabel}, ProviderReqID: pid}, nil
	case strings.Contains(req.Text, MarkerWatch):
		return Verdict{Suggestion: SuggestWatch, Level: LevelMedium, Labels: []string{"watch"}, ProviderReqID: pid}, nil
	}
	return Verdict{Suggestion: SuggestPass, Level: LevelNone, Labels: []string{}, ProviderReqID: pid}, nil
}

// Calls 返回累计调用次数（含出错的）。
func (f *Fake) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

// CallsFor 返回某个方向的累计调用次数。
func (f *Fake) CallsFor(d Direction) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[d]
}

// Requests 返回最近收到的请求副本（最多 fakeKeep 个；测试断言 ChatID、AccountHash、分片长度用）。
func (f *Fake) Requests() []Req {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Req(nil), f.reqs...)
}

// Reset 清空计数与记录。
func (f *Fake) Reset() {
	f.mu.Lock()
	f.calls, f.reqs = nil, nil
	f.mu.Unlock()
}
