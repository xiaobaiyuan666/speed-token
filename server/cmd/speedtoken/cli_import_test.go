package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/config"
)

// import-init --approve 的参数校验（不连库）；生产缺文件存储配置时提示到 api 容器里执行。
func TestImportInitApproveFlags(t *testing.T) {
	prod := &config.Config{Env: "prod"}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--approve", "imp_1"}, "--by 必填"},
		{[]string{"--approve", "imp_1", "--by", "boss", "--file", "x.json"}, "不能与"},
		{[]string{"--approve", "imp_1", "--by", "boss", "--dry-run"}, "不能与"},
		{[]string{"--file", "x.json", "--requested-by", "a", "--by", "boss"}, "只用于 --approve"},
		{[]string{"--approve", "imp_1", "--by", "boss", "extra"}, "多余的参数"},
		{[]string{"--approve", "imp_1", "--by", "boss"}, "ST_DB_URL"},
	} {
		err := runImportInit(context.Background(), prod, c.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v (want %q)", c.args, err, c.want)
		}
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if _, err := cliStorage(prod, env(nil)); err == nil || !strings.Contains(err.Error(), "docker compose exec api") {
		t.Fatalf("missing storage %v", err)
	}
	if _, err := cliStorage(prod, env(map[string]string{"ST_STORAGE_PROVIDER": "s3"})); err == nil {
		t.Fatal("unknown provider")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if s, err := cliStorage(prod, env(map[string]string{"ST_STORAGE_PROVIDER": "local", "ST_STORAGE_DIR": dir})); err != nil || s == nil {
		t.Fatalf("local %v", err)
	}
}
