package admin

import (
	"context"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
)

// 审计哈希链：链概况、最近根哈希、区间校验（超管，与审计日志同权限）。
//   GET /api/admin/audit/chain：上链 / 未上链行数、链尾、最近 30 天根哈希与对象存储写入状态
//   GET /api/admin/audit/chain/verify?from=YYYY-MM-DD&to=YYYY-MM-DD：重算区间（北京日期，含两端，最长 92 天）全部行的 hash 并逐日比对根；
//     校验本身写一条审计 audit.chain_verify（记区间与结论）。
// 任务（见 chainJobs）：admin.audit_chain（worker，10 秒）上链 + 补算已结束日子的根 + 有对象存储时写根文件；
//   admin.audit_root_publish（probe，10 分钟）：生产 worker 没有对象存储，由 probe 把根文件写进 OSS（开发环境两边都写，幂等）。

type chainBreakDTO struct {
	audit.Break
	AuditID string `json:"audit_id"`
}

type chainVerifyDTO struct {
	audit.VerifyResult
	Breaks []chainBreakDTO `json:"breaks"`
}

func (h *handler) chainStatus(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	st, err := audit.Status(ctx, h.d.DB)
	if err != nil {
		return err
	}
	now := h.now()
	to := now.In(clock.Shanghai).Format(time.DateOnly)
	from := now.In(clock.Shanghai).AddDate(0, 0, -29).Format(time.DateOnly)
	roots, err := audit.ListRoots(ctx, h.d.DB, from, to)
	if err != nil {
		return err
	}
	// 新的在前
	for i, j := 0, len(roots)-1; i < j; i, j = i+1, j-1 {
		roots[i], roots[j] = roots[j], roots[i]
	}
	httpx.OK(w, map[string]any{"status": st, "roots": roots})
	return nil
}

func (h *handler) chainVerify(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	from, to := strings.TrimSpace(q.Get("from")), strings.TrimSpace(q.Get("to"))
	if from == "" || to == "" {
		return httpx.BadRequest("from、to 必填，格式 YYYY-MM-DD（北京日期，含两端）")
	}
	if _, err := audit.DayStart(from); err != nil {
		return httpx.BadRequest("from 必须是 YYYY-MM-DD")
	}
	if _, err := audit.DayStart(to); err != nil {
		return httpx.BadRequest("to 必须是 YYYY-MM-DD")
	}
	ctx := r.Context()
	res, err := audit.Verify(ctx, h.d.DB, auditStore(h.d), from, to, h.now())
	if err != nil {
		if strings.Contains(err.Error(), "YYYY-MM-DD") || strings.Contains(err.Error(), "不能早于") || strings.Contains(err.Error(), "最多校验") {
			return httpx.BadRequest(err.Error())
		}
		return err
	}
	out := chainVerifyDTO{VerifyResult: res, Breaks: make([]chainBreakDTO, 0, len(res.Breaks))}
	kinds := map[string]int{}
	for _, b := range res.Breaks {
		d := chainBreakDTO{Break: b}
		if b.AuditID != 0 {
			d.AuditID = ids.Format(ids.Audit, b.AuditID)
		}
		out.Breaks = append(out.Breaks, d)
		kinds[b.Kind]++
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "audit.chain_verify", ObjectType: "audit_chain", ObjectID: from + "~" + to,
		After: map[string]any{"ok": res.OK, "rows_checked": res.RowsChecked, "breaks": kinds, "days": len(res.Days)}}); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// auditStore 是审计根文件所在的存储：有单独的根文件桶（Deps.AuditStorage）用它，否则用主存储。
func auditStore(d *app.Deps) storage.Store {
	if d.AuditStorage != nil {
		return d.AuditStorage
	}
	return d.Storage
}

// chainJobs 是审计哈希链的定时任务。
func chainJobs(d *app.Deps) []app.Job {
	now := func() time.Time {
		if d.Clock != nil {
			return d.Clock.Now()
		}
		return time.Now()
	}
	return []app.Job{
		{Name: "admin.audit_chain", Proc: app.ProcWorker, Every: 10 * time.Second,
			Doc: "审计哈希链：已提交的审计行上链（chain_seq、prev_hash、hash），补算已结束日子的根哈希，有对象存储时写根文件",
			Run: func(ctx context.Context) error {
				for i := 0; i < 20; i++ { // 存量补链：一轮最多 10 万行
					n, err := audit.Seal(ctx, d.DB, now())
					if err != nil {
						return err
					}
					if n < audit.SealBatch {
						break
					}
				}
				if _, err := audit.ComputeRoots(ctx, d.DB, now()); err != nil {
					return err
				}
				_, err := audit.PublishRoots(ctx, d.DB, auditStore(d), now())
				return err
			}},
		{Name: "admin.audit_root_publish", Proc: app.ProcProbe, Every: 10 * time.Minute,
			Doc: "审计根哈希写入对象存储（生产 worker 没有对象存储，由 probe 写 OSS，WORM 合规保留）",
			Run: func(ctx context.Context) error {
				_, err := audit.PublishRoots(ctx, d.DB, auditStore(d), now())
				return err
			}},
	}
}
