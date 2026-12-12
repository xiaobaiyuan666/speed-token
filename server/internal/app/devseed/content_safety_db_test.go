package devseed

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
)

// 开发种子只往词库放测试特征串 ST-MODERATION-HIT（规范化形式、违禁违法），重复运行不重复插入；
// 护栏专用特征串 ST-GUARD-HIT 不进词库。
func TestSeedContentSafetyWordDB(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for range 2 {
		if err := Run(ctx, pool, Options{AdminUsername: "admin", AdminPassword: "dev-password-123"}, log); err != nil {
			t.Fatal(err)
		}
	}
	words, err := keyword.LoadWords(ctx, pool)
	if err != nil || len(words) != 1 || words[0].Text != keyword.Normalize(moderation.MarkerHit) || words[0].Category != keyword.CatContraband {
		t.Fatalf("%+v %v", words, err)
	}
	m := keyword.Build(words)
	if m.Match("x "+moderation.MarkerHit) == nil || m.Match(moderation.MarkerGuardHit) != nil {
		t.Fatal("词库只命中 ST-MODERATION-HIT")
	}
}
