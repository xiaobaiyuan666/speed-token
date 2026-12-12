package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 本包新增的对外 ID 前缀（待复核单）。ids.go 尚未登记，见 README「跨模块需求」。
const (
	kindSettingChange       ids.Kind = "stc"
	kindSellerProfileChange ids.Kind = "spc"
)

// Hooks 是用户管理需要的其他模块能力。对方模块导出函数后在 newHandler 里接上（README「跨模块需求」）；
// 为 nil 时本包只做自己能做的部分，并在响应和审计里如实标出「未执行」。
type Hooks struct {
	// PauseSellerListings 把卖家全部 LISTED 挂牌置为 PAUSED（先进网关拦截名单、再入队 deployment.block），
	// reason 为 enum.PauseSellerFrozen 或 enum.PauseAccountDisabled；与调用方同一事务。返回暂停的条数。由 asset 提供。
	PauseSellerListings func(ctx context.Context, tx pgx.Tx, sellerID int64, reason string) (int, error)
}

type handler struct {
	d        *app.Deps
	skipTOTP bool
	now      func() time.Time
	hooks    Hooks
	probe    *probeCache // 引擎探活结果短缓存（engine.go）
}

func newHandler(d *app.Deps) *handler {
	h := &handler{d: d, skipTOTP: devSkipTOTP(d), now: time.Now, probe: &probeCache{}}
	// 集成修复：接上 asset 导出的按卖家暂停（README「跨模块需求」admin → asset）
	h.hooks.PauseSellerListings = func(ctx context.Context, tx pgx.Tx, sellerID int64, reason string) (int, error) {
		return asset.PauseSellerListings(ctx, tx, sellerID, reason)
	}
	if d.Clock != nil {
		h.now = d.Clock.Now
	}
	return h
}

func handle(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
	return httpx.Handle(f)
}

// staffOf 返回当前后台会话（Admin 路由保证非空）。
func staffOf(r *http.Request) *auth.Session { return auth.StaffSession(r.Context()) }

func staffRef(id int64) *string {
	if id == 0 {
		return nil
	}
	s := ids.Format(ids.Staff, id)
	return &s
}

// cleanReason 校验「必填原因」：去首尾空白后 1–500 字。
func cleanReason(s, field string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", httpx.BadRequest(field + "必填")
	}
	if utf8.RuneCountInString(s) > 500 {
		return "", httpx.BadRequest(field + "不能超过 500 字")
	}
	return s, nil
}

// parseEnumQuery 解析查询参数里的英文码；空串返回 ok=false。
func parseEnumQuery(r *http.Request, name string, parse func(string) (int16, error)) (int16, bool, error) {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		return 0, false, nil
	}
	n, err := parse(v)
	if err != nil {
		return 0, false, httpx.BadRequest(name + " 取值不对：" + v)
	}
	return n, true, nil
}

// parseTimeQuery 解析 RFC3339 时间参数。
func parseTimeQuery(r *http.Request, name string) (*time.Time, error) {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, httpx.BadRequest(name + " 必须是 RFC3339 时间")
	}
	t = t.UTC()
	return &t, nil
}

// sqlArgs 拼接 WHERE 条件的小工具。
type sqlArgs struct {
	conds []string
	args  []any
}

func (s *sqlArgs) add(cond string, v ...any) {
	// cond 里用 ? 占位，按顺序替换为 $n
	for _, a := range v {
		s.args = append(s.args, a)
		cond = strings.Replace(cond, "?", "$"+itoa(len(s.args)), 1)
	}
	s.conds = append(s.conds, cond)
}

func (s *sqlArgs) where() string {
	if len(s.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(s.conds, " AND ")
}

// next 返回下一个占位符序号并登记参数（LIMIT / OFFSET 用）。
func (s *sqlArgs) next(v any) string {
	s.args = append(s.args, v)
	return "$" + itoa(len(s.args))
}

func itoa(n int) string { return strconv.Itoa(n) }

// rawOrNull 把库里的 JSONB 转成 json.RawMessage；空值编码为 null。
func rawOrNull(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("null")
	}
	return json.RawMessage(b)
}

// actorRef 把审计里的操作者转成对外 ID。
func actorRef(actorType int16, actorID *int64) *string {
	if actorID == nil {
		return nil
	}
	var s string
	switch actorType {
	case enum.ActorStaff:
		s = ids.Format(ids.Staff, *actorID)
	case enum.ActorUser:
		s = ids.Format(ids.User, *actorID)
	default:
		return nil
	}
	return &s
}

// utc 把从库里读出的时间转成 UTC（pgx 按进程本地时区返回 timestamptz；JSON 约定输出带 Z 的 UTC）。
func utc(ts ...*time.Time) {
	for _, t := range ts {
		if t != nil {
			*t = t.UTC()
		}
	}
}

// utcp 同 utc，作用于可空时间。
func utcp(ps ...**time.Time) {
	for _, p := range ps {
		if p != nil && *p != nil {
			v := (*p).UTC()
			*p = &v
		}
	}
}
