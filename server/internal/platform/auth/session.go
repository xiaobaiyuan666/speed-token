// Package auth 是登录会话的公共件：cookie 会话（存 Redis）、CSRF 双提交令牌、用户与后台两套中间件、
// 手机验证码、argon2id 密码、TOTP。登录、注册、两步验证的接口本身属于 account（用户）和 admin（后台）模块。
//
// 会话：
//   - 浏览器拿到一个 HttpOnly cookie（会话令牌，Redis 里只存它的 SHA-256）和一个可被 JS 读取的 CSRF cookie。
//   - 写请求（POST/PUT/PATCH/DELETE）必须带 X-CSRF-Token 头，值等于 CSRF cookie，且等于会话里记录的令牌。
//   - 用户会话与后台会话互相独立：cookie 名不同、Redis 前缀不同、超时不同。后台会话只在两步验证通过后创建。
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// Realm 描述一套会话。
type Realm struct {
	Name       string // user | staff
	Cookie     string
	CSRFCookie string
	TTL        time.Duration // 绝对时长
	Idle       time.Duration // 空闲超时
}

// CSRFHeader 是写请求必须携带的请求头。
const CSRFHeader = "X-CSRF-Token"

// Session 是存在 Redis 里的会话。
type Session struct {
	Realm     string    `json:"realm"`
	SubjectID int64     `json:"sub"`            // users.id 或 staff.id
	Role      int16     `json:"role,omitempty"` // 仅后台会话：enum.Role*
	CSRF      string    `json:"csrf"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"` // 会话自己的绝对过期时间（登录时按「是否记住」定下，续期不改它）
	LastSeen  time.Time `json:"last_seen"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"ua"`
	// MustChangePassword 仅后台会话：登录时账号仍是系统签发的初始密码（staff.must_change_password）。
	// 这种会话只能看 /auth/me、改密码、退出，其余后台接口一律 403 password_change_required；
	// 改密成功后换新会话（不带此标记）。
	MustChangePassword bool `json:"mcp,omitempty"`
	// DeviceUntil 为当前用户首次使用该设备后 24 小时的截止时间。刷新会话时保持不变。
	DeviceUntil *time.Time `json:"device_until,omitempty"`

	hash string // Redis 键里的令牌哈希
}

// Manager 管理两套会话。
type Manager struct {
	rdb    *redis.Client
	User   Realm
	Staff  Realm
	secure bool
	now    func() time.Time

	userGuard atomic.Pointer[userGuard]
	guardMu   sync.Mutex
	guardOK   map[int64]time.Time // 最近核对为正常的用户 → 缓存到期时间
}

// UserCheck 核对用户账号当前是否可用（例如 users.status = 正常）。返回 false 表示应拒绝并注销其会话。
type UserCheck func(ctx context.Context, userID int64) (active bool, err error)

type userGuard struct {
	check UserCheck
	cache time.Duration
}

// SetUserGuard 安装用户会话的账号状态核对（account 模块注册时安装）。RequireUser、OptionalUser 每次请求都会核对，
// 结果为「正常」时在本进程缓存 cache 时长；核对为不可用时注销该用户全部会话并按未登录处理。
func (m *Manager) SetUserGuard(check UserCheck, cache time.Duration) {
	if check == nil {
		m.userGuard.Store(nil)
		return
	}
	m.userGuard.Store(&userGuard{check: check, cache: cache})
}

// ForgetUser 清掉某个用户的状态缓存（本进程内禁用账号后调用，让下一次请求立即重新核对）。
func (m *Manager) ForgetUser(userID int64) {
	m.guardMu.Lock()
	delete(m.guardOK, userID)
	m.guardMu.Unlock()
}

// errUserInactive 表示会话对应的账号已不可用。
var errUserInactive = errors.New("auth: user inactive")

// checkUser 按安装的核对函数检查用户状态；未安装时放行。
func (m *Manager) checkUser(ctx context.Context, uid int64) error {
	g := m.userGuard.Load()
	if g == nil {
		return nil
	}
	now := m.now()
	m.guardMu.Lock()
	exp, ok := m.guardOK[uid]
	m.guardMu.Unlock()
	if ok && now.Before(exp) {
		return nil
	}
	active, err := g.check(ctx, uid)
	if err != nil {
		return err
	}
	if !active {
		m.ForgetUser(uid)
		_ = m.DestroyAll(ctx, m.User, uid)
		return errUserInactive
	}
	if g.cache > 0 {
		m.guardMu.Lock()
		if m.guardOK == nil {
			m.guardOK = make(map[int64]time.Time)
		}
		if len(m.guardOK) > 100000 { // 防止无限增长：简单清空
			clear(m.guardOK)
		}
		m.guardOK[uid] = now.Add(g.cache)
		m.guardMu.Unlock()
	}
	return nil
}

// NewManager 创建会话管理器。secure 控制 cookie 的 Secure 属性（生产为 true）。
func NewManager(rdb *redis.Client, user, staff Realm, secure bool) *Manager {
	return &Manager{rdb: rdb, User: user, Staff: staff, secure: secure, now: time.Now}
}

// DefaultRealms 返回默认的两套会话配置。
func DefaultRealms(userTTL, userIdle, staffTTL, staffIdle time.Duration) (Realm, Realm) {
	return Realm{Name: "user", Cookie: "st_sid", CSRFCookie: "st_csrf", TTL: userTTL, Idle: userIdle},
		Realm{Name: "staff", Cookie: "st_admin_sid", CSRFCookie: "st_admin_csrf", TTL: staffTTL, Idle: staffIdle}
}

func tokenHash(tok string) string {
	s := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(s[:])
}

func sessKey(realm, hash string) string     { return redisx.Key("auth", realm, "sess", hash) }
func idxKey(realm string, sub int64) string { return redisx.Key("auth", realm, "idx", ids.Encode(sub)) }

// Create 新建会话并写 cookie。登录成功后调用；调用前应先 Destroy 旧会话（防会话固定）。
func (m *Manager) Create(ctx context.Context, w http.ResponseWriter, realm Realm, subjectID int64, role int16) (*Session, error) {
	return m.CreateWith(ctx, w, realm, subjectID, role, false)
}

// CreateWith 同 Create；mustChangePassword 为真时建「只能改密」的后台会话。
func (m *Manager) CreateWith(ctx context.Context, w http.ResponseWriter, realm Realm, subjectID int64, role int16, mustChangePassword bool) (*Session, error) {
	return m.create(ctx, w, realm, subjectID, role, mustChangePassword, nil)
}

// CreateForDevice 与登录会话一起保存设备验证窗口。
func (m *Manager) CreateForDevice(ctx context.Context, w http.ResponseWriter, realm Realm, uid int64, until time.Time) (*Session, error) {
	return m.create(ctx, w, realm, uid, 0, false, &until)
}

func (m *Manager) create(ctx context.Context, w http.ResponseWriter, realm Realm, subjectID int64, role int16, mustChangePassword bool, until *time.Time) (*Session, error) {
	tok := ids.RandomToken(32)
	now := m.now().UTC()
	meta := httpx.MetaFrom(ctx)
	s := &Session{
		Realm: realm.Name, SubjectID: subjectID, Role: role, CSRF: ids.RandomToken(24),
		CreatedAt: now, ExpiresAt: now.Add(realm.TTL), LastSeen: now, IP: meta.ClientIP, UserAgent: meta.UserAgent,
		DeviceUntil: until, MustChangePassword: mustChangePassword, hash: tokenHash(tok),
	}
	if err := m.save(ctx, realm, s); err != nil {
		return nil, err
	}
	m.setCookies(w, realm, tok, s.CSRF, s.ExpiresAt)
	return s, nil
}

func (m *Manager) save(ctx context.Context, realm Realm, s *Session) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	ttl := min(realm.Idle, s.ExpiresAt.Sub(m.now()))
	if ttl <= 0 {
		return errors.New("auth: 会话已过期")
	}
	// 索引集合的过期必须不短于该主体任何一个会话的剩余寿命，否则 DestroyAll 找不到会话：
	// 固定按这套会话的最大绝对时长设置（每次保存都从现在起算，总是 ≥ 任一会话剩余寿命）。
	idxTTL := max(realm.TTL, m.maxTTL(realm.Name))
	pipe := m.rdb.TxPipeline()
	pipe.Set(ctx, sessKey(realm.Name, s.hash), b, ttl)
	pipe.SAdd(ctx, idxKey(realm.Name, s.SubjectID), s.hash)
	pipe.Expire(ctx, idxKey(realm.Name, s.SubjectID), idxTTL)
	_, err = pipe.Exec(ctx)
	return err
}

// maxTTL 返回某套会话配置的默认（最大）绝对时长。
func (m *Manager) maxTTL(name string) time.Duration {
	switch name {
	case m.User.Name:
		return m.User.TTL
	case m.Staff.Name:
		return m.Staff.TTL
	}
	return 0
}

func (m *Manager) setCookies(w http.ResponseWriter, realm Realm, tok, csrf string, exp time.Time) {
	http.SetCookie(w, &http.Cookie{Name: realm.Cookie, Value: tok, Path: "/", Expires: exp,
		HttpOnly: true, Secure: m.secure, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: realm.CSRFCookie, Value: csrf, Path: "/", Expires: exp,
		HttpOnly: false, Secure: m.secure, SameSite: http.SameSiteLaxMode})
}

func (m *Manager) clearCookies(w http.ResponseWriter, realm Realm) {
	for _, n := range []string{realm.Cookie, realm.CSRFCookie} {
		http.SetCookie(w, &http.Cookie{Name: n, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: n == realm.Cookie, Secure: m.secure, SameSite: http.SameSiteLaxMode})
	}
}

// Load 读取请求里的会话；没有或已过期返回 nil, nil。会按 1 分钟粒度续期空闲超时。
func (m *Manager) Load(ctx context.Context, r *http.Request, realm Realm) (*Session, error) {
	c, err := r.Cookie(realm.Cookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}
	h := tokenHash(c.Value)
	b, err := m.rdb.Get(ctx, sessKey(realm.Name, h)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, nil
	}
	s.hash = h
	if s.ExpiresAt.IsZero() { // 旧格式会话：按配置的绝对时长补上
		s.ExpiresAt = s.CreatedAt.Add(realm.TTL)
	}
	now := m.now().UTC()
	if !now.Before(s.ExpiresAt) || now.Sub(s.LastSeen) > realm.Idle {
		_ = m.destroyHash(ctx, realm, s.SubjectID, h)
		return nil, nil
	}
	if now.Sub(s.LastSeen) > time.Minute {
		s.LastSeen = now
		_ = m.save(ctx, realm, &s)
	}
	return &s, nil
}

// Destroy 注销当前请求的会话并清 cookie。
func (m *Manager) Destroy(ctx context.Context, w http.ResponseWriter, r *http.Request, realm Realm) error {
	defer m.clearCookies(w, realm)
	s, err := m.Load(ctx, r, realm)
	if err != nil || s == nil {
		return err
	}
	return m.destroyHash(ctx, realm, s.SubjectID, s.hash)
}

func (m *Manager) destroyHash(ctx context.Context, realm Realm, sub int64, h string) error {
	pipe := m.rdb.TxPipeline()
	pipe.Del(ctx, sessKey(realm.Name, h))
	pipe.SRem(ctx, idxKey(realm.Name, sub), h)
	_, err := pipe.Exec(ctx)
	return err
}

// DestroyAll 注销某个主体的全部会话（禁用账号、改密码、重置两步验证时调用）。
func (m *Manager) DestroyAll(ctx context.Context, realm Realm, subjectID int64) error {
	hashes, err := m.rdb.SMembers(ctx, idxKey(realm.Name, subjectID)).Result()
	if err != nil {
		return err
	}
	pipe := m.rdb.TxPipeline()
	for _, h := range hashes {
		pipe.Del(ctx, sessKey(realm.Name, h))
	}
	pipe.Del(ctx, idxKey(realm.Name, subjectID))
	_, err = pipe.Exec(ctx)
	return err
}

// ---- 上下文 ----

type ctxKey int

const (
	userKey ctxKey = iota
	staffKey
)

// UserSession 返回当前登录用户的会话；未登录返回 nil。
func UserSession(ctx context.Context) *Session {
	s, _ := ctx.Value(userKey).(*Session)
	return s
}

// UserID 返回当前登录用户 ID（users.id）；未登录返回 0, false。
func UserID(ctx context.Context) (int64, bool) {
	if s := UserSession(ctx); s != nil {
		return s.SubjectID, true
	}
	return 0, false
}

// StaffSession 返回当前后台账号的会话；未登录返回 nil。
func StaffSession(ctx context.Context) *Session {
	s, _ := ctx.Value(staffKey).(*Session)
	return s
}

// WithUser 把用户会话放进 context（测试用）。
func WithUser(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, userKey, s)
}

// WithStaff 把后台会话放进 context（测试用）。
func WithStaff(ctx context.Context, s *Session) context.Context {
	return context.WithValue(ctx, staffKey, s)
}

// ---- 中间件 ----

func isUnsafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

func checkCSRF(r *http.Request, realm Realm, s *Session) bool {
	hdr := r.Header.Get(CSRFHeader)
	c, err := r.Cookie(realm.CSRFCookie)
	if hdr == "" || err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hdr), []byte(c.Value)) == 1 &&
		subtle.ConstantTimeCompare([]byte(hdr), []byte(s.CSRF)) == 1
}

// RequireUser 要求用户已登录；写请求还要通过 CSRF 校验。
func (m *Manager) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := m.Load(r.Context(), r, m.User)
		if err != nil {
			httpx.WriteError(w, r, httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err))
			return
		}
		if s == nil {
			httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "请先登录"))
			return
		}
		if err := m.checkUser(r.Context(), s.SubjectID); errors.Is(err, errUserInactive) {
			m.clearCookies(w, m.User)
			httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "账号不可用，请重新登录"))
			return
		} else if err != nil {
			httpx.WriteError(w, r, httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err))
			return
		}
		if isUnsafe(r.Method) && !checkCSRF(r, m.User, s) {
			httpx.WriteError(w, r, httpx.E(httpx.CodeCSRFFailed, "CSRF 校验失败，请刷新页面后重试"))
			return
		}
		meta := httpx.MetaFrom(r.Context())
		meta.ActorType, meta.ActorID = "user", s.SubjectID
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), s)))
	})
}

// OptionalUser 读取用户会话（有则放进 context），不要求登录；用于公开接口里「本人挂牌标我的」之类的场景。
func (m *Manager) OptionalUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s, err := m.Load(r.Context(), r, m.User); err == nil && s != nil && m.checkUser(r.Context(), s.SubjectID) == nil {
			r = r.WithContext(WithUser(r.Context(), s))
		}
		next.ServeHTTP(w, r)
	})
}

// RequireStaff 要求后台账号已登录且角色在 roles 内（超管总是放行）；写请求还要通过 CSRF 校验。
// roles 为空表示任意后台角色。
func (m *Manager) RequireStaff(roles ...int16) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s, err := m.Load(r.Context(), r, m.Staff)
			if err != nil {
				httpx.WriteError(w, r, httpx.Wrap(httpx.CodeUnavailable, "会话服务不可用", err))
				return
			}
			if s == nil {
				httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "请先登录管理端"))
				return
			}
			if len(roles) > 0 && s.Role != enum.RoleSuper && !slices.Contains(roles, s.Role) {
				httpx.WriteError(w, r, httpx.E(httpx.CodeForbidden, "当前角色无权访问"))
				return
			}
			if isUnsafe(r.Method) && !checkCSRF(r, m.Staff, s) {
				httpx.WriteError(w, r, httpx.E(httpx.CodeCSRFFailed, "CSRF 校验失败，请刷新页面后重试"))
				return
			}
			// 初始密码会话只放行「看自己、改密码」，服务端强制首次改密（不只靠前端提示）
			if s.MustChangePassword && !PasswordChangeAllowed(r) {
				httpx.WriteError(w, r, httpx.E(httpx.CodePasswordChangeRequired, "当前密码为系统签发的初始密码，请先修改密码"))
				return
			}
			meta := httpx.MetaFrom(r.Context())
			meta.ActorType, meta.ActorID = "staff", s.SubjectID
			next.ServeHTTP(w, r.WithContext(WithStaff(r.Context(), s)))
		})
	}
}

// PasswordChangeAllowed 是初始密码会话可以访问的后台接口：
// GET /api/admin/auth/me、POST /api/admin/auth/password（退出 /api/admin/auth/logout 是公开路由，不经过 RequireStaff）。
func PasswordChangeAllowed(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/admin/auth/me":
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	case "/api/admin/auth/password":
		return r.Method == http.MethodPost
	}
	return false
}

// RequireSecretHeader 校验内部接口的共享密钥头（如 LiteLLM 用量回调的 x-st-callback-secret）。
func RequireSecretHeader(header, secret string) func(http.Handler) http.Handler {
	header = strings.ToLower(header)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get(header)
			if secret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
				httpx.WriteError(w, r, httpx.E(httpx.CodeUnauthorized, "密钥不正确"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
