package audit_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/storage"
)

// 规范串用长度前缀，字段拼接不会歧义；空值与空串不同。
func TestCanonicalUnambiguous(t *testing.T) {
	ts := time.Date(2026, 11, 18, 1, 2, 3, 456000, time.UTC)
	a := audit.ChainRow{ChainSeq: 1, ID: 9, ActorType: 3, Action: "a.b", ObjectType: "x", ObjectID: "y|z", CreatedAt: ts, SealedAt: ts}
	b := a
	b.ObjectType, b.ObjectID = "x|y", "z"
	if bytes.Equal(a.Canonical(), b.Canonical()) {
		t.Fatal("canonical ambiguous")
	}
	empty := ""
	c := a
	c.Before = &empty
	if bytes.Equal(a.Canonical(), c.Canonical()) {
		t.Fatal("nil vs empty string must differ")
	}
	if audit.HashRow(a, audit.GenesisHash) == audit.HashRow(a, strings.Repeat("1", 64)) {
		t.Fatal("prev hash not bound")
	}
	if audit.HashRow(a, audit.GenesisHash) != audit.HashRow(a, audit.GenesisHash) || len(audit.HashRow(a, audit.GenesisHash)) != 64 {
		t.Fatal("hash not deterministic")
	}
}

func writeN(t *testing.T, pool *pgxpool.Pool, prefix string, n int) {
	t.Helper()
	ctx := httpx.WithMeta(context.Background(), &httpx.Meta{RequestID: "req_chain", ClientIP: "203.0.113.9", UserAgent: "ua"})
	for i := 0; i < n; i++ {
		if err := audit.Write(ctx, pool, audit.Entry{Action: prefix + ".act", ObjectType: "obj", ObjectID: fmt.Sprintf("o_%d", i),
			Before: map[string]any{"v": i, "z": "中文"}, After: map[string]any{"v": i + 1, "nested": map[string]any{"b": 2, "a": 1}}}); err != nil {
			t.Fatal(err)
		}
	}
}

func bj(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, clock.Shanghai)
}

func TestChainSealRootsVerifyAndTamper(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// 第 1 天 3 条、第 2 天 0 条、第 3 天 4 条
	writeN(t, pool, "d1", 3)
	if n, err := audit.Seal(ctx, pool, bj(2026, 11, 1, 10)); err != nil || n != 3 {
		t.Fatalf("seal d1 %d %v", n, err)
	}
	if n, err := audit.Seal(ctx, pool, bj(2026, 11, 1, 11)); err != nil || n != 0 {
		t.Fatalf("reseal must be no-op %d %v", n, err)
	}
	writeN(t, pool, "d3", 4)
	if n, err := audit.Seal(ctx, pool, bj(2026, 11, 3, 9)); err != nil || n != 4 {
		t.Fatalf("seal d3 %d %v", n, err)
	}
	// 当天没结束不算根；第 4 天 00:03（余量 5 分钟内）也不算第 3 天
	if n, err := audit.ComputeRoots(ctx, pool, bj(2026, 11, 4, 0).Add(3*time.Minute)); err != nil || n != 2 {
		t.Fatalf("roots before margin %d %v", n, err)
	}
	if n, err := audit.ComputeRoots(ctx, pool, bj(2026, 11, 4, 1)); err != nil || n != 1 {
		t.Fatalf("roots %d %v", n, err)
	}
	roots, err := audit.ListRoots(ctx, pool, "2026-11-01", "2026-11-30")
	if err != nil || len(roots) != 3 {
		t.Fatalf("roots %v %v", roots, err)
	}
	if roots[0].RowCount != 3 || roots[0].LastSeq != 3 || roots[1].RowCount != 0 || roots[1].RootHash != roots[0].RootHash || roots[1].FirstSeq != nil ||
		roots[2].RowCount != 4 || roots[2].LastSeq != 7 || *roots[2].FirstSeq != 4 {
		t.Fatalf("root values %+v", roots)
	}
	if n, err := audit.PublishRoots(ctx, pool, store, bj(2026, 11, 4, 1)); err != nil || n != 3 {
		t.Fatalf("publish %d %v", n, err)
	}
	if n, err := audit.PublishRoots(ctx, pool, store, bj(2026, 11, 4, 2)); err != nil || n != 0 {
		t.Fatalf("republish must be no-op %d %v", n, err)
	}
	rc, err := store.Open(ctx, audit.RootKey("2026-11-03"))
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()

	// 链完整
	res, err := audit.Verify(ctx, pool, store, "2026-11-01", "2026-11-03", bj(2026, 11, 4, 2))
	if err != nil || !res.OK || res.RowsChecked != 7 || len(res.Days) != 3 || res.AnchorSeq != 0 {
		t.Fatalf("verify clean %+v %v", res, err)
	}
	for _, d := range res.Days {
		if !d.OK || d.Storage != "ok" || d.StoredMatch == nil || !*d.StoredMatch {
			t.Fatalf("day %+v", d)
		}
	}
	// 只校验第 3 天：锚点是第 3 条
	res, err = audit.Verify(ctx, pool, store, "2026-11-03", "2026-11-03", bj(2026, 11, 4, 2))
	if err != nil || !res.OK || res.RowsChecked != 4 || res.AnchorSeq != 3 {
		t.Fatalf("verify d3 %+v %v", res, err)
	}

	// 触发器：普通 UPDATE、重复上链、DELETE 都被拒
	if _, err := pool.Exec(ctx, `UPDATE audit_logs SET action = 'x' WHERE chain_seq = 1`); err == nil {
		t.Fatal("update must be rejected")
	}
	if _, err := pool.Exec(ctx, `UPDATE audit_logs SET hash = 'f' WHERE chain_seq = 1`); err == nil {
		t.Fatal("re-seal must be rejected")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM audit_logs WHERE chain_seq = 1`); err == nil {
		t.Fatal("delete must be rejected")
	}
	if _, err := pool.Exec(ctx, `UPDATE audit_chain_roots SET root_hash = 'x' WHERE day = '2026-11-01'`); err == nil {
		t.Fatal("root update must be rejected")
	}

	// 篡改 1：有人绕过触发器改了第 5 条的内容 → hash_mismatch，第 3 天的根也对不上
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE audit_logs DISABLE TRIGGER audit_logs_append_only`)
	exec(`UPDATE audit_logs SET after = '{"v": 999}' WHERE chain_seq = 5`)
	res, err = audit.Verify(ctx, pool, store, "2026-11-01", "2026-11-03", bj(2026, 11, 4, 2))
	if err != nil || res.OK || len(res.Breaks) != 1 || res.Breaks[0].Kind != "hash_mismatch" || res.Breaks[0].ChainSeq != 5 {
		t.Fatalf("tamper content %+v %v", res, err)
	}
	if !res.Days[0].OK || !res.Days[1].OK || res.Days[2].OK {
		t.Fatalf("tamper content days %+v", res.Days)
	}

	// 篡改 2：连 hash 一起重算、把后面的链整段重写 → 行级都对得上，但根与库表、对象存储里的根文件不一致
	rows, err := pool.Query(ctx, `SELECT chain_seq, id, actor_type, actor_id, action, object_type, object_id, before::text, after::text, host(ip), user_agent, request_id,
		created_at, auto_rule, auto_rule_version, auto_basis::text, sealed_at FROM audit_logs WHERE chain_seq >= 4 ORDER BY chain_seq`)
	if err != nil {
		t.Fatal(err)
	}
	var list []audit.ChainRow
	for rows.Next() {
		var x audit.ChainRow
		if err := rows.Scan(&x.ChainSeq, &x.ID, &x.ActorType, &x.ActorID, &x.Action, &x.ObjectType, &x.ObjectID, &x.Before, &x.After, &x.IP, &x.UserAgent,
			&x.RequestID, &x.CreatedAt, &x.AutoRule, &x.AutoRuleVersion, &x.AutoBasis, &x.SealedAt); err != nil {
			t.Fatal(err)
		}
		list = append(list, x)
	}
	rows.Close()
	var prev string
	if err := pool.QueryRow(ctx, `SELECT hash FROM audit_logs WHERE chain_seq = 3`).Scan(&prev); err != nil {
		t.Fatal(err)
	}
	for _, x := range list {
		h := audit.HashRow(x, prev)
		if _, err := pool.Exec(ctx, `UPDATE audit_logs SET prev_hash = $2, hash = $3 WHERE id = $1`, x.ID, prev, h); err != nil {
			t.Fatal(err)
		}
		prev = h
	}
	res, err = audit.Verify(ctx, pool, store, "2026-11-03", "2026-11-03", bj(2026, 11, 4, 2))
	if err != nil || res.OK || len(res.Breaks) != 0 || res.Days[0].StoredMatch == nil || *res.Days[0].StoredMatch {
		t.Fatalf("rewrite chain %+v %v", res, err)
	}
	// 再把库里的根也改掉：对象存储里的根文件（生产 WORM）仍能揭穿
	exec(`ALTER TABLE audit_chain_roots DISABLE TRIGGER audit_chain_roots_guard`)
	if _, err := pool.Exec(ctx, `UPDATE audit_chain_roots SET root_hash = $1 WHERE day = '2026-11-03'`, prev); err != nil {
		t.Fatal(err)
	}
	res, err = audit.Verify(ctx, pool, store, "2026-11-03", "2026-11-03", bj(2026, 11, 4, 2))
	if err != nil || res.OK || !*res.Days[0].StoredMatch || res.Days[0].Storage != "mismatch" {
		t.Fatalf("rewrite root %+v %v", res, err)
	}

	// 篡改 3：删掉第 2 条 → 第 3 条报 gap 与 prev_mismatch
	exec(`DELETE FROM audit_logs WHERE chain_seq = 2`)
	res, err = audit.Verify(ctx, pool, store, "2026-11-01", "2026-11-01", bj(2026, 11, 4, 2))
	if err != nil || res.OK {
		t.Fatalf("delete %+v %v", res, err)
	}
	kinds := map[string]bool{}
	for _, b := range res.Breaks {
		if b.ChainSeq == 3 {
			kinds[b.Kind] = true
		}
	}
	if !kinds["gap"] || !kinds["prev_mismatch"] {
		t.Fatalf("delete breaks %+v", res.Breaks)
	}

	// 参数
	if _, err := audit.Verify(ctx, pool, store, "2026-11-03", "2026-11-01", time.Now()); err == nil {
		t.Fatal("to < from accepted")
	}
	if _, err := audit.Verify(ctx, pool, store, "2026-01-01", "2026-12-31", time.Now()); err == nil {
		t.Fatal("range too long accepted")
	}
}

// 并发写入与并发上链下，链序号连续、prev 衔接、无分叉。
func TestChainConcurrentSeal(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if err := audit.Write(ctx, pool, audit.Entry{Action: "c.write", ObjectType: "g", ObjectID: fmt.Sprintf("%d_%d", g, i)}); err != nil {
					errs <- err
					return
				}
				if i%5 == 0 {
					if _, err := audit.Seal(ctx, pool, time.Now()); err != nil {
						errs <- err
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if _, err := audit.Seal(ctx, pool, time.Now()); err != nil {
		t.Fatal(err)
	}
	var n, maxSeq, unsealed int64
	if err := pool.QueryRow(ctx, `SELECT count(*), max(chain_seq), count(*) FILTER (WHERE hash IS NULL) FROM audit_logs`).Scan(&n, &maxSeq, &unsealed); err != nil {
		t.Fatal(err)
	}
	if n != 90 || maxSeq != 90 || unsealed != 0 {
		t.Fatalf("rows %d max %d unsealed %d", n, maxSeq, unsealed)
	}
	day := time.Now().In(clock.Shanghai).Format(time.DateOnly)
	res, err := audit.Verify(ctx, pool, nil, day, day, time.Now())
	if err != nil || !res.OK || res.RowsChecked != 90 {
		t.Fatalf("verify %+v %v", res, err)
	}
	st, err := audit.Status(ctx, pool)
	if err != nil || st.SealedRows != 90 || st.UnsealedRows != 0 || st.LastSeq != 90 {
		t.Fatalf("status %+v %v", st, err)
	}
}

// wormStore 模拟开了合规保留策略的桶：已有对象不能覆盖；lostAck 时首次写入成功但返回错误（应答丢失）。
type wormStore struct {
	storage.Store
	lostAck bool
}

func (w *wormStore) Put(ctx context.Context, key string, r io.Reader, maxBytes int64) (storage.Object, error) {
	if rc, err := w.Store.Open(ctx, key); err == nil {
		_ = rc.Close()
		return storage.Object{}, errors.New("worm: object exists")
	}
	obj, err := w.Store.Put(ctx, key, r, maxBytes)
	if err == nil && w.lostAck {
		w.lostAck = false
		return storage.Object{}, errors.New("worm: response lost")
	}
	return obj, err
}

// WORM 桶里根文件已存在（上一轮写成功、回填失败）时，内容一致照常回填；内容不同报错、不回填。
func TestPublishRootsWORMRetry(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	inner, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := &wormStore{Store: inner, lostAck: true}
	if _, err := pool.Exec(ctx, `INSERT INTO audit_chain_roots (day, last_seq, row_count, root_hash, computed_at)
		VALUES ('2026-01-05', 0, 0, repeat('0', 64), now())`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if n, err := audit.PublishRoots(ctx, pool, store, now); err != nil || n != 1 {
		t.Fatalf("应答丢失后读回一致应照常回填: %d %v", n, err)
	}
	var key, sum *string
	if err := pool.QueryRow(ctx, `SELECT storage_key, storage_sha256 FROM audit_chain_roots WHERE day = '2026-01-05'`).Scan(&key, &sum); err != nil || key == nil || sum == nil || len(*sum) != 64 {
		t.Fatalf("回填 %v %v %v", key, sum, err)
	}
	res, err := audit.Verify(ctx, pool, store, "2026-01-05", "2026-01-05", now)
	if err != nil || len(res.Days) != 1 || res.Days[0].Storage != "ok" {
		t.Fatalf("校验 %+v %v", res.Days, err)
	}

	// 已有对象内容不同：报错，不回填
	if _, err := pool.Exec(ctx, `INSERT INTO audit_chain_roots (day, last_seq, row_count, root_hash, computed_at)
		VALUES ('2026-01-06', 0, 0, repeat('0', 64), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := inner.Put(ctx, audit.RootKey("2026-01-06"), strings.NewReader(`{"root_hash":"forged"}`), 1<<16); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.PublishRoots(ctx, pool, store, now); err == nil {
		t.Fatal("已有对象内容不同应报错")
	}
	if err := pool.QueryRow(ctx, `SELECT storage_key FROM audit_chain_roots WHERE day = '2026-01-06'`).Scan(&key); err != nil || key != nil {
		t.Fatalf("不应回填: %v %v", key, err)
	}
}
