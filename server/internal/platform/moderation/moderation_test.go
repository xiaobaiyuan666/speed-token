package moderation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/platform/crypto"
)

func TestChunkByRunes(t *testing.T) {
	if Chunk("", 10) != nil {
		t.Fatal("空串应返回 nil")
	}
	s := strings.Repeat("内容安全", 1001) // 4004 个汉字
	parts := Chunk(s, 0)
	if len(parts) != 3 || utf8.RuneCountInString(parts[0]) != 2000 || utf8.RuneCountInString(parts[2]) != 4 {
		t.Fatalf("切片 %d", len(parts))
	}
	if strings.Join(parts, "") != s {
		t.Fatal("拼回去应与原文一致")
	}
	for _, p := range Chunk("ab中文cd", 3) {
		if !utf8.ValidString(p) || utf8.RuneCountInString(p) > 3 {
			t.Fatalf("切点落在字符中间或超长: %q", p)
		}
	}
	if got := Chunk(strings.Repeat("a", 5000), 9999); len(got) != 3 {
		t.Fatalf("max 超过上限应按 2000: %d", len(got))
	}
}

func TestMergeTakesMostSevere(t *testing.T) {
	v := Merge(
		Verdict{Suggestion: SuggestPass, Level: LevelNone, ProviderReqID: "a"},
		Verdict{Suggestion: SuggestWatch, Level: LevelMedium, Labels: []string{"b", "a"}, ProviderReqID: "b"},
		Verdict{Suggestion: SuggestBlock, Level: LevelLow, Labels: []string{"a"}, ProviderReqID: "c"},
		Verdict{Suggestion: SuggestMask, Level: LevelHigh, ProviderReqID: "d"},
	)
	if !v.Hit || v.Suggestion != SuggestBlock || v.ProviderReqID != "c" || strings.Join(v.Labels, ",") != "a,b" {
		t.Fatalf("%+v", v)
	}
	if v := Merge(); v.Hit || v.Suggestion != SuggestPass {
		t.Fatalf("空 %+v", v)
	}
	if !MoreSevere(Verdict{Suggestion: SuggestBlock, Level: LevelHigh}, Verdict{Suggestion: SuggestBlock, Level: LevelLow}) {
		t.Fatal("同建议比等级")
	}
	if v := Merge(Verdict{Suggestion: SuggestPass}); v.Labels == nil || v.Hit {
		t.Fatalf("pass 的 Labels 应是空数组 %+v", v)
	}
}

func TestFakeMarkers(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	if v, err := f.Check(ctx, Req{Direction: DirInput, Text: "你好"}); err != nil || v.Hit || v.Suggestion != SuggestPass {
		t.Fatalf("%+v %v", v, err)
	}
	if v, err := f.Check(ctx, Req{Direction: DirOutput, Text: "x " + MarkerHit + " y"}); err != nil || !v.Hit || v.Labels[0] != FakeLabel || v.Level != LevelHigh {
		t.Fatalf("%+v %v", v, err)
	}
	if v, err := f.Check(ctx, Req{Direction: DirInput, Text: MarkerWatch}); err != nil || v.Hit || v.Suggestion != SuggestWatch {
		t.Fatalf("watch 不算命中 %+v %v", v, err)
	}
	if _, err := f.Check(ctx, Req{Direction: DirInput, Text: MarkerUnavailable}); !IsUnavailable(err) {
		t.Fatalf("应不可用: %v", err)
	}
	if _, err := f.Check(ctx, Req{Text: strings.Repeat("a", MaxChunkRunes+1)}); !errors.Is(err, ErrTooLong) || IsUnavailable(err) {
		t.Fatalf("超长: %v", err)
	}
	tctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := f.Check(tctx, Req{Text: MarkerSlow}); !errors.Is(err, ErrTimeout) || !IsUnavailable(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时: %v", err)
	}
	if f.Calls() != 6 || f.CallsFor(DirOutput) != 1 || len(f.Requests()) != 6 {
		t.Fatalf("计数 %d %d", f.Calls(), f.CallsFor(DirOutput))
	}
	f.Reset()
	if f.Calls() != 0 {
		t.Fatal("Reset")
	}
	for i := 0; i < fakeKeep+10; i++ {
		_, _ = f.Check(ctx, Req{Text: "a"})
	}
	if f.Calls() != fakeKeep+10 || len(f.Requests()) != fakeKeep {
		t.Fatalf("只留最近 %d 个请求: %d", fakeKeep, len(f.Requests()))
	}
	if _, err := (Unconfigured{}).Check(ctx, Req{}); !errors.Is(err, ErrNotConfigured) || !IsUnavailable(err) {
		t.Fatal(err)
	}
}

func TestCheckAllStopsOnHit(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	text := strings.Repeat("a", 2500) + MarkerHit + strings.Repeat("b", 4000)
	v, err := CheckAll(ctx, f, Req{Direction: DirInput, Text: text})
	if err != nil || !v.Hit {
		t.Fatalf("%+v %v", v, err)
	}
	if f.Calls() != 2 {
		t.Fatalf("命中后应停止: %d", f.Calls())
	}
	f.Reset()
	if v, err := CheckAll(ctx, f, Req{Text: ""}); err != nil || v.Hit || f.Calls() != 0 {
		t.Fatal("空文本不调用")
	}
	if _, err := CheckAll(ctx, f, Req{Text: "x" + MarkerUnavailable}); !IsUnavailable(err) {
		t.Fatal(err)
	}
}

func TestHMACHelpers(t *testing.T) {
	h, err := crypto.NewHasher("0123456789abcdef-pepper")
	if err != nil {
		t.Fatal(err)
	}
	a, b := ChunkKey(h, DirInput, "Hello"), ChunkKey(h, DirInput, "hello")
	if a == b || len(a) != 64 || strings.Contains(a, "Hello") {
		t.Fatal("ChunkKey 应逐字区分、不含原文")
	}
	if ChunkKey(h, DirOutput, "Hello") == a {
		t.Fatal("方向不同键不同")
	}
	if got := AccountHash(h, 42); len(got) != 32 || got == "42" || AccountHash(h, 0) != "" {
		t.Fatalf("AccountHash %q", got)
	}
	h2, _ := crypto.NewHasher("another-pepper-0123456789")
	if AccountHash(h2, 42) == AccountHash(h, 42) {
		t.Fatal("换密钥应不同")
	}
}

func TestConfigFromEnv(t *testing.T) {
	envOf := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := ConfigFromEnv(envOf(nil))
	if err != nil || c.Provider != ProviderNone || c.ServiceInput != DefaultServiceInput || c.ServiceOutput != DefaultServiceOutput {
		t.Fatalf("%v %v", c, err)
	}
	if c, err := ConfigFromEnv(envOf(map[string]string{"ST_MODERATION_PROVIDER": "FAKE"})); err != nil || c.Provider != ProviderFake {
		t.Fatal(err)
	}
	if _, err := ConfigFromEnv(envOf(map[string]string{"ST_MODERATION_PROVIDER": "baidu"})); err == nil {
		t.Fatal("未知服务商应报错")
	}
	// aliyun：缺的一次列全
	_, err = ConfigFromEnv(envOf(map[string]string{"ST_MODERATION_PROVIDER": "aliyun", "ST_MODERATION_ENDPOINT": "https://x",
		"ST_MODERATION_TIMEOUT_MS": "5"}))
	for _, w := range []string{"ST_MODERATION_ACCESS_KEY_SECRET", "ST_MODERATION_ACCESS_KEY_ID", "ST_MODERATION_REGION", "ST_MODERATION_ENDPOINT", "ST_MODERATION_TIMEOUT_MS"} {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Fatalf("应列出 %s: %v", w, err)
		}
	}
	secret := filepath.Join(t.TempDir(), "ak")
	if err := os.WriteFile(secret, []byte("s3cr3t-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = ConfigFromEnv(envOf(map[string]string{"ST_MODERATION_PROVIDER": "aliyun", "ST_MODERATION_REGION": "cn-shanghai",
		"ST_MODERATION_ACCESS_KEY_ID": "LTAI-api", "ST_MODERATION_ACCESS_KEY_SECRET": "ignored", "ST_MODERATION_ACCESS_KEY_SECRET_FILE": secret,
		"ST_MODERATION_SERVICE_OUTPUT": "response_security_check_pro", "ST_MODERATION_TIMEOUT_MS": "1500", "ST_EGRESS_BIZ_PROXY": "http://egress-biz:3128"}))
	if err != nil || c.AccessKeySecret != "s3cr3t-value" || c.Host() != "green-cip-vpc.cn-shanghai.aliyuncs.com" ||
		c.Service(DirOutput) != "response_security_check_pro" || c.Service(DirInput) != DefaultServiceInput || c.Timeout != 1500*time.Millisecond {
		t.Fatalf("%v %v", c, err)
	}
	if strings.Contains(c.String(), "s3cr3t") {
		t.Fatal("日志里不应有密钥")
	}
}

func TestNewFactory(t *testing.T) {
	if c, err := New(Config{Provider: ProviderNone}); err != nil || c.Name() != "unconfigured" {
		t.Fatal(err)
	}
	if c, err := New(Config{Provider: ProviderFake}); err != nil || c.Name() != "fake" {
		t.Fatal(err)
	}
	if c, err := New(Config{Provider: "test-unlinked"}); !errors.Is(err, ErrProviderNotLinked) || c.Name() != "unconfigured" {
		t.Fatal(err)
	}
	Register("test-linked", func(Config) (Checker, error) { return NewFake(), nil })
	if c, err := New(Config{Provider: "test-linked"}); err != nil || c.Name() != "fake" {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("重复登记应 panic")
		}
	}()
	Register("test-linked", nil)
}
