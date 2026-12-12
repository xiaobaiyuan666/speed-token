package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalDir(t *testing.T) {
	ctx := context.Background()
	s, err := NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := s.Put(ctx, "kyc/2026/11/fil_abc.png", strings.NewReader("hello"), 10)
	if err != nil || obj.Size != 5 || obj.SHA256 != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("%+v %v", obj, err)
	}
	f, err := s.Open(ctx, obj.Key)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "hello" {
		t.Fatal(string(b))
	}
	if _, err := s.Put(ctx, "kyc/big.bin", strings.NewReader("0123456789x"), 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	if _, err := s.Open(ctx, "kyc/big.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatal("超限写入不应留残片")
	}
	for _, bad := range []string{"../etc/passwd", "/abs", "a/../b", "A/upper", "a//b", "dir/", ""} {
		if _, err := s.Put(ctx, bad, strings.NewReader("x"), 0); err == nil {
			t.Fatalf("非法键 %q 被接受", bad)
		}
	}
	if err := s.Delete(ctx, obj.Key); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, obj.Key); err != nil {
		t.Fatal("重复删除应成功")
	}
	if _, err := s.Open(ctx, obj.Key); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

// 生产本地目录存储的启动检查
func TestOpenProdDir(t *testing.T) {
	ctx := context.Background()
	if _, _, err := OpenProdDir("var/files"); err == nil || !strings.Contains(err.Error(), "绝对路径") {
		t.Fatalf("相对路径应拒绝: %v", err)
	}
	base := t.TempDir()
	missing := filepath.Join(base, "nope")
	if _, _, err := OpenProdDir(missing); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("目录不存在应拒绝（不替运维建）: %v", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("不应创建根目录")
	}
	root := filepath.Join(base, "files")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenProdDir(root); err == nil || !strings.Contains(err.Error(), "过宽") {
		t.Fatalf("组可读应拒绝: %v", err)
	}
	os.Chmod(root, 0o704)
	if _, _, err := OpenProdDir(root); err == nil || !strings.Contains(err.Error(), "过宽") {
		t.Fatalf("其他用户可读应拒绝: %v", err)
	}
	link := filepath.Join(base, "link")
	os.Chmod(root, 0o700)
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenProdDir(link); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("符号链接应拒绝: %v", err)
	}
	if os.Getuid() != 0 {
		os.Chmod(root, 0o500)
		if _, _, err := OpenProdDir(root); err == nil || !strings.Contains(err.Error(), "不可写") {
			t.Fatalf("不可写应拒绝: %v", err)
		}
		os.Chmod(root, 0o700)
	}
	m, a, err := OpenProdDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if a.Root() != filepath.Join(root, AuditRootSubdir) {
		t.Fatal(a.Root())
	}
	if fi, _ := os.Stat(a.Root()); fi.Mode().Perm() != 0o700 {
		t.Fatalf("审计子目录权限 %v", fi.Mode().Perm())
	}
	// 主存储与审计存储互不相通：主存储的键落不进下划线开头的子目录
	if _, err := m.Put(ctx, AuditRootSubdir+"/audit/roots/x", strings.NewReader("x"), 0); err == nil {
		t.Fatal("主存储不应能写审计子目录")
	}
	if _, err := a.Put(ctx, "audit/roots/2026-11-21.json", strings.NewReader("root"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Open(ctx, "audit/roots/2026-11-21.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("根文件不应出现在主存储: %v", err)
	}
	// 审计子目录权限过宽也拒绝
	os.Chmod(a.Root(), 0o755)
	if _, _, err := OpenProdDir(root); err == nil || !strings.Contains(err.Error(), "审计根文件目录") {
		t.Fatalf("审计子目录过宽应拒绝: %v", err)
	}
}
