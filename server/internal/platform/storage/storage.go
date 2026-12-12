// Package storage 是对象存储的接口与开发替身。
//
// 生产对象存储未选定，只留接口；开发环境用 LocalDir（默认 server/var/files）。
// 键由调用方（file 模块）生成，只允许 [a-z0-9/_.-]，不能含 ".."，例如 "kyc/2026/11/fil_xxx.png"。
// 业务库 files.key 存这个键；下载一律经 file 模块鉴权后由服务端读出，不暴露直链。
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Object 是写入结果。
type Object struct {
	Key    string
	Size   int64
	SHA256 string // 十六进制，写 files.sha256
}

// Store 是对象存储。
type Store interface {
	// Put 写入对象；同键已存在时覆盖。maxBytes > 0 时超过即失败（不留残片）。
	Put(ctx context.Context, key string, r io.Reader, maxBytes int64) (Object, error)
	// Open 读对象；不存在返回 ErrNotFound。调用方负责 Close。
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	// Delete 删除对象；不存在视为成功。
	Delete(ctx context.Context, key string) error
}

// ErrNotFound 表示对象不存在。
var ErrNotFound = errors.New("storage: 对象不存在")

// ErrTooLarge 表示超过大小上限。
var ErrTooLarge = errors.New("storage: 对象超过大小上限")

var keyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9/_.-]{0,254}$`)

// ValidKey 校验对象键。
func ValidKey(key string) error {
	if !keyRe.MatchString(key) || strings.Contains(key, "..") || strings.Contains(key, "//") || strings.HasSuffix(key, "/") {
		return fmt.Errorf("storage: 非法的对象键 %q", key)
	}
	return nil
}

// LocalDir 是开发替身：对象存成本地目录下的文件。
type LocalDir struct{ root string }

// DefaultDevDir 是开发环境默认目录（相对 server/ 运行目录）。
const DefaultDevDir = "var/files"

// NewLocalDir 创建本地目录存储（目录不存在时创建，权限 0700）。
func NewLocalDir(root string) (*LocalDir, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	return &LocalDir{root: abs}, nil
}

// Root 返回根目录。
func (l *LocalDir) Root() string { return l.root }

func (l *LocalDir) path(key string) (string, error) {
	if err := ValidKey(key); err != nil {
		return "", err
	}
	p := filepath.Join(l.root, filepath.FromSlash(key))
	if !strings.HasPrefix(p, l.root+string(filepath.Separator)) {
		return "", fmt.Errorf("storage: 非法的对象键 %q", key)
	}
	return p, nil
}

// Put 实现 Store：先写临时文件再改名，失败不留残片。
func (l *LocalDir) Put(ctx context.Context, key string, r io.Reader, maxBytes int64) (Object, error) {
	p, err := l.path(key)
	if err != nil {
		return Object{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return Object{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return Object{}, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), &ctxReader{ctx: ctx, r: src})
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Object{}, err
	}
	if maxBytes > 0 && n > maxBytes {
		return Object{}, ErrTooLarge
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return Object{}, err
	}
	return Object{Key: key, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// Open 实现 Store。
func (l *LocalDir) Open(_ context.Context, key string) (io.ReadCloser, error) {
	p, err := l.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

// Delete 实现 Store。
func (l *LocalDir) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// AuditRootSubdir 是生产本地目录存储里审计根文件单独用的子目录名。以下划线开头：
// 对象键必须以 [a-z0-9] 开头，主存储无论传什么键都落不进这个子目录，根文件只能经审计存储（AuditStorage）读写。
const AuditRootSubdir = "_audit-roots"

// OpenProdDir 打开生产环境的本地目录存储（ST_STORAGE_PROVIDER=local）：返回主存储与审计根文件存储
// （root/_audit-roots）。与开发环境的 NewLocalDir 不同，这里不替运维建根目录，任一条不满足即返回错误（进程拒绝启动）：
//
//   - root 必须是绝对路径、已存在、是目录本身（不是符号链接）；
//   - 组或其他用户不能有任何权限（应为 0700，属主是容器用户 10001）——里面有实名材料、转账凭证等个人信息；
//   - 本进程能在里面写文件（实际建一个临时文件再删掉）。
//
// 审计根文件子目录不存在时按 0700 创建，存在时同样检查权限。本地目录不是 WORM：有 root 权限的人能删改根文件，
// 防篡改只能靠备份与异地副本，装配层会打警告。
func OpenProdDir(root string) (main, audit *LocalDir, err error) {
	if !filepath.IsAbs(root) {
		return nil, nil, fmt.Errorf("ST_STORAGE_DIR 要用绝对路径: %q", root)
	}
	root = filepath.Clean(root)
	if err := checkPrivateDir(root, "ST_STORAGE_DIR"); err != nil {
		return nil, nil, err
	}
	if err := probeWritable(root); err != nil {
		return nil, nil, fmt.Errorf("ST_STORAGE_DIR=%s 不可写（属主应为容器用户 10001）: %w", root, err)
	}
	ad := filepath.Join(root, AuditRootSubdir)
	if err := os.Mkdir(ad, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, nil, fmt.Errorf("审计根文件目录 %s 创建失败: %w", ad, err)
	}
	if err := checkPrivateDir(ad, "审计根文件目录"); err != nil {
		return nil, nil, err
	}
	if err := probeWritable(ad); err != nil {
		return nil, nil, fmt.Errorf("审计根文件目录 %s 不可写: %w", ad, err)
	}
	return &LocalDir{root: root}, &LocalDir{root: ad}, nil
}

// checkPrivateDir：存在、是目录本身（不跟随符号链接）、组与其他用户没有任何权限。
func checkPrivateDir(p, label string) error {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s=%s 不存在：在宿主机建好目录（属主 10001、权限 700）并挂进容器", label, p)
	case err != nil:
		return fmt.Errorf("%s=%s 读不了: %w", label, p, err)
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s=%s 是符号链接，应直接挂载目录", label, p)
	case !fi.IsDir():
		return fmt.Errorf("%s=%s 不是目录", label, p)
	}
	if m := fi.Mode().Perm(); m&0o077 != 0 {
		return fmt.Errorf("%s=%s 权限 %#o 过宽：组或其他用户可访问（里面有实名材料等个人信息，应为 0700）", label, p, m)
	}
	return nil
}

func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}
