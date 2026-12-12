package contentsafety

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/retention"
	"speedtoken/server/internal/platform/settings"
)

func testCrypto(t *testing.T) (crypto.Encrypter, crypto.PurposeOpener, crypto.PurposeOpener) {
	t.Helper()
	key := crypto.GenerateKeyB64()
	full, err := crypto.NewLocalKMS("v1", key, "")
	if err != nil {
		t.Fatal(err)
	}
	apiKMS, _ := crypto.NewLocalKMS("v1", key, "")
	// api 进程的受限视图：能解 content_hit，解不了上游 Key
	api := crypto.NewScoped(apiKMS.Restrict(crypto.PurposeEngineUserKey, crypto.PurposeTOTPSecret, crypto.PurposeContentHit),
		crypto.PurposeEngineUserKey, crypto.PurposeTOTPSecret, crypto.PurposeContentHit)
	noHit := crypto.NewScoped(full.Restrict(crypto.PurposeEngineUserKey), crypto.PurposeEngineUserKey)
	return api, api, noHit
}

func TestSealOpenBody(t *testing.T) {
	ctx := context.Background()
	enc, api, noHit := testCrypto(t)
	id := ids.New()
	packed, chars, trunc, err := SealBody(ctx, enc, id, Body{Input: "你好 " + moderation.MarkerHit, Output: "答"}, 0)
	if err != nil || trunc || chars != utf8Len("你好 "+moderation.MarkerHit)+1 {
		t.Fatalf("%v %d %v", err, chars, trunc)
	}
	if bytes.Contains(packed, []byte(moderation.MarkerHit)) {
		t.Fatal("密文里不能有明文")
	}
	b, err := OpenBody(ctx, api, id, packed)
	if err != nil || b.Input != "你好 "+moderation.MarkerHit || b.Output != "答" {
		t.Fatalf("%+v %v", b, err)
	}
	if _, err := OpenBody(ctx, api, id+1, packed); err == nil {
		t.Fatal("AAD 绑定行：换一行解不开")
	}
	if _, err := OpenBody(ctx, noHit, id, packed); !errors.Is(err, crypto.ErrDecryptNotPermitted) {
		t.Fatalf("没有 content_hit 用途的进程解不开: %v", err)
	}
	if _, err := OpenBody(ctx, api, id, nil); !errors.Is(err, ErrBodyPurged) {
		t.Fatal(err)
	}
	// 截断：输出留最后的部分（命中在末尾），输入留最新的部分
	in, out := strings.Repeat("旧", 3000)+"新输入", strings.Repeat("前", 3000)+"命中尾"
	packed, chars, trunc, err = SealBody(ctx, enc, id, Body{Input: in, Output: out}, 4096)
	if err != nil || !trunc || chars != utf8Len(in)+utf8Len(out) {
		t.Fatalf("%v %v %d", err, trunc, chars)
	}
	b, _ = OpenBody(ctx, api, id, packed)
	if !strings.HasSuffix(b.Input, "新输入") || !strings.HasSuffix(b.Output, "命中尾") || len(b.Input)+len(b.Output) > 4096 {
		t.Fatalf("截断 %d %d", len(b.Input), len(b.Output))
	}
	if _, _, _, err := SealBody(ctx, nil, id, Body{}, 0); err == nil {
		t.Fatal("没有 Encrypter 应报错")
	}
}

func utf8Len(s string) int { return len([]rune(s)) }

func TestRecordHitDB(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	uid := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, uid, "1"+ids.Encode(uid)); err != nil {
		t.Fatal(err)
	}
	enc, api, _ := testCrypto(t)
	st := NewStore(pool, settings.New(pool))
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return at }

	h := &Hit{ID: ids.New(), RequestID: "req_test", UserID: uid, ModelCode: "glm-4", CallType: enum.CallChat, IsStream: true,
		Direction: DirectionInput, Stage: StageInput, Action: ActionRejected, ClientIP: "203.0.113.9"}
	h.FromVerdict("fake", moderation.Verdict{Hit: true, Suggestion: moderation.SuggestBlock, Level: moderation.LevelHigh,
		Labels: []string{moderation.FakeLabel}, ProviderReqID: "fake-1"})
	var err error
	h.BodyEnc, h.BodyChars, h.BodyTruncated, err = SealBody(ctx, enc, h.ID, Body{Input: "x " + moderation.MarkerHit}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Record(ctx, h); err != nil {
		t.Fatal(err)
	}
	if !h.CreatedAt.Equal(at) || !h.BodyPurgeAt.Equal(retention.ContentHitBodyPurgeAt(at)) || h.Status != StatusPending {
		t.Fatalf("%+v", h)
	}
	var (
		labels  string
		status  int16
		purge   time.Time
		body    []byte
		ip      string
		listing *int64
	)
	if err := pool.QueryRow(ctx, `SELECT labels::text, status, body_purge_at, body_enc, host(client_ip), listing_id FROM content_hits WHERE id = $1`, h.ID).
		Scan(&labels, &status, &purge, &body, &ip, &listing); err != nil {
		t.Fatal(err)
	}
	if labels != `["contraband"]` || status != StatusPending || !purge.Equal(h.BodyPurgeAt) || ip != "203.0.113.9" || listing != nil {
		t.Fatalf("%s %d %v %s %v", labels, status, purge, ip, listing)
	}
	// 特征串在整张表的文本形式里都搜不到，只以密文存在
	var plain int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM content_hits c WHERE c::text LIKE '%' || $1 || '%'`, moderation.MarkerHit).Scan(&plain); err != nil || plain != 0 {
		t.Fatalf("明文泄漏 %d %v", plain, err)
	}
	if b, err := OpenBody(ctx, api, h.ID, body); err != nil || !strings.Contains(b.Input, moderation.MarkerHit) {
		t.Fatalf("%v", err)
	}
	// 缺字段拒绝写入
	if err := st.Record(ctx, &Hit{UserID: uid, RequestID: "r", ModelCode: "m", Stage: StageInput, Action: ActionRejected}); err == nil {
		t.Fatal("没有方向应报错")
	}
	// 「审批人不能是申请人」原来库里也有 CHECK；单管理员模式起改由应用层按开关判断（迁移 20261129000101 去掉了 CHECK），
	// 自批在单管理员模式开着时允许（TestViewSingleAdminDB），关着时接口 403（TestViewTwoPersonDB）。
	// request_meters.safety_blocked 默认 0
	var def string
	if err := pool.QueryRow(ctx, `SELECT column_default FROM information_schema.columns WHERE table_schema = current_schema()
		AND table_name = 'request_meters' AND column_name = 'safety_blocked'`).Scan(&def); err != nil || def != "0" {
		t.Fatalf("safety_blocked default %q %v", def, err)
	}
}

// 迁移写入的默认值与代码里的 DefaultContentSafety 一致；读不到或值不对时回到默认（总开关读不到按「开」）。
func TestContentSafetySettingsDB(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	st := settings.New(pool)
	for _, k := range settings.ContentSafetyKeys {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM system_settings WHERE key = $1 AND default_value IS NOT NULL`, k).Scan(&n); err != nil || n != 1 {
			t.Fatalf("迁移缺设置 %s", k)
		}
	}
	if got, want := st.ContentSafety(ctx), settings.DefaultContentSafety(); got != want {
		t.Fatalf("迁移默认值与代码不一致\n%+v\n%+v", got, want)
	}
	if _, err := pool.Exec(ctx, `UPDATE system_settings SET value = '"bogus"' WHERE key = 'content_safety_fail_mode';
		UPDATE system_settings SET value = '5' WHERE key = 'content_safety_stream_first_chars';
		UPDATE system_settings SET value = '"open"' WHERE key = 'content_safety_image_policy';
		DELETE FROM system_settings WHERE key = 'content_safety_enabled'`); err != nil {
		t.Fatal(err)
	}
	st.Invalidate()
	c := st.ContentSafety(ctx)
	if !c.Enabled || c.FailMode != settings.FailClosedInputOpenOutput || c.StreamFirstChars != 150 || c.ImagePolicy != settings.ImageAllowUnchecked {
		t.Fatalf("%+v", c)
	}
	if !c.InputFailClosed() || c.OutputFailClosed() {
		t.Fatal("默认：输入拦截、输出放行")
	}
}

// 近 N 天有命中的用户是重点用户（护栏不是 off 时全量送检）。
func TestWatchedDB(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	uid := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, uid, "1"+ids.Encode(uid)); err != nil {
		t.Fatal(err)
	}
	st := NewStore(pool, settings.New(pool))
	now := time.Now().UTC()
	st.now = func() time.Time { return now }
	if w, err := st.Watched(ctx, uid, 7); err != nil || w {
		t.Fatalf("%v %v", w, err)
	}
	// 10 天前的命中不算 7 天内
	old := &Hit{RequestID: "req_old", UserID: uid, ModelCode: "m", Direction: DirectionInput, Stage: StageInput, Action: ActionRejected,
		CreatedAt: now.AddDate(0, 0, -10)}
	old.FromVerdict("keyword", moderation.Verdict{Hit: true, Suggestion: moderation.SuggestBlock, Labels: []string{"contraband"}})
	if err := Insert(ctx, pool, old, now); err != nil {
		t.Fatal(err)
	}
	st.watch = watchCache{}
	if w, _ := st.Watched(ctx, uid, 7); w {
		t.Fatal("10 天前的命中不算")
	}
	if w, _ := st.Watched(ctx, uid, 30); !w {
		t.Fatal("30 天内应算")
	}
	// 本进程写入命中后立即生效（不等缓存过期）
	h := &Hit{RequestID: "req_new", UserID: uid, ModelCode: "m", Direction: DirectionOutput, Stage: StageStreamSegment, Action: ActionInterrupted}
	h.FromVerdict("keyword", moderation.Verdict{Hit: true, Suggestion: moderation.SuggestBlock, Labels: []string{"contraband"}})
	if err := st.Record(ctx, h); err != nil {
		t.Fatal(err)
	}
	if w, _ := st.Watched(ctx, uid, 7); !w {
		t.Fatal("新命中后应是重点用户")
	}
	if w, _ := st.Watched(ctx, uid, 0); w {
		t.Fatal("0 天 = 不设重点用户")
	}
}
