package chancfg

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
)

// 访问凭证库。
//
// 管理端「系统设置 › 渠道 › 访问凭证」里可以添加多组阿里云 AccessKey，每组一个备注；短信、邮件推送（API 方式）、AI 安全护栏各自
// 从下拉框里选一组（也可以选「在本渠道单独填写」，沿用渠道里的 AccessKey 字段，已配好的不受影响）。以后别的云服务也放进来。
//
// 存放：cloud_credentials 一行一组，AccessKey ID 明文（不是密钥，界面要能看），Secret 只以信封密文存（用途 channel_secret，
// AAD = "cloud_credential:<akc_…>"）。管理端列表只给「已设置」；查看 Secret 走带两步验证的接口（admin 包），审计只记凭证 ID。

// Credential 是一组访问凭证（Secret 为解密后的明文，只在内存里）。
type Credential struct {
	ID          int64
	Provider    string
	Name        string
	AccessKeyID string
	Secret      string
	UpdatedAt   time.Time
	err         error // Secret 解不开
}

// Ref 是对外 ID（akc_…），渠道配置里存的就是它。
func (c Credential) Ref() string { return ids.Format(ids.AccessCredential, c.ID) }

type credRow struct {
	Credential
	sum [32]byte
}

func credAAD(id int64) string { return "cloud_credential:" + ids.Format(ids.AccessCredential, id) }

// refreshCreds 重读凭证库（在 refresh 里、持锁调用）：密文没变的沿用已解密的明文。
func (s *Store) refreshCreds(ctx context.Context) error {
	rows, err := s.q.Query(ctx, `SELECT id, provider, name, access_key_id, secret_cipher, updated_at FROM cloud_credentials WHERE deleted_at IS NULL`)
	if err != nil {
		if strings.Contains(err.Error(), "cloud_credentials") && strings.Contains(err.Error(), "does not exist") {
			s.creds = map[int64]credRow{} // 迁移未执行：当作没有凭证
			return nil
		}
		return err
	}
	defer rows.Close()
	next := map[int64]credRow{}
	for rows.Next() {
		var r credRow
		var b []byte
		if err := rows.Scan(&r.ID, &r.Provider, &r.Name, &r.AccessKeyID, &b, &r.UpdatedAt); err != nil {
			return err
		}
		r.sum = sha256.Sum256(b)
		if old, ok := s.creds[r.ID]; ok && old.sum == r.sum && old.err == nil {
			r.Secret = old.Secret
		} else {
			r.Secret, r.err = s.openCred(ctx, r.ID, b)
		}
		next[r.ID] = r
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.creds = next
	return nil
}

func (s *Store) openCred(ctx context.Context, id int64, b []byte) (string, error) {
	if s.open == nil {
		return "", crypto.ErrDecryptNotPermitted
	}
	sealed, err := crypto.Unpack(b)
	if err != nil {
		return "", err
	}
	p, err := s.open.OpenFor(ctx, crypto.PurposeChannelSecret, sealed, credAAD(id))
	if err != nil {
		return "", err
	}
	defer crypto.Zero(p)
	return string(p), nil
}

// Credential 按对外 ID（akc_…）取一组凭证（30 秒缓存）。不存在或已删除时 ok=false。
func (s *Store) Credential(ctx context.Context, ref string) (Credential, bool, error) {
	if s == nil {
		return Credential{}, false, nil
	}
	id, err := ids.Parse(ids.AccessCredential, ref)
	if err != nil {
		return Credential{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(ctx); err != nil {
		return Credential{}, false, err
	}
	r, ok := s.creds[id]
	return r.Credential, ok, nil
}

// Resolver 返回给 Candidate 用的查找函数（读缓存；出错按不存在处理）。
func (s *Store) Resolver(ctx context.Context) func(string) (Credential, bool) {
	return func(ref string) (Credential, bool) {
		c, ok, err := s.Credential(ctx, ref)
		return c, ok && err == nil
	}
}

// CredentialInfo 是凭证在管理端的展示（不含 Secret）。
type CredentialInfo struct {
	ID          string    `json:"id"`
	Provider    string    `json:"provider"`
	Name        string    `json:"name"`
	AccessKeyID string    `json:"access_key_id"`
	SecretSet   bool      `json:"secret_set"`
	UsedBy      []string  `json:"used_by"` // 选了它的渠道代码
	UpdatedAt   time.Time `json:"updated_at"`
	UpdatedBy   *int64    `json:"-"`
}

// ListCredentials 列出凭证库（直接查库，不解密）与各自被哪些渠道选用。
func (s *Store) ListCredentials(ctx context.Context, q db.Querier) ([]CredentialInfo, error) {
	rows, err := q.Query(ctx, `SELECT id, provider, name, access_key_id, octet_length(secret_cipher) > 0, updated_at, updated_by
		FROM cloud_credentials WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CredentialInfo{}
	for rows.Next() {
		var c CredentialInfo
		var id int64
		if err := rows.Scan(&id, &c.Provider, &c.Name, &c.AccessKeyID, &c.SecretSet, &c.UpdatedAt, &c.UpdatedBy); err != nil {
			return nil, err
		}
		c.ID = ids.Format(ids.AccessCredential, id)
		c.UpdatedAt = c.UpdatedAt.UTC()
		c.UsedBy = []string{}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	used, err := s.credentialUsers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].UsedBy = append(out[i].UsedBy, used[out[i].ID]...)
	}
	return out, nil
}

// credentialUsers 返回 凭证 ID → 选了它的渠道代码。
func (s *Store) credentialUsers(ctx context.Context) (map[string][]string, error) {
	out := map[string][]string{}
	for _, sp := range Specs {
		if sp.CredentialField == "" {
			continue
		}
		_, vals, err := s.values(ctx, sp)
		if err != nil {
			return nil, err
		}
		if v := vals[sp.CredentialField]; v != "" {
			out[v] = append(out[v], sp.Code)
		}
	}
	return out, nil
}

// CredentialInput 是新建或修改凭证的输入。Secret 为空表示不改（新建时必填）。
type CredentialInput struct {
	Provider    string
	Name        string
	AccessKeyID string
	Secret      string
}

func (in *CredentialInput) normalize(create bool) error {
	in.Name, in.AccessKeyID, in.Secret = strings.TrimSpace(in.Name), strings.TrimSpace(in.AccessKeyID), strings.TrimSpace(in.Secret)
	if in.Provider == "" {
		in.Provider = ProviderAliyun
	}
	if in.Provider != ProviderAliyun {
		return bad("暂时只支持阿里云 AccessKey")
	}
	if n := len([]rune(in.Name)); n < 1 || n > 40 {
		return bad("备注要填，最多 40 个字")
	}
	if !akIDOK(in.AccessKeyID) {
		return bad("AccessKey ID 格式不对（阿里云 AccessKey ID 一般以 LTAI 开头，只含字母与数字）")
	}
	if create && in.Secret == "" {
		return bad("AccessKey Secret 要填")
	}
	if len(in.Secret) > 300 || strings.ContainsAny(in.Secret, " \t\r\n") {
		return bad("AccessKey Secret 格式不对")
	}
	return nil
}

func akIDOK(s string) bool {
	if len(s) < 16 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// ErrCredentialName 是备注重名。
var ErrCredentialName = errors.New("已有同名的访问凭证，请换个备注")

// CreateCredential 在调用方事务里新建一组凭证，返回对外 ID。
func (s *Store) CreateCredential(ctx context.Context, tx db.Querier, in CredentialInput, staffID int64) (string, error) {
	if err := in.normalize(true); err != nil {
		return "", err
	}
	if s == nil || s.enc == nil {
		return "", ErrNoChannelKey
	}
	id := ids.New()
	pt := []byte(in.Secret)
	sealed, err := s.enc.SealFor(ctx, crypto.PurposeChannelSecret, pt, credAAD(id))
	crypto.Zero(pt)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO cloud_credentials (id, provider, name, access_key_id, secret_cipher, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $6)`, id, in.Provider, in.Name, in.AccessKeyID, sealed.Pack(), staffID)
	if db.IsUniqueViolation(err, "cloud_credentials_name_uq") {
		return "", bad("%s", ErrCredentialName.Error())
	}
	if err != nil {
		return "", err
	}
	return ids.Format(ids.AccessCredential, id), nil
}

// UpdateCredential 在调用方事务里改备注、AccessKey ID，Secret 非空时一并替换。返回 false 表示不存在。
func (s *Store) UpdateCredential(ctx context.Context, tx db.Querier, ref string, in CredentialInput, staffID int64) (bool, error) {
	id, err := ids.Parse(ids.AccessCredential, ref)
	if err != nil {
		return false, nil
	}
	if err := in.normalize(false); err != nil {
		return false, err
	}
	var cipher []byte
	if in.Secret != "" {
		if s == nil || s.enc == nil {
			return false, ErrNoChannelKey
		}
		pt := []byte(in.Secret)
		sealed, err := s.enc.SealFor(ctx, crypto.PurposeChannelSecret, pt, credAAD(id))
		crypto.Zero(pt)
		if err != nil {
			return false, err
		}
		cipher = sealed.Pack()
	}
	tag, err := tx.Exec(ctx, `UPDATE cloud_credentials SET name = $2, access_key_id = $3, secret_cipher = COALESCE($4, secret_cipher),
		updated_by = $5, updated_at = now() WHERE id = $1 AND deleted_at IS NULL`, id, in.Name, in.AccessKeyID, cipher, staffID)
	if db.IsUniqueViolation(err, "cloud_credentials_name_uq") {
		return false, bad("%s", ErrCredentialName.Error())
	}
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DeleteCredential 在调用方事务里删除（软删除并抹掉密文）。有渠道选用时拒绝并说明是哪些渠道。返回 false 表示不存在。
func (s *Store) DeleteCredential(ctx context.Context, tx db.Querier, ref string, staffID int64) (bool, error) {
	id, err := ids.Parse(ids.AccessCredential, ref)
	if err != nil {
		return false, nil
	}
	used, err := s.credentialUsers(ctx)
	if err != nil {
		return false, err
	}
	if chs := used[ref]; len(chs) > 0 {
		names := make([]string, 0, len(chs))
		for _, c := range chs {
			sp, _ := SpecOf(c)
			names = append(names, sp.Title)
		}
		return false, bad("%s正在使用这组凭证，请先改选其他凭证再删除", strings.Join(names, "、"))
	}
	tag, err := tx.Exec(ctx, `UPDATE cloud_credentials SET deleted_at = now(), secret_cipher = ''::bytea, updated_by = $2, updated_at = now()
		WHERE id = $1 AND deleted_at IS NULL`, id, staffID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// RevealCredential 读一组凭证的 Secret 明文（调用方负责两步验证与审计）。不存在返回 ok=false。
func (s *Store) RevealCredential(ctx context.Context, ref string) (Credential, bool, error) {
	c, ok, err := s.Credential(ctx, ref)
	if err != nil || !ok {
		return c, ok, err
	}
	if c.err != nil {
		return c, true, fmt.Errorf("%s", decryptProblem("AccessKey Secret", c.err))
	}
	return c, true, nil
}
