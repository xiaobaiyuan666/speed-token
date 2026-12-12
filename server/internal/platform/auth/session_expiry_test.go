package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func newTestSession(t *testing.T, m *Manager, realm Realm, uid int64) ([]*http.Cookie, *Session) {
	t.Helper()
	rec := httptest.NewRecorder()
	ctx := httpx.WithMeta(context.Background(), &httpx.Meta{ClientIP: "127.0.0.1"})
	s, err := m.Create(ctx, rec, realm, uid, 0)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Result().Cookies(), s
}

func loadWith(m *Manager, cookies []*http.Cookie) (*Session, error) {
	r := httptest.NewRequest("GET", "/x", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return m.Load(context.Background(), r, m.User)
}

// 不勾选「记住」的 24 小时会话：续期不能被默认 realm（720h/168h）延长，过了 24 小时必须失效。
func TestSessionKeepsOwnExpiry(t *testing.T) {
	rdb := testRedis(t)
	ur, sr := DefaultRealms(720*time.Hour, 168*time.Hour, time.Hour, time.Hour)
	m := NewManager(rdb, ur, sr, false)
	base := time.Now()
	var off atomic.Int64
	m.now = func() time.Time { return base.Add(time.Duration(off.Load())) }
	uid := ids.New()
	t.Cleanup(func() { _ = m.DestroyAll(context.Background(), ur, uid) })

	short := ur
	short.TTL = 24 * time.Hour
	cookies, s := newTestSession(t, m, short, uid)
	if want := s.CreatedAt.Add(24 * time.Hour); !s.ExpiresAt.Equal(want) {
		t.Fatalf("expires %v want %v", s.ExpiresAt, want)
	}
	// 2 小时后访问触发续期：Redis 里的过期不能超过会话自己的绝对时长
	off.Store(int64(2 * time.Hour))
	got, err := loadWith(m, cookies)
	if err != nil || got == nil {
		t.Fatalf("load %v %v", got, err)
	}
	if !got.ExpiresAt.Equal(s.ExpiresAt) {
		t.Fatalf("expires changed %v", got.ExpiresAt)
	}
	pttl, _ := rdb.PTTL(context.Background(), sessKey(ur.Name, got.hash)).Result()
	if pttl <= 0 || pttl > 22*time.Hour+time.Minute {
		t.Fatalf("session pttl %v, want ≤ 22h", pttl)
	}
	// 24 小时后失效
	off.Store(int64(24*time.Hour + time.Second))
	if got, _ := loadWith(m, cookies); got != nil {
		t.Fatal("session alive past its own expiry")
	}
}

// 一个短会话不能把整个账号的索引集合过期缩短，否则长会话在 DestroyAll 时漏掉。
func TestIndexNotShortenedByShortSession(t *testing.T) {
	rdb := testRedis(t)
	ur, sr := DefaultRealms(720*time.Hour, 168*time.Hour, time.Hour, time.Hour)
	m := NewManager(rdb, ur, sr, false)
	uid := ids.New()
	t.Cleanup(func() { _ = m.DestroyAll(context.Background(), ur, uid) })

	long := ur
	long.TTL = 7 * 24 * time.Hour
	longCookies, _ := newTestSession(t, m, long, uid)
	short := ur
	short.TTL = 24 * time.Hour
	newTestSession(t, m, short, uid)

	pttl, _ := rdb.PTTL(context.Background(), idxKey(ur.Name, uid)).Result()
	if pttl < 719*time.Hour {
		t.Fatalf("index pttl %v shortened", pttl)
	}
	if err := m.DestroyAll(context.Background(), ur, uid); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadWith(m, longCookies); got != nil {
		t.Fatal("long session survived DestroyAll")
	}
}

// 旧格式会话（没有 expires_at）按 CreatedAt + realm.TTL 处理。
func TestLegacySessionExpiry(t *testing.T) {
	rdb := testRedis(t)
	ur, sr := DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	m := NewManager(rdb, ur, sr, false)
	uid := ids.New()
	t.Cleanup(func() { _ = m.DestroyAll(context.Background(), ur, uid) })
	cookies, s := newTestSession(t, m, ur, uid)
	legacy := `{"realm":"user","sub":` + itoa(uid) + `,"csrf":"` + s.CSRF + `","created_at":"` +
		s.CreatedAt.Format(time.RFC3339Nano) + `","last_seen":"` + s.LastSeen.Format(time.RFC3339Nano) + `"}`
	rdb.Set(context.Background(), sessKey(ur.Name, s.hash), legacy, time.Hour)
	got, err := loadWith(m, cookies)
	if err != nil || got == nil || !got.ExpiresAt.Equal(s.CreatedAt.Add(time.Hour)) {
		t.Fatalf("legacy %+v %v", got, err)
	}
	m.now = func() time.Time { return s.CreatedAt.Add(time.Hour + time.Second) }
	if got, _ := loadWith(m, cookies); got != nil {
		t.Fatal("legacy session alive past ttl")
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// 账号状态核对：不可用时 RequireUser 拒绝并注销全部会话；OptionalUser 按未登录处理；正常结果有缓存。
func TestUserGuard(t *testing.T) {
	rdb := testRedis(t)
	ur, sr := DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	m := NewManager(rdb, ur, sr, false)
	uid := ids.New()
	t.Cleanup(func() { _ = m.DestroyAll(context.Background(), ur, uid) })
	var active atomic.Bool
	var calls atomic.Int32
	active.Store(true)
	m.SetUserGuard(func(ctx context.Context, id int64) (bool, error) {
		calls.Add(1)
		return id == uid && active.Load(), nil
	}, time.Minute)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, in := UserID(r.Context()); !in {
			w.WriteHeader(299)
			return
		}
		w.WriteHeader(204)
	})
	h := m.RequireUser(ok)
	cookies, s := newTestSession(t, m, ur, uid)
	other, _ := newTestSession(t, m, ur, uid)

	for range 3 {
		if rec := serve(h, "POST", cookies, s.CSRF); rec.Code != 204 {
			t.Fatalf("active %d", rec.Code)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("guard calls %d, want cached", n)
	}
	// 禁用（缓存到期或本进程 ForgetUser 后生效）
	active.Store(false)
	m.ForgetUser(uid)
	if rec := serve(h, "GET", cookies, ""); rec.Code != 401 {
		t.Fatalf("disabled %d", rec.Code)
	}
	if rec := serve(m.OptionalUser(ok), "GET", other, ""); rec.Code != 299 {
		t.Fatalf("optional disabled %d", rec.Code)
	}
	// 全部会话已被注销：即便恢复，旧会话也不能再用
	active.Store(true)
	if rec := serve(h, "GET", other, ""); rec.Code != 401 {
		t.Fatalf("other session not revoked %d", rec.Code)
	}
	// 核对出错时拒绝（fail closed）
	m.SetUserGuard(func(ctx context.Context, id int64) (bool, error) { return false, context.DeadlineExceeded }, 0)
	c2, _ := newTestSession(t, m, ur, uid)
	if rec := serve(h, "GET", c2, ""); rec.Code == 204 {
		t.Fatalf("guard error passed %d", rec.Code)
	}
}
