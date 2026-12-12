// Package clock 提供可替换的时钟，业务代码取当前时间一律经 Clock，测试里用 Fake 固定时间。
package clock

import (
	"sync"
	"time"
)

// Clock 返回当前时间。
type Clock interface {
	Now() time.Time
}

// Real 是系统时钟。
type Real struct{}

// Now 返回 UTC 当前时间。
func (Real) Now() time.Time { return time.Now().UTC() }

// Fake 是可手动推进的测试时钟。
type Fake struct {
	mu sync.Mutex
	t  time.Time
}

// NewFake 以给定时间创建测试时钟。
func NewFake(t time.Time) *Fake { return &Fake{t: t.UTC()} }

// Now 返回当前假时间。
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

// Advance 推进时间。
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

// Set 设置时间。
func (f *Fake) Set(t time.Time) {
	f.mu.Lock()
	f.t = t.UTC()
	f.mu.Unlock()
}

// Shanghai 是业务口径的时区（对账单自然月、每日上限等按北京时间切日）。
var Shanghai = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()
