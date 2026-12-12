package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/tsgen"
)

// TestGeneratedUpToDate 是 CI 比对：后端 DTO 改了但没重新生成 web/src/api/generated/*.ts 时失败。
func TestGeneratedUpToDate(t *testing.T) {
	diffs, err := run(filepath.FromSlash("../../../web/src/api/generated"), false) // 测试在 server/cmd/tsgen 下运行
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) > 0 {
		t.Fatalf("生成文件与后端 DTO 不一致，请在 server/ 下执行 make tsgen 并提交：%s", strings.Join(diffs, "、"))
	}
}

// TestRunWritesAndDetectsDrift 写到临时目录，再改坏一个文件、放一个多余的生成文件，比对能发现。
func TestRunWritesAndDetectsDrift(t *testing.T) {
	dir := t.TempDir()
	if _, err := run(dir, true); err != nil {
		t.Fatal(err)
	}
	if diffs, err := run(dir, false); err != nil || len(diffs) != 0 {
		t.Fatalf("刚写完应一致：%v %v", diffs, err)
	}
	p := filepath.Join(dir, "kyc.ts")
	b, _ := os.ReadFile(p)
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), "waiting_seconds", "wait_seconds", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(dir, "old.ts")
	if err := os.WriteFile(extra, []byte(tsgen.Header+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 手写的、不带生成文件头的不算多余
	if err := os.WriteFile(filepath.Join(dir, "handwritten.ts"), []byte("export {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diffs, err := run(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(diffs, ",") != "kyc.ts,old.ts（多余）" {
		t.Fatalf("diffs = %v", diffs)
	}
	if _, err := run(dir, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(extra); !os.IsNotExist(err) {
		t.Fatal("多余的生成文件应删除")
	}
	if _, err := os.Stat(filepath.Join(dir, "handwritten.ts")); err != nil {
		t.Fatal("手写文件不能删")
	}
}
