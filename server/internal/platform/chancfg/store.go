package chancfg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/settings"
)

// Config 是某个渠道当前的完整配置（含解密后的密钥，只在内存里；不要打日志、不要序列化给前端）。
type Config struct {
	Code    string
	Enabled bool
	Values  map[string]string // 非密钥字段
	Secrets map[string]string // 密钥字段明文（未设置的不在 map 里）
	// Problems 是读配置时的问题（密钥解不开等），非空时 Ready 为 false。不含密钥内容。
	Problems []string
}

// Get 取字段值（密钥字段取明文）。
func (c Config) Get(name string) string {
	if v, ok := c.Secrets[name]; ok {
		return v
	}
	return c.Values[name]
}

// Fingerprint 是配置指纹（Live 据此判断要不要重建客户端）。只用来比较，不可逆。
func (c Config) Fingerprint() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%v|", c.Code, c.Enabled)
	for _, m := range []map[string]string{c.Values, c.Secrets} {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "%s=%d:%s|", k, len(m[k]), m[k])
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Ready 报告渠道在后台已打开、读配置没出错。完整性由各渠道的构造函数校验（Live）。
func (c Config) Ready() bool { return c.Enabled && len(c.Problems) == 0 }

// SecretState 是一个密钥字段的状态（管理端展示，不含值）。
type SecretState struct {
	Set       bool       `json:"set"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type secretRow struct {
	sum   [32]byte // 密文的 SHA-256：密文没变就不再解密
	plain string
	err   error
	at    time.Time
}

// Store 读写渠道配置。并发安全。
type Store struct {
	set  *settings.Store
	q    db.Querier
	open crypto.PurposeOpener // 解密 channel_secret（api、worker）；nil 或无权限时密钥字段读不出，渠道不可用
	enc  crypto.Encrypter     // 加密（保存密钥，只有 api 的管理端用）
	ttl  time.Duration
	now  func() time.Time

	mu      sync.Mutex
	rows    map[string]secretRow // "<渠道>:<字段>"
	creds   map[int64]credRow    // 访问凭证库（cred.go）
	loaded  time.Time
	loadErr error

	// envFallback：本进程启动时按环境变量构造出了哪些渠道的客户端。后台没打开或配置不可用时就用它们，
	// 管理端据此显示「当前生效来源」。nil 表示装配层没登记过（开发环境、测试），由调用方自己推断
	envFallback map[string]bool
}

// SetEnvFallback 登记本进程按环境变量构造出了客户端的渠道（cmd 装配层在启动时调用一次）。
func (s *Store) SetEnvFallback(m map[string]bool) {
	if s == nil {
		return
	}
	cp := make(map[string]bool, len(m))
	for k, v := range m {
		cp[k] = v
	}
	s.mu.Lock()
	s.envFallback = cp
	s.mu.Unlock()
}

// EnvFallback 返回本进程有没有该渠道的环境变量版本客户端；known=false 表示装配层没登记（不能据此判断）。
func (s *Store) EnvFallback(code string) (on, known bool) {
	if s == nil {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.envFallback == nil {
		return false, false
	}
	return s.envFallback[code], true
}

// New 创建 Store。set 是系统设置（读非密钥字段）；q 读 channel_secrets。
func New(set *settings.Store, q db.Querier, open crypto.PurposeOpener, enc crypto.Encrypter) *Store {
	return &Store{set: set, q: q, open: open, enc: enc, ttl: 30 * time.Second, now: time.Now}
}

// Invalidate 清缓存（本进程保存后调用；其他进程最长 30 秒后读到新配置）。
func (s *Store) Invalidate() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.loaded = time.Time{}
	s.mu.Unlock()
	if s.set != nil {
		s.set.Invalidate()
	}
}

// refresh 在缓存过期时重读 channel_secrets：密文没变的沿用已解密的明文（不重复解密、不重复计数）。
func (s *Store) refresh(ctx context.Context) error {
	if !s.loaded.IsZero() && s.now().Sub(s.loaded) < s.ttl {
		return s.loadErr
	}
	rows, err := s.q.Query(ctx, `SELECT channel, field, cipher, updated_at FROM channel_secrets`)
	if err != nil {
		s.loadErr = err
		return err
	}
	next := map[string]secretRow{}
	for rows.Next() {
		var ch, f string
		var b []byte
		var at time.Time
		if err := rows.Scan(&ch, &f, &b, &at); err != nil {
			rows.Close()
			return err
		}
		k := ch + ":" + f
		sum := sha256.Sum256(b)
		if old, ok := s.rows[k]; ok && old.sum == sum && old.err == nil {
			old.at = at
			next[k] = old
			continue
		}
		r := secretRow{sum: sum, at: at}
		r.plain, r.err = s.decrypt(ctx, ch, f, b)
		next[k] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.loadErr = err
		return err
	}
	if err := s.refreshCreds(ctx); err != nil {
		s.loadErr = err
		return err
	}
	s.rows, s.loaded, s.loadErr = next, s.now(), nil
	return nil
}

func (s *Store) decrypt(ctx context.Context, ch, f string, b []byte) (string, error) {
	if s.open == nil {
		return "", crypto.ErrDecryptNotPermitted
	}
	sealed, err := crypto.Unpack(b)
	if err != nil {
		return "", err
	}
	p, err := s.open.OpenFor(ctx, crypto.PurposeChannelSecret, sealed, aad(ch, f))
	if err != nil {
		return "", err
	}
	defer crypto.Zero(p)
	return string(p), nil
}

// Enabled 只读渠道的「启用」开关（不解密密钥，不代表配置可用）。未知渠道返回错误。
// 启动日志用它判断管理端是否开了在线支付（就绪报告 C4）。
func (s *Store) Enabled(ctx context.Context, code string) (bool, error) {
	sp, ok := SpecOf(code)
	if !ok {
		return false, fmt.Errorf("chancfg: 未知渠道 %q", code)
	}
	on, _, err := s.values(ctx, sp)
	return on, err
}

// values 读非密钥字段（系统设置对象）。键缺失（迁移未执行）时返回空。
func (s *Store) values(ctx context.Context, sp Spec) (bool, map[string]string, error) {
	out := map[string]string{}
	if s == nil || s.set == nil {
		return false, out, nil
	}
	var raw map[string]json.RawMessage
	if err := s.set.Get(ctx, sp.SettingsKey, &raw); err != nil {
		if strings.Contains(err.Error(), "缺少系统设置") {
			return false, out, nil
		}
		return false, out, err
	}
	enabled := false
	for k, v := range raw {
		if k == "enabled" {
			_ = json.Unmarshal(v, &enabled)
			continue
		}
		if f, ok := sp.Field(k); !ok || f.Secret {
			continue
		}
		var str string
		if json.Unmarshal(v, &str) == nil {
			out[k] = clean(str)
		}
	}
	if !sp.HasEnabled {
		enabled = true
	}
	return enabled, out, nil
}

// Load 读渠道当前生效的配置：LoadOwn，渠道选了访问凭证时再把凭证的 AccessKey 填进去（FillCredential）。
// 各使用方（短信、邮件、护栏的客户端构造）都用它。
func (s *Store) Load(ctx context.Context, code string) (Config, error) {
	c, err := s.LoadOwn(ctx, code)
	if err != nil {
		return c, err
	}
	if sp, _ := SpecOf(code); sp.CredentialField != "" && c.Values[sp.CredentialField] != "" {
		cr, ok, err := s.Credential(ctx, c.Values[sp.CredentialField])
		if err != nil {
			return c, err
		}
		FillCredential(&c, cr, ok)
	}
	return c, nil
}

// FillCredential 把所选访问凭证的 AccessKey 填进渠道配置（覆盖渠道里单独填写的旧值）；凭证已删除或解不开时记进 Problems。
func FillCredential(c *Config, cr Credential, found bool) {
	if c.Values == nil {
		c.Values = map[string]string{}
	}
	if c.Secrets == nil {
		c.Secrets = map[string]string{}
	}
	switch {
	case !found:
		c.Problems = append(c.Problems, "所选访问凭证已删除，请重新选择")
		delete(c.Secrets, "access_key_secret")
		c.Values["access_key_id"] = ""
		return
	case cr.err != nil:
		c.Problems = append(c.Problems, "访问凭证「"+cr.Name+"」的 "+decryptProblem("AccessKey Secret", cr.err))
		return
	}
	c.Values["access_key_id"] = cr.AccessKeyID
	c.Secrets["access_key_secret"] = cr.Secret
}

// LoadOwn 读渠道自己保存的配置（含解密后的密钥，不补统一凭证）。未知渠道返回错误；读库失败返回错误；密钥解不开记在 Problems。
// 管理端保存与「查看密钥」用它（只处理渠道自己的字段）。
func (s *Store) LoadOwn(ctx context.Context, code string) (Config, error) {
	sp, ok := SpecOf(code)
	if !ok {
		return Config{}, fmt.Errorf("chancfg: 未知渠道 %q", code)
	}
	c := Config{Code: code, Secrets: map[string]string{}}
	if s == nil {
		c.Values = map[string]string{}
		return c, nil
	}
	en, vals, err := s.values(ctx, sp)
	if err != nil {
		return c, err
	}
	c.Enabled, c.Values = en, vals
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(ctx); err != nil {
		return c, err
	}
	for _, f := range sp.SecretFields() {
		r, ok := s.rows[code+":"+f]
		if !ok {
			continue
		}
		if r.err != nil {
			c.Problems = append(c.Problems, decryptProblem(f, r.err))
			continue
		}
		c.Secrets[f] = r.plain
	}
	return c, nil
}

func decryptProblem(field string, err error) string {
	if errors.Is(err, crypto.ErrDecryptNotPermitted) {
		return field + " 在本进程解不开（本进程没有 channel_secret 的解密权限）"
	}
	return field + " 解密失败（服务器密钥环缺少 channel_secret 用途或密文已损坏，请联系运维处理）"
}

// SecretStates 返回各密钥字段是否已设置与修改时间（直接查库，不解密）。
func (s *Store) SecretStates(ctx context.Context, q db.Querier, code string) (map[string]SecretState, error) {
	sp, ok := SpecOf(code)
	if !ok {
		return nil, fmt.Errorf("chancfg: 未知渠道 %q", code)
	}
	out := map[string]SecretState{}
	for _, f := range sp.SecretFields() {
		out[f] = SecretState{}
	}
	rows, err := q.Query(ctx, `SELECT field, updated_at FROM channel_secrets WHERE channel = $1`, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		var at time.Time
		if err := rows.Scan(&f, &at); err != nil {
			return nil, err
		}
		if _, ok := out[f]; ok {
			at := at.UTC()
			out[f] = SecretState{Set: true, UpdatedAt: &at}
		}
	}
	return out, rows.Err()
}

// Change 是一次保存：Values 是非密钥字段的新值（全量），SetSecrets 是要替换的密钥（字段 → 新明文），ClearSecrets 是要清除的密钥。
type Change struct {
	Enabled      bool
	Values       map[string]string
	SetSecrets   map[string]string
	ClearSecrets []string
}

// ValidationError 是保存时的校验错误（给管理端看的中文提示，不含密钥）。
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func bad(format string, a ...any) error { return &ValidationError{Msg: fmt.Sprintf(format, a...)} }

// Normalize 校验并规范化一次保存（字段名、长度、可选值）。不检查「打开时必填」与渠道参数（由 Candidate + 渠道构造函数检查）。
func Normalize(sp Spec, ch Change) (Change, error) {
	out := Change{Enabled: ch.Enabled || !sp.HasEnabled, Values: map[string]string{}, SetSecrets: map[string]string{}}
	for k, v := range ch.Values {
		f, ok := sp.Field(k)
		if !ok || f.Secret {
			return out, bad("%s 没有配置项 %s", sp.Title, k)
		}
		v = clean(v)
		if utf8.RuneCountInString(v) > f.MaxLen() {
			return out, bad("「%s」最多 %d 个字", f.Label, f.MaxLen())
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return out, bad("「%s」不能有换行", f.Label)
		}
		if len(f.Options) > 0 && !containsStr(f.Options, v) {
			return out, bad("「%s」只能取 %s", f.Label, strings.Join(nonEmpty(f.Options), " / "))
		}
		if f.Email && v != "" && !validEmail(v) {
			return out, bad("「%s」邮箱格式错误", f.Label)
		}
		out.Values[k] = v
	}
	for _, f := range sp.Fields {
		if !f.Secret {
			if _, ok := out.Values[f.Name]; !ok {
				out.Values[f.Name] = ""
			}
		}
	}
	seen := map[string]bool{}
	for k, v := range ch.SetSecrets {
		f, ok := sp.Field(k)
		if !ok || !f.Secret {
			return out, bad("%s 没有密钥项 %s", sp.Title, k)
		}
		if f.PEM {
			v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n")) + "\n"
		} else {
			v = clean(v)
		}
		if clean(v) == "" {
			return out, bad("「%s」不能填空；要删掉请用「清除」", f.Label)
		}
		if utf8.RuneCountInString(v) > f.MaxLen() || strings.ContainsRune(v, 0) || (!f.PEM && strings.ContainsAny(v, "\r\n")) {
			return out, bad("「%s」格式不对（太长或含换行）", f.Label)
		}
		out.SetSecrets[k] = v
		seen[k] = true
	}
	for _, k := range ch.ClearSecrets {
		f, ok := sp.Field(k)
		if !ok || !f.Secret {
			return out, bad("%s 没有密钥项 %s", sp.Title, k)
		}
		if seen[k] {
			return out, bad("「%s」不能同时替换和清除", f.Label)
		}
		if !containsStr(out.ClearSecrets, k) {
			out.ClearSecrets = append(out.ClearSecrets, k)
		}
	}
	return out, nil
}

// Candidate 是保存后的配置（当前配置 + 这次改动），用于保存前试构造客户端（加载密钥、证书核对）。
// 检查打开渠道时的必填项；cur 的 Problems（旧密钥解不开）只在这次没替换那个字段时才算问题。
// creds 查访问凭证（渠道选了凭证时用它补 AccessKey 再检查；为 nil 时选了凭证即报错）。
func Candidate(sp Spec, cur Config, ch Change, creds ...func(id string) (Credential, bool)) (Config, error) {
	c := Config{Code: sp.Code, Enabled: ch.Enabled, Values: map[string]string{}, Secrets: map[string]string{}}
	for k, v := range ch.Values {
		c.Values[k] = v
	}
	for k, v := range cur.Secrets {
		c.Secrets[k] = v
	}
	for k, v := range ch.SetSecrets {
		c.Secrets[k] = v
	}
	for _, k := range ch.ClearSecrets {
		delete(c.Secrets, k)
	}
	for _, p := range cur.Problems {
		f, _, _ := strings.Cut(p, " ")
		if _, replaced := ch.SetSecrets[f]; !replaced && !containsStr(ch.ClearSecrets, f) {
			c.Problems = append(c.Problems, p)
		}
	}
	if !c.Enabled {
		return c, nil
	}
	if len(c.Problems) > 0 {
		return c, bad("%s：%s；请重新填写这些密钥", sp.Title, strings.Join(c.Problems, "；"))
	}
	if cf := sp.CredentialField; cf != "" && c.Values[cf] != "" {
		if f, _ := sp.Field(cf); f.Active(c.Get) {
			var cr Credential
			found := false
			if len(creds) > 0 && creds[0] != nil {
				cr, found = creds[0](c.Values[cf])
			}
			if found && cr.Provider != f.Credential {
				found = false
			}
			FillCredential(&c, cr, found)
			if len(c.Problems) > 0 {
				return c, bad("%s：%s", sp.Title, strings.Join(c.Problems, "；"))
			}
		}
	}
	var miss []string
	for _, f := range sp.Fields {
		if f.Required && f.Active(c.Get) && c.Get(f.Name) == "" {
			miss = append(miss, f.Label)
		}
	}
	if len(miss) > 0 {
		return c, bad("打开%s前要填：%s", sp.Title, strings.Join(miss, "、"))
	}
	return c, nil
}

// ErrNoChannelKey 是本进程不能加密 channel_secret 时的提示（本地密钥环当前版本还没有这个用途）。
// 运维步骤（kms-keyring.sh add-purpose、重建进程；阿里云 KMS 配 ST_KMS_KEY_CHANNEL_SECRET）见 docs/上线清单.md「渠道与告警在后台配置」。
var ErrNoChannelKey = errors.New("服务器密钥环尚未启用渠道密钥加密（channel_secret），密钥暂时无法保存，请联系运维开通后重试")

// Save 在调用方事务里写入：非密钥字段写系统设置对象（updated_by），密钥加密后写 channel_secrets。不写审计（调用方写，且只记字段名）。
func (s *Store) Save(ctx context.Context, tx db.Querier, sp Spec, ch Change, staffID int64) error {
	obj := map[string]any{}
	if sp.HasEnabled {
		obj["enabled"] = ch.Enabled
	}
	for _, f := range sp.Fields {
		if !f.Secret {
			obj[f.Name] = ch.Values[f.Name]
		}
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE system_settings SET value = $2, updated_by = $3, updated_at = now() WHERE key = $1`, sp.SettingsKey, b, staffID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("chancfg: 缺少系统设置 %s（检查迁移 20261129000201_admin_channels.sql 是否已执行）", sp.SettingsKey)
	}
	keys := make([]string, 0, len(ch.SetSecrets))
	for k := range ch.SetSecrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s == nil || s.enc == nil {
			return ErrNoChannelKey
		}
		pt := []byte(ch.SetSecrets[k])
		sealed, err := s.enc.SealFor(ctx, crypto.PurposeChannelSecret, pt, aad(sp.Code, k))
		crypto.Zero(pt)
		if err != nil {
			// 本地密钥环当前版本没有 channel_secret（LocalKMS：「不能加密用途」）；阿里云 KMS 没配 ST_KMS_KEY_CHANNEL_SECRET（「不支持的用途」）
			if msg := err.Error(); strings.Contains(msg, "不能加密用途") || strings.Contains(msg, "不支持的用途") {
				return ErrNoChannelKey
			}
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO channel_secrets (channel, field, cipher, updated_by, updated_at) VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (channel, field) DO UPDATE SET cipher = EXCLUDED.cipher, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			sp.Code, k, sealed.Pack(), staffID); err != nil {
			return err
		}
	}
	for _, k := range ch.ClearSecrets {
		if _, err := tx.Exec(ctx, `DELETE FROM channel_secrets WHERE channel = $1 AND field = $2`, sp.Code, k); err != nil {
			return err
		}
	}
	return nil
}

// ValuesJSON 返回非密钥字段对象（审计、管理端展示用）。
func ValuesJSON(sp Spec, enabled bool, vals map[string]string) json.RawMessage {
	obj := map[string]any{}
	if sp.HasEnabled {
		obj["enabled"] = enabled
	}
	for _, f := range sp.Fields {
		if !f.Secret {
			obj[f.Name] = vals[f.Name]
		}
	}
	b, _ := json.Marshal(obj)
	return b
}

// ValidSettingsValue 校验系统设置对象（迁移写入的默认值、或有人绕过专用接口直接改库后读出时用）：只能有已知的非密钥字段。
func ValidSettingsValue(sp Spec, b []byte) error {
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	for k := range raw {
		if k == "enabled" && sp.HasEnabled {
			continue
		}
		if f, ok := sp.Field(k); !ok || f.Secret {
			return fmt.Errorf("%s 不该有 %s", sp.SettingsKey, k)
		}
	}
	return nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func nonEmpty(list []string) []string {
	var out []string
	for _, x := range list {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}
