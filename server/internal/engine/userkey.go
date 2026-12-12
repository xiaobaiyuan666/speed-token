package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 引擎侧用户 Key（README「引擎侧用户 Key」）。
//
// 平台 Key（买家手里的 sk-st-…）只在业务库存哈希，不同步给引擎。每个买家在引擎里有一个 user（usr_…）和一把
// 引擎 Key（也是 sk-st- 前缀，业务层生成），存 engine_user_keys，信封加密、用途标签 crypto.PurposeEngineUserKey。
// 网关验证平台 Key 后，取该买家的引擎 Key 作为 Authorization 调 LiteLLM；模型参数写统一模型名或挂牌 ID。
// 引擎 Key 的 models 留空、不设 max_budget；预算在 user 上（user.budget）。
//
// 生成与注册在 worker 的 user.create 同步任务里（ProvisionBuyer）；api 进程用 UserKeys 读取（可解密这一用途、带缓存）。

// ErrUserKeyNotReady 表示买家的引擎 Key 还没生成或还没在引擎注册（user.create 任务未完成）。网关应返回 503 并告警。
var ErrUserKeyNotReady = errors.New("engine: 买家的引擎 Key 尚未就绪")

// UserKeyAAD 返回引擎用户 Key 密文的 AAD（绑定所属买家）。
func UserKeyAAD(userID int64) string { return "engine_user_key:" + ids.Format(ids.User, userID) }

// EngineKeyHash 返回 LiteLLM 侧对 Key 的哈希（sha256 十六进制），即 /key/generate 的 token、回调的 user_api_key_hash、
// SpendLogs 的 api_key 列。
func EngineKeyHash(key string) string {
	s := sha256.Sum256([]byte(key))
	return hex.EncodeToString(s[:])
}

// KeyExists 查询 Key 是否已在引擎注册（GET /key/info?key=，不存在是 404 not_found_error）。
func (c *Client) KeyExists(ctx context.Context, key string) (bool, error) {
	err := c.do(ctx, http.MethodGet, "/key/info", url.Values{"key": {key}}, nil, nil)
	if err == nil {
		return true, nil
	}
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Type == "not_found_error") {
		return false, nil
	}
	return false, err
}

// ProvisionBuyer 是 user.create 同步任务的主体（只在 worker 调用，需要 master key 与解密权限），幂等、可重放：
//
//  1. EnsureUser：/user/new 带 max_budget 0、auto_create_key false，回读校验。
//  2. engine_user_keys 没有行时生成 sk-st- Key，按用途加密后插入（state=generated）；先落库再注册，避免引擎里出现业务库不知道的 Key。
//  3. 引擎里没有这把 Key 时 /key/generate（不带 models、max_budget），再回读确认；置 state=registered、记 engine_key_hash。
//
// 调用方（account 模块的 user.create 处理函数）在成功后自己更新 users.engine_synced_at。
func ProvisionBuyer(ctx context.Context, c *Client, q db.Querier, dec crypto.Decrypter, userID int64) error {
	if dec == nil {
		return crypto.ErrDecryptNotPermitted
	}
	ext := ids.Format(ids.User, userID)
	if _, err := c.EnsureUser(ctx, ext); err != nil {
		return err
	}

	key, state, err := loadUserKey(ctx, q, dec, userID)
	if errors.Is(err, ErrUserKeyNotReady) {
		fresh := KeyPrefix + ids.RandomToken(30)
		sealed, serr := dec.SealFor(ctx, crypto.PurposeEngineUserKey, []byte(fresh), UserKeyAAD(userID))
		if serr != nil {
			return serr
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO engine_user_keys (user_id, key_cipher, dek_wrapped, kek_version, key_tail, engine_key_hash, state)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (user_id) DO NOTHING`,
			userID, sealed.Ciphertext, sealed.WrappedDEK, sealed.KEKVersion, crypto.Tail(fresh, 4), EngineKeyHash(fresh),
			enum.EngineKeyGenerated); err != nil {
			return fmt.Errorf("engine: 写 engine_user_keys: %w", err)
		}
		// 并发时以库里那把为准
		key, state, err = loadUserKey(ctx, q, dec, userID)
	}
	if err != nil {
		return err
	}

	exists, err := c.KeyExists(ctx, key)
	if err != nil {
		return err
	}
	if !exists {
		gk, err := c.KeyGenerate(ctx, key, ext, map[string]string{"st_user_id": ext, "st_kind": "buyer"})
		if err != nil {
			return err
		}
		if gk.Token != "" && gk.Token != EngineKeyHash(key) {
			return fmt.Errorf("engine: /key/generate 返回的哈希与本地算法不一致（用户 %s）", ext)
		}
		if ok, err := c.KeyExists(ctx, key); err != nil || !ok {
			return fmt.Errorf("engine: 注册后回读不到用户 %s 的 Key: %v", ext, err)
		}
	}
	if state != enum.EngineKeyRegistered || !exists {
		if _, err := q.Exec(ctx, `UPDATE engine_user_keys SET state = $2, registered_at = COALESCE(registered_at, now()), updated_at = now()
			WHERE user_id = $1`, userID, enum.EngineKeyRegistered); err != nil {
			return err
		}
	}
	return nil
}

// loadUserKey 读出并解密。没有行返回 ErrUserKeyNotReady。
func loadUserKey(ctx context.Context, q db.Querier, op crypto.PurposeOpener, userID int64) (string, int16, error) {
	var s crypto.Sealed
	var state int16
	err := q.QueryRow(ctx, `SELECT key_cipher, dek_wrapped, kek_version, state FROM engine_user_keys WHERE user_id = $1`, userID).
		Scan(&s.Ciphertext, &s.WrappedDEK, &s.KEKVersion, &state)
	if db.IsNoRows(err) {
		return "", 0, ErrUserKeyNotReady
	}
	if err != nil {
		return "", 0, err
	}
	pt, err := op.OpenFor(ctx, crypto.PurposeEngineUserKey, s, UserKeyAAD(userID))
	if err != nil {
		return "", 0, err
	}
	defer crypto.Zero(pt)
	return string(pt), state, nil
}

// UserKeys 给网关取买家的引擎 Key（api 进程，用 Deps.Opener 解密），进程内缓存 TTL 分钟级。
// 引擎 Key 是机器凭据、每个请求都要用，解密不逐次写审计；明文只在内存，不写日志。
type UserKeys struct {
	q   db.Querier
	op  crypto.PurposeOpener
	ttl time.Duration
	now func() time.Time

	mu sync.Mutex
	m  map[int64]cachedKey
}

type cachedKey struct {
	key string
	exp time.Time
}

// NewUserKeys 创建读取器。ttl ≤ 0 时取 5 分钟。
func NewUserKeys(q db.Querier, op crypto.PurposeOpener, ttl time.Duration) *UserKeys {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &UserKeys{q: q, op: op, ttl: ttl, now: time.Now, m: map[int64]cachedKey{}}
}

// Get 返回买家的引擎 Key。没有行或尚未在引擎注册时返回 ErrUserKeyNotReady。
func (u *UserKeys) Get(ctx context.Context, userID int64) (string, error) {
	now := u.now()
	u.mu.Lock()
	if c, ok := u.m[userID]; ok && now.Before(c.exp) {
		u.mu.Unlock()
		return c.key, nil
	}
	u.mu.Unlock()
	if u.op == nil {
		return "", crypto.ErrDecryptNotPermitted
	}
	key, state, err := loadUserKey(ctx, u.q, u.op, userID)
	if err != nil {
		return "", err
	}
	if state != enum.EngineKeyRegistered || !strings.HasPrefix(key, KeyPrefix) {
		return "", ErrUserKeyNotReady
	}
	u.mu.Lock()
	if len(u.m) > 100_000 { // 粗暴上限，防止无界增长
		u.m = map[int64]cachedKey{}
	}
	u.m[userID] = cachedKey{key: key, exp: now.Add(u.ttl)}
	u.mu.Unlock()
	return key, nil
}

// Invalidate 丢弃某个买家的缓存（轮换引擎 Key 后调用；多实例下其他实例靠 TTL 过期）。
func (u *UserKeys) Invalidate(userID int64) {
	u.mu.Lock()
	delete(u.m, userID)
	u.mu.Unlock()
}
