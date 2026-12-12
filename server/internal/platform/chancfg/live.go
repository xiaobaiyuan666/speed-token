package chancfg

import (
	"context"
	"log/slog"
	"sync"
)

// Live 按后台配置构造并缓存某个渠道的客户端：配置指纹变了（保存过、密钥换过）就重建，没变就复用，
// 所以改完配置不用重启。渠道没打开、配置不全或构造失败时 Get 返回 ok=false（调用方回落到环境变量的客户端或「未接入」）。
type Live[T any] struct {
	st    *Store
	code  string
	build func(Config) (T, error)
	log   *slog.Logger

	mu  sync.Mutex
	fp  string
	val T
	ok  bool
	err error
}

// NewLive 创建 Live。st 为 nil 时 Get 一律 ok=false。
func NewLive[T any](st *Store, code string, build func(Config) (T, error), log *slog.Logger) *Live[T] {
	if log == nil {
		log = slog.Default()
	}
	return &Live[T]{st: st, code: code, build: build, log: log}
}

// Status 是渠道在本进程的状态（管理端展示）。
type Status struct {
	Enabled bool   `json:"enabled"` // 后台打开了
	Ready   bool   `json:"ready"`   // 已按后台配置构造好客户端
	Error   string `json:"error"`   // 打开了却用不了的原因（不含密钥）
}

// Get 返回当前客户端。
func (l *Live[T]) Get(ctx context.Context) (T, bool) {
	v, ok, _ := l.get(ctx)
	return v, ok
}

// Status 返回当前状态。
func (l *Live[T]) Status(ctx context.Context) Status {
	_, ok, st := l.get(ctx)
	st.Ready = ok
	return st
}

func (l *Live[T]) get(ctx context.Context) (T, bool, Status) {
	var zero T
	if l == nil || l.st == nil {
		return zero, false, Status{}
	}
	c, err := l.st.Load(ctx, l.code)
	if err != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		// 读库失败：沿用上次构造好的（短暂的数据库抖动不该让支付回调验签失败）
		return l.val, l.ok, Status{Enabled: l.ok, Error: "读配置失败"}
	}
	if !c.Enabled {
		return zero, false, Status{}
	}
	if len(c.Problems) > 0 {
		return zero, false, Status{Enabled: true, Error: c.Problems[0]}
	}
	fp := c.Fingerprint()
	l.mu.Lock()
	defer l.mu.Unlock()
	if fp != l.fp {
		v, err := l.build(c)
		l.fp, l.err = fp, err
		if err != nil {
			l.val, l.ok = zero, false
			l.log.Error("后台配置的渠道构造失败，改用环境变量配置或视为未接入", "channel", l.code, "err", err)
		} else {
			l.val, l.ok = v, true
			l.log.Info("已按后台配置（重新）构造渠道客户端", "channel", l.code)
		}
	}
	st := Status{Enabled: true}
	if l.err != nil {
		st.Error = l.err.Error()
	}
	return l.val, l.ok, st
}
