package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
)

func mkMeterPart(t *testing.T, pool *pgxpool.Pool, day time.Time) string {
	t.Helper()
	day = day.UTC().Truncate(24 * time.Hour)
	name := "request_meters_" + day.Format("20060102")
	if _, err := pool.Exec(context.Background(), fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF request_meters FOR VALUES FROM ('%s') TO ('%s')`,
		name, day.Format(time.RFC3339), day.AddDate(0, 0, 1).Format(time.RFC3339))); err != nil {
		t.Fatal(err)
	}
	return name
}

func partExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// 生产里 worker 以 st_app（非属主）连库，meter_cleanup 经 st_drop_partition 删过期分区。
func TestMeterCleanupAsNonOwner(t *testing.T) {
	owner := dbtest.New(t)
	app := dbtest.NonOwner(t, owner)
	ctx := context.Background()
	now := time.Now().UTC()
	old := mkMeterPart(t, owner, now.AddDate(0, 0, -80))
	edge := mkMeterPart(t, owner, now.AddDate(0, 0, -MinMeterRetentionDays-1)) // 上界 = 今天 - 67 天：恰好可删
	keep := mkMeterPart(t, owner, now.AddDate(0, 0, -MinMeterRetentionDays))   // 上界 = 今天 - 66 天：保留

	// 非属主直接 DROP 被拒（证明测试角色确实不是属主）
	if _, err := app.Exec(ctx, `DROP TABLE `+old); err == nil || db.PgCode(err) != "42501" {
		t.Fatalf("direct drop as non-owner: %v", err)
	}
	dropped, err := CleanupMeters(ctx, app, MinMeterRetentionDays, now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(dropped, ",") != old+","+edge && strings.Join(dropped, ",") != edge+","+old {
		t.Fatalf("dropped %v", dropped)
	}
	if partExists(t, owner, old) || partExists(t, owner, edge) || !partExists(t, owner, keep) {
		t.Fatal("partition state after cleanup")
	}
	// 库里的保留期校验：保留期内的分区、别的父表、不合规的名字都拒绝
	if _, err := db.DropPartition(ctx, app, "request_meters", keep); err != nil {
		t.Fatalf("in-retention should be skipped quietly: %v", err)
	}
	if !partExists(t, owner, keep) {
		t.Fatal("in-retention partition dropped")
	}
	if _, err := db.DropPartition(ctx, app, "usage_records", "usage_records_20200101"); db.PgCode(err) != "42501" {
		t.Fatalf("usage_records: %v", err)
	}
	if _, err := db.DropPartition(ctx, app, "request_meters", "listing_stats_5m_20200101"); db.PgCode(err) != "22023" {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := db.DropPartition(ctx, app, "request_meters", "request_meters_20201399"); db.PgCode(err) != "22023" {
		t.Fatalf("bad date: %v", err)
	}
	// 不存在的分区返回 false、不报错
	if ok, err := db.DropPartition(ctx, app, "request_meters", "request_meters_20200101"); err != nil || ok {
		t.Fatalf("missing partition: %v %v", ok, err)
	}
}
