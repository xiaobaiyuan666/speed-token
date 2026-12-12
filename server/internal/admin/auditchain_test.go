package admin

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/storage"
)

// 管理端链概况与区间校验接口；任务跑一轮后上链、校验通过；改一行后校验指出是哪一条；非超管无权。
func TestAuditChainEndpoints(t *testing.T) {
	e := newEnv(t, func(d *app.Deps) {
		s, err := storage.NewLocalDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		d.Storage = s
	})
	_, sup := e.as(enum.RoleSuper)
	for i := 0; i < 3; i++ {
		if err := audit.Write(context.Background(), e.pool, audit.Entry{ActorType: enum.ActorSystem, Action: "t.chain", ObjectType: "x", ObjectID: "o"}); err != nil {
			t.Fatal(err)
		}
	}
	jobs := chainJobs(e.d)
	if len(jobs) != 2 || jobs[0].Proc != app.ProcWorker || jobs[1].Proc != app.ProcProbe {
		t.Fatalf("jobs %+v", jobs)
	}
	if err := jobs[0].Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Status audit.ChainStatus `json:"status"`
		Roots  []audit.Root      `json:"roots"`
	}
	sup.expect("GET", "/api/admin/audit/chain", nil, 200).decode(t, &st)
	if st.Status.UnsealedRows != 0 || st.Status.SealedRows < 3 || st.Status.LastSeq < 3 {
		t.Fatalf("status %+v", st.Status)
	}
	today := time.Now().In(clock.Shanghai).Format(time.DateOnly)
	var v chainVerifyDTO
	sup.expect("GET", "/api/admin/audit/chain/verify?from="+today+"&to="+today, nil, 200).decode(t, &v)
	if !v.OK || v.RowsChecked < 3 || len(v.Days) != 1 {
		t.Fatalf("verify %+v", v)
	}
	// 校验本身留审计
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_logs WHERE action = 'audit.chain_verify'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("verify audit %d %v", n, err)
	}
	// 篡改第 2 条
	if _, err := e.pool.Exec(context.Background(), `ALTER TABLE audit_logs DISABLE TRIGGER audit_logs_append_only`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE audit_logs SET object_id = 'forged' WHERE chain_seq = 2`); err != nil {
		t.Fatal(err)
	}
	sup.expect("GET", "/api/admin/audit/chain/verify?from="+today+"&to="+today, nil, 200).decode(t, &v)
	if v.OK || len(v.Breaks) != 1 || v.Breaks[0].ChainSeq != 2 || v.Breaks[0].Kind != "hash_mismatch" || v.Breaks[0].AuditID == "" {
		t.Fatalf("tampered verify %+v", v)
	}
	sup.expect("GET", "/api/admin/audit/chain/verify?from="+today, nil, 400)
	sup.expect("GET", "/api/admin/audit/chain/verify?from=2026-01-01&to=2026-12-31", nil, 400)
	_, fin := e.as(enum.RoleFinance)
	fin.expect("GET", "/api/admin/audit/chain", nil, 403)
}

// 有单独的审计根文件存储（Deps.AuditStorage，生产 ST_AUDIT_ROOT_BUCKET）时，
// probe 任务把根文件写到它、不写主存储；校验接口也从它比对。没有时退回主存储（开发环境、未分桶）。
func TestAuditRootsGoToAuditStorage(t *testing.T) {
	mk := func() storage.Store {
		s, err := storage.NewLocalDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	files, roots := mk(), mk()
	e := newEnv(t, func(d *app.Deps) { d.Storage, d.AuditStorage = files, roots })
	ctx := context.Background()
	const day = "2026-01-05"
	if _, err := e.pool.Exec(ctx, `INSERT INTO audit_chain_roots (day, last_seq, row_count, root_hash, computed_at)
		VALUES ($1::date, 0, 0, repeat('0', 64), now())`, day); err != nil {
		t.Fatal(err)
	}
	if err := chainJobs(e.d)[1].Run(ctx); err != nil {
		t.Fatal(err)
	}
	key := audit.RootKey(day)
	rc, err := roots.Open(ctx, key)
	if err != nil {
		t.Fatalf("根文件应写进审计存储: %v", err)
	}
	_ = rc.Close()
	if _, err := files.Open(ctx, key); err == nil {
		t.Fatal("主存储里不应有根文件")
	}
	_, sup := e.as(enum.RoleSuper)
	var v chainVerifyDTO
	sup.expect("GET", "/api/admin/audit/chain/verify?from="+day+"&to="+day, nil, 200).decode(t, &v)
	if len(v.Days) != 1 || v.Days[0].Storage != "ok" {
		t.Fatalf("校验应从审计存储比对根文件: %+v", v.Days)
	}

	if got := auditStore(&app.Deps{Storage: files}); got != files {
		t.Fatal("没有 AuditStorage 时应退回 Storage")
	}
}
