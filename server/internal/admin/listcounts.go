package admin

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"runtime/debug"
	"strings"
	"sync"

	"speedtoken/server/internal/platform/httpx"
)

// 管理端列表页签上的数字（充值、结算、风控、争议、上架审核等）原来每个数字各发一次 page_size=1 的列表请求。
// GET /api/admin/list-counts?u=<列表地址>&u=… 一次带上这些列表地址，服务端逐个按原列表接口（同一套筛选、同一套角色权限）
// 取 total 返回，口径与列表完全一致，不另写一套计数 SQL。
//
//   - u：/api/admin/ 开头的 GET 列表地址（可带查询参数），最多 listCountsMax 个；page、page_size 由服务端改成 1、1。
//   - 返回 {"counts": [n | null, …]}，与 u 的顺序一一对应；某一项无权限或出错为 null（页面上不显示该数字），不影响其他项。
const listCountsMax = 12

const listCountsPath = "/api/admin/list-counts"

// listCountsHandler 在同一个 mux 上逐个转发子请求；子请求沿用本次请求的 Cookie 等请求头，所以仍逐个经过 RequireStaff 的角色检查。
func listCountsHandler(mux http.Handler) func(w http.ResponseWriter, r *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		us := r.URL.Query()["u"]
		if len(us) == 0 || len(us) > listCountsMax {
			return httpx.BadRequest("u 取 1 到 12 个管理端列表地址")
		}
		targets := make([]*url.URL, len(us))
		for i, raw := range us {
			t, ok := listCountTarget(raw)
			if !ok {
				return httpx.BadRequest("u 只能是 /api/admin/ 下的列表地址：" + raw)
			}
			targets[i] = t
		}
		counts := make([]*int64, len(targets))
		var wg sync.WaitGroup
		for i, t := range targets {
			wg.Add(1)
			go func(i int, t *url.URL) {
				defer wg.Done()
				counts[i] = subTotal(mux, r, t)
			}(i, t)
		}
		wg.Wait()
		httpx.OK(w, map[string]any{"counts": counts})
		return nil
	}
}

// listCountTarget 校验并规整一个列表地址：只认站内相对地址、/api/admin/ 开头、路径已规范（不含 ..）、不能是本接口自己。
func listCountTarget(raw string) (*url.URL, bool) {
	t, err := url.Parse(raw)
	if err != nil || t.Scheme != "" || t.Host != "" || t.User != nil || t.Fragment != "" {
		return nil, false
	}
	p := t.Path
	if !strings.HasPrefix(p, "/api/admin/") || path.Clean(p) != p || p == listCountsPath {
		return nil, false
	}
	q := t.Query()
	q.Set("page", "1")
	q.Set("page_size", "1")
	return &url.URL{Path: p, RawQuery: q.Encode()}, true
}

// subTotal 以 GET 转发一个子请求，读响应里的 total；非 200 或没有 total 时返回 nil。
// 子请求在单独的 goroutine 里跑，外层 httpx.Recover 管不到，这里自己兜住 panic（记日志，该项计数返回 nil），不能让 api 进程崩溃。
func subTotal(mux http.Handler, r *http.Request, t *url.URL) (out *int64) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("list-counts sub request panic", "path", t.Path, "panic", p, "stack", string(debug.Stack()))
			out = nil
		}
	}()
	sub := r.Clone(r.Context())
	sub.Method = http.MethodGet
	sub.URL = t
	sub.RequestURI = t.RequestURI()
	sub.Body = http.NoBody
	sub.ContentLength = 0
	rec := &bufWriter{h: http.Header{}, code: http.StatusOK}
	mux.ServeHTTP(rec, sub)
	if rec.code != http.StatusOK {
		return nil
	}
	var body struct {
		Total *int64 `json:"total"`
	}
	if err := json.Unmarshal(rec.buf.Bytes(), &body); err != nil {
		return nil
	}
	return body.Total
}

// bufWriter 是只在内存里收下子请求响应的 ResponseWriter。
type bufWriter struct {
	h    http.Header
	code int
	buf  bytes.Buffer
	sent bool
}

func (b *bufWriter) Header() http.Header { return b.h }
func (b *bufWriter) WriteHeader(code int) {
	if !b.sent {
		b.code, b.sent = code, true
	}
}
func (b *bufWriter) Write(p []byte) (int, error) {
	b.sent = true
	return b.buf.Write(p)
}
