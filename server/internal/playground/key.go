package playground

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/stepup"
)

// Playground 专用 Key：明文 = sk-st- + HMAC(ST_HASH_PEPPER, 'playground_key', hex(盐))，只在内存里派生。

const (
	saltBytes      = 32
	hmacKind       = "playground_key"
	maxParallel    = 3     // 同一买家同时进行中的调用上限（对比模式 3 栏）
	maxTokensLimit = 32768 // max_tokens 参数上限（再由网关按模型输出上限收紧）
)

// deriveSecret 由盐派生专用 Key 明文。没有 Hasher（ST_HASH_PEPPER 未配置）时不可用。
func (s *Service) deriveSecret(salt []byte) (string, error) {
	if s.Hasher == nil || len(salt) != saltBytes {
		return "", httpx.E(httpx.CodeUnavailable, "Playground 暂不可用（服务端密钥未配置）")
	}
	return engine.KeyPrefix + s.Hasher.Hash(hmacKind, hex.EncodeToString(salt)), nil
}

// pgKey 是买家当前的专用 Key（已派生明文，只在内存里）。
type pgKey struct {
	Key    *apikey.Key
	secret string
}

// loadKey 读买家的专用 Key：没开通、Key 已删除、哈希对不上（不应发生：专用 Key 不能重置）都返回 nil。
func (s *Service) loadKey(ctx context.Context, q db.Querier, uid int64, forUpdate bool) (*pgKey, error) {
	sql := `SELECT pk.api_key_id, pk.salt, k.key_hash FROM playground_keys pk JOIN api_keys k ON k.id = pk.api_key_id
		WHERE pk.user_id = $1 AND k.user_id = $1 AND k.status <> $2`
	if forUpdate {
		sql += ` FOR UPDATE OF pk`
	}
	var keyID int64
	var salt, hash []byte
	err := q.QueryRow(ctx, sql, uid, enum.KeyDeleted).Scan(&keyID, &salt, &hash)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	secret, err := s.deriveSecret(salt)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(apikey.Hash(secret), hash) {
		return nil, nil
	}
	k, err := apikey.GetKey(ctx, q, uid, keyID)
	if err != nil {
		return nil, err
	}
	return &pgKey{Key: k, secret: secret}, nil
}

// KeyBrief 是专用 Key 的脱敏信息（不含明文）。
type KeyBrief struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	KeyMasked        string         `json:"key_masked"`
	Status           enum.KeyStatus `json:"status"`
	Expired          bool           `json:"expired"`
	QuotaLimitMicros *int64         `json:"quota_limit_micros"`
	QuotaUsedMicros  int64          `json:"quota_used_micros"`
	ModelScope       []string       `json:"model_scope"`
	IPLimited        bool           `json:"ip_limited"`
}

// KeyState 是 GET / POST /api/console/playground/key 的响应。
type KeyState struct {
	// Ready：已开通、启用、未过期、没设 IP 白名单，可以直接发
	Ready bool      `json:"ready"`
	Key   *KeyBrief `json:"key"`
	// NeedsDisclosure：还没确认过建 Key 的隐私披露（首次建 Key 要确认），开通时要带 disclosure_ack
	NeedsDisclosure bool  `json:"needs_disclosure"`
	HourlyLimit     int64 `json:"hourly_limit"`
	MaxParallel     int   `json:"max_parallel"`
	MaxTokensLimit  int   `json:"max_tokens_limit"`
	// Blocked：Key 存在但用不了的原因（disabled / expired / ip_limited），可用时为空
	Blocked string `json:"blocked,omitempty"`
}

func brief(k *apikey.Key, now time.Time) *KeyBrief {
	return &KeyBrief{ID: ids.Format(ids.APIKey, k.ID), Name: k.Name, KeyMasked: apikey.Mask(k.KeyPrefix, k.KeyTail),
		Status: enum.KeyStatus(k.Status), Expired: k.Expired(now), QuotaLimitMicros: k.QuotaLimit, QuotaUsedMicros: k.QuotaUsed,
		ModelScope: k.ModelScope, IPLimited: len(k.IPAllowlist) > 0}
}

// blockReason 返回专用 Key 用不了的原因；可用为空。
func blockReason(k *apikey.Key, now time.Time) string {
	switch {
	case k.Status == enum.KeyDisabled:
		return "disabled"
	case k.Expired(now):
		return "expired"
	case len(k.IPAllowlist) > 0:
		return "ip_limited"
	}
	return ""
}

func (s *Service) state(ctx context.Context, uid int64, k *pgKey) (*KeyState, error) {
	st := &KeyState{HourlyLimit: s.settingInt(ctx, "playground_hourly_limit", 200), MaxParallel: maxParallel, MaxTokensLimit: maxTokensLimit}
	if k != nil {
		now := s.now()
		st.Key = brief(k.Key, now)
		st.Blocked = blockReason(k.Key, now)
		st.Ready = st.Blocked == ""
		return st, nil
	}
	acked, err := apikey.DisclosureAcked(ctx, s.DB, uid)
	if err != nil {
		return nil, err
	}
	st.NeedsDisclosure = !acked
	return st, nil
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

func (s *Service) handleKey(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	k, err := s.loadKey(r.Context(), s.DB, uid, false)
	if err != nil {
		return err
	}
	st, err := s.state(r.Context(), uid, k)
	if err != nil {
		return err
	}
	httpx.OK(w, st)
	return nil
}

// handleEnable 开通 Playground：建专用 Key（已有可用的直接返回，幂等）。
// 同一买家的并发开通靠锁用户行串行（apikey 建 Key 本来就锁用户行，这里提前锁住，读写 playground_keys 都在同一事务里）。
func (s *Service) handleEnable(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var in struct {
		DisclosureAck bool `json:"disclosure_ack"`
	}
	if r.ContentLength != 0 && r.Body != nil && r.Body != http.NoBody {
		if err := httpx.ReadJSON(w, r, &in, 4<<10); err != nil {
			return err
		}
	}
	ctx := r.Context()
	if s.Hasher == nil {
		return httpx.E(httpx.CodeUnavailable, "Playground 暂不可用（服务端密钥未配置）")
	}
	k, err := s.loadKey(ctx, s.DB, uid, false)
	if err != nil {
		return err
	}
	if k == nil {
		if s.Deps != nil {
			if err := apikey.KYCGate(ctx, s.Deps, uid); err != nil {
				return err
			}
		}
		meta := httpx.MetaFrom(ctx)
		err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, uid); err != nil {
				return err
			}
			if k, err = s.loadKey(ctx, tx, uid, true); err != nil || k != nil {
				return err
			}
			salt := make([]byte, saltBytes)
			if _, err := rand.Read(salt); err != nil {
				return err
			}
			secret, err := s.deriveSecret(salt)
			if err != nil {
				return err
			}
			key, err := apikey.CreatePlaygroundTx(ctx, tx, uid, secret, in.DisclosureAck, meta.ClientIP, meta.UserAgent, stepup.KeyCheck(r, s.Deps))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO playground_keys (user_id, api_key_id, salt) VALUES ($1, $2, $3)
				ON CONFLICT (user_id) DO UPDATE SET api_key_id = EXCLUDED.api_key_id, salt = EXCLUDED.salt, updated_at = now()`,
				uid, key.ID, salt); err != nil {
				return err
			}
			k = &pgKey{Key: key, secret: secret}
			return nil
		})
		if err != nil {
			return err
		}
	}
	st, err := s.state(ctx, uid, k)
	if err != nil {
		return err
	}
	httpx.OK(w, st)
	return nil
}
