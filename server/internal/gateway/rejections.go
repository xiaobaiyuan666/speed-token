package gateway

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/retention"
)

// 拒绝日志：鉴权阶段被拒、但已认出 Key 的请求写 gateway_rejections，买家按请求 ID 能查到原因。
// 鉴权之后的拒绝走 reject() → 用量记录（未计费·拦截），不在这里。
//
// 不拖慢转发：只在被拒的路径上调用；记账在进程内（一把锁、一个 map），写库放到后台协程，
// 后台写满（rejWriteSlots 个在途）时直接丢弃，不排队、不阻塞响应。
// 聚合限流：同一把 Key + 错误码 + 分钟，逐条写前 rejPerMinute 条，之后只计数，分钟过去后一次性累加到最后一条的 repeat_count。

const (
	rejPerMinute  = 3
	rejWriteSlots = 32
	rejFlushEvery = 5 * time.Second
	// RejectionKeepDays 是拒绝日志的保留天数：日志里有客户端 IP、请求 ID，属于元数据日志，
	// 不早于 190 天清理（原 7 天；网络安全法修正后第 23 条：网络日志留存不少于六个月）。
	RejectionKeepDays = retention.MetadataLogMinDays
)

type rejWindow struct {
	written int   // 本分钟已逐条写的条数
	lastID  int64 // 最后一条逐条写的行 id（累加 repeat_count 用）
	extra   int   // 超出部分的次数（还没累加进库）
	minute  int64
}

type rejectionLog struct {
	db  *pgxpool.Pool
	now func() time.Time

	mu      sync.Mutex
	windows map[string]*rejWindow
	slots   chan struct{}
	once    sync.Once
}

func newRejectionLog(db *pgxpool.Pool, now func() time.Time) *rejectionLog {
	return &rejectionLog{db: db, now: now, windows: map[string]*rejWindow{}, slots: make(chan struct{}, rejWriteSlots)}
}

type rejectionRow struct {
	RequestID string
	UserID    int64
	KeyID     int64
	CallType  int16
	Status    int
	Code      string
	Message   string
	ClientIP  string
}

// note 记一次被拒。不等库，立即返回。
func (l *rejectionLog) note(r rejectionRow) {
	if l == nil || l.db == nil || r.KeyID == 0 {
		return
	}
	l.once.Do(func() { go l.flushLoop() })
	now := l.now()
	minute := now.Unix() / 60
	k := strconv.FormatInt(r.KeyID, 36) + "|" + r.Code
	l.mu.Lock()
	w := l.windows[k]
	if w == nil || w.minute != minute {
		if w != nil && w.extra > 0 {
			l.addRepeat(w.lastID, w.extra)
		}
		w = &rejWindow{minute: minute}
		l.windows[k] = w
	}
	if w.written >= rejPerMinute {
		w.extra++
		l.mu.Unlock()
		return
	}
	id := ids.New()
	w.written++
	w.lastID = id
	l.mu.Unlock()
	select {
	case l.slots <- struct{}{}:
	default:
		return // 后台写满：丢弃，不阻塞
	}
	go func() {
		defer func() { <-l.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var ip any
		if r.ClientIP != "" {
			ip = r.ClientIP
		}
		_, _ = l.db.Exec(ctx, `INSERT INTO gateway_rejections (id, request_id, user_id, api_key_id, call_type, status_code, error_code, message, client_ip, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::inet, $10)`, id, r.RequestID, r.UserID, r.KeyID, r.CallType, r.Status, r.Code, r.Message, ip, now)
	}()
}

// addRepeat 把超出部分累加到最后一条（调用方持有 mu）。写库在后台。
func (l *rejectionLog) addRepeat(id int64, n int) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// 逐条写的那条可能还没落库：稍等一下再累加，最多重试 3 次
		for i := 0; i < 3; i++ {
			tag, err := l.db.Exec(ctx, `UPDATE gateway_rejections SET repeat_count = repeat_count + $2 WHERE id = $1`, id, n)
			if err == nil && tag.RowsAffected() > 0 {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
}

// flushLoop 每 5 秒把已经过去的分钟里没累加的次数写进库，并清掉旧窗口（没有后续请求时也不丢计数）。
func (l *rejectionLog) flushLoop() {
	t := time.NewTicker(rejFlushEvery)
	defer t.Stop()
	for range t.C {
		l.flushStale()
	}
}

func (l *rejectionLog) flushStale() {
	minute := l.now().Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, w := range l.windows {
		if w.minute >= minute {
			continue
		}
		if w.extra > 0 {
			l.addRepeat(w.lastID, w.extra)
		}
		delete(l.windows, k)
	}
}

// CleanupRejections 删除超过保留期（190 天）的拒绝日志。
func CleanupRejections(ctx context.Context, db *pgxpool.Pool, now time.Time) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM gateway_rejections WHERE created_at < $1`, retention.MetadataLogCutoff(now, RejectionKeepDays))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
