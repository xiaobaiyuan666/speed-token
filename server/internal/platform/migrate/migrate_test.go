package migrate_test

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/migrate"
	"speedtoken/server/migrations"
)

func TestLoadOrder(t *testing.T) {
	fs := fstest.MapFS{
		"20261115093000_wallet_x.sql": {Data: []byte("SELECT 3")},
		"0002_defaults.sql":           {Data: []byte("SELECT 2")},
		"0001_init.sql":               {Data: []byte("SELECT 1")},
		"README.md":                   {Data: []byte("ignored")},
	}
	files, err := migrate.Load(fs)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Version)
	}
	if strings.Join(got, ",") != "0001_init,0002_defaults,20261115093000_wallet_x" {
		t.Fatalf("order %v", got)
	}
}

// 全部迁移在隔离 schema 里执行（dbtest.New），再执行一次应无事可做；改动已执行文件要报错。
func TestUpIdempotentAndChecksum(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	done, err := migrate.Up(ctx, pool, migrations.FS, nil)
	if err != nil || len(done) != 0 {
		t.Fatalf("second run: %v %v", done, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM system_settings`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("defaults not applied: %d %v", n, err)
	}
	changed := fstest.MapFS{"0001_init.sql": {Data: []byte("SELECT 'changed'")}}
	if _, err := migrate.Up(ctx, pool, changed, nil); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("checksum change not detected: %v", err)
	}
}

// 库里的不变量由约束和触发器兜底：只追加表禁止改删，冲正累计不能超过原金额。
func TestSchemaGuards(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustExec(`INSERT INTO users (id, phone) VALUES (1, '13800000001'), (2, '13800000002')`)
	mustExec(`INSERT INTO wallet_transactions (id, user_id, ledger, type, amount, balance_after, ref_type, ref_id) VALUES (10, 1, 1, 1, 100, 100, 2, 99)`)
	if _, err := pool.Exec(ctx, `UPDATE wallet_transactions SET amount = 1 WHERE id = 10`); err == nil {
		t.Fatal("append-only table allowed UPDATE")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM wallet_transactions WHERE id = 10`); err == nil {
		t.Fatal("append-only table allowed DELETE")
	}
	// 同一入账批次两个买家各一条流水不冲突（唯一键含 user_id）
	mustExec(`INSERT INTO wallet_transactions (id, user_id, ledger, type, amount, balance_after, ref_type, ref_id) VALUES (11, 1, 1, 2, -5, 95, 1, 500), (12, 2, 1, 2, -5, -5, 1, 500)`)

	mustExec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income) VALUES (100, 1, 1, 7, 2, 1000, 80, 920)`)
	if _, err := pool.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income) VALUES (101, 1, 1, 8, 2, 1000, 80, 900)`); err == nil {
		t.Fatal("gross != fee + income accepted")
	}
	mustExec(`INSERT INTO settlement_entries (id, seller_id, type, buyer_id, gross_amount, platform_fee, seller_income, reverses_entry_id, reversal_seq, reversal_reason) VALUES (102, 1, 3, 2, -600, -48, -552, 100, 1, 4)`)
	if _, err := pool.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, buyer_id, gross_amount, platform_fee, seller_income, reverses_entry_id, reversal_seq, reversal_reason) VALUES (103, 1, 3, 2, -500, -40, -460, 100, 2, 4)`); err == nil {
		t.Fatal("reversal total over original accepted")
	}
	// 同一 usage_record 不能有两条成交明细
	if _, err := pool.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income) VALUES (104, 1, 1, 7, 2, 1, 0, 1)`); err == nil {
		t.Fatal("duplicate deal for usage record accepted")
	}

	// 别名全表唯一
	mustExec(`INSERT INTO models_catalog (model_code, aliases, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('m-a', '{a-1}', 'A', 'v', 1, 1, 1, 1, 1, 1)`)
	if _, err := pool.Exec(ctx, `INSERT INTO models_catalog (model_code, aliases, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('m-b', '{a-1}', 'B', 'v', 1, 1, 1, 1, 1, 1)`); err == nil {
		t.Fatal("duplicate alias accepted")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write, count_method)
		VALUES ('__verify__x', 'B', 'v', 1, 1, 1, 1, 1, 1)`); err == nil {
		t.Fatal("model code starting with __ accepted")
	}

	// 价格版本生效区间不重叠
	mustExec(`INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix) VALUES (1, 'x', 'api.x.com', 1, 'https://api.x.com/v1', 'openai')`)
	mustExec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint) VALUES (1, 1, 'a', 'https://relay.example.com/v1', 'relay.example.com', '\x00', '\x00', 'v1', 'fp')`)
	mustExec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code) VALUES (1, 1, 1, 'm-a', 'u', 1, 2, 'abc123')`)
	mustExec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, effective_to) VALUES (1, 1, 100, 100, 100, 100, '2026-11-01', '2026-11-10')`)
	if _, err := pool.Exec(ctx, `INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from) VALUES (2, 1, 100, 100, 100, 100, '2026-11-05')`); err == nil {
		t.Fatal("overlapping price version accepted")
	}
	mustExec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from) VALUES (3, 1, 200, 200, 200, 200, '2026-11-10')`)
	if _, err := pool.Exec(ctx, `INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from) VALUES (4, 1, 150, 100, 100, 100, '2027-01-01')`); err == nil {
		t.Fatal("price not multiple of 100 accepted")
	}

	// 分区表能写入当月数据
	mustExec(`INSERT INTO usage_records (id, litellm_call_id, user_id, model_code, usage_source, call_type, billing_state, source, request_time) VALUES (1, 'req_x', 1, 'm-a', 1, 1, 1, 1, now())`)
	mustExec(`INSERT INTO request_meters (request_id, model_code) VALUES ('req_x', 'm-a')`)
	mustExec(`INSERT INTO listing_stats_5m (listing_id, bucket_start) VALUES (1, date_trunc('hour', now()))`)
}
