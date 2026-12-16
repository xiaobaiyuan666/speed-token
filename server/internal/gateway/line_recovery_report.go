package gateway

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 运营只读共享状态，不触发网关选路、续期或占用恢复名额。
// 最近 60 个分钟桶含当前分钟。事件按发生时点统计，与此刻在售的线路列表分开。
type recoverySummary struct {
	AsOf   time.Time        `json:"as_of"`
	From   time.Time        `json:"from"`
	Events map[string]int64 `json:"events"`
	Items  []recoveryLine   `json:"items"`
}

type recoveryLine struct {
	Listing string     `json:"listing_id"`
	Model   string     `json:"model_code"`
	Short   string     `json:"short_code"`
	Call    string     `json:"call_type"`
	Stream  bool       `json:"stream"`
	Stage   string     `json:"stage"`
	Until   *time.Time `json:"until,omitempty"`
}

var recoveryIndex = redis.NewScript(`
local now=redis.call("time")
local rows=redis.call("zrange",KEYS[1],0,tonumber(ARGV[1])-1)
table.insert(rows,now[1]*1000000+now[2])
return rows`)

func recoveryKey(raw string) (lineKey, bool) {
	tail, ok := strings.CutPrefix(raw, redisx.Key("gw", "{lines-v1}", ""))
	if !ok {
		return lineKey{}, false
	}
	parts := strings.Split(tail, ":")
	if len(parts) != 3 {
		return lineKey{}, false
	}
	id, e1 := strconv.ParseInt(parts[0], 10, 64)
	ct, e2 := strconv.ParseInt(parts[1], 10, 16)
	stream, e3 := strconv.ParseBool(parts[2])
	key := lineKey{id: id, callType: int16(ct), stream: stream}
	return key, e1 == nil && e2 == nil && e3 == nil && id > 0 && key.redisKey() == raw &&
		(enum.CallType(ct).Valid() || enum.IsEmbedLike(key.callType))
}

func observedLine(k lineKey, s *lineState, at time.Time) (recoveryLine, bool) {
	if s == nil || !at.Before(s.expires) {
		return recoveryLine{}, false
	}
	line := recoveryLine{Listing: ids.Format(ids.Listing, k.id), Stream: k.stream}
	switch k.callType {
	case enum.CallEmbeddings:
		line.Call = "embeddings"
	case enum.CallRerank:
		line.Call = "rerank"
	default:
		line.Call = enum.CallType(k.callType).Code()
	}
	switch {
	case at.Before(s.until):
		line.Stage = "cooling"
		if s.probing {
			line.Stage = "trial"
		}
		line.Until = &s.until
	case !s.until.IsZero():
		line.Stage = "due"
	case s.delay > 0 && at.Before(s.window):
		line.Stage = "probation"
		line.Until = &s.window
	default:
		return recoveryLine{}, false
	}
	return line, true
}

func (g *Gateway) recoveryReport(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "private, no-store")
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	if ss.Role != enum.RoleOperator && ss.Role != enum.RoleSuper {
		return httpx.E(httpx.CodeForbidden, "仅运营和超级管理员可查看线路恢复")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	out, byListing, err := g.readRecovery(ctx)
	if err != nil {
		return httpx.E(httpx.CodeUnavailable, "暂时无法读取网关共享状态，请稍后刷新")
	}
	if len(byListing) > 0 {
		lids := make([]int64, 0, len(byListing))
		for id := range byListing {
			lids = append(lids, id)
		}
		rows, err := g.db.Query(ctx, `SELECT id,model_code,short_code FROM listings
   WHERE id=ANY($1) AND status=$2 ORDER BY model_code,short_code,id`, lids, enum.ListingListed)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var model, short string
			if err := rows.Scan(&id, &model, &short); err != nil {
				return err
			}
			for _, line := range byListing[id] {
				line.Model, line.Short = model, short
				out.Items = append(out.Items, line)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		order := map[string]int{"cooling": 0, "trial": 1, "due": 2, "probation": 3}
		sort.SliceStable(out.Items, func(i, j int) bool { return order[out.Items[i].Stage] < order[out.Items[j].Stage] })
	}
	httpx.OK(w, out)
	return nil
}

func (g *Gateway) readRecovery(ctx context.Context) (out recoverySummary, byListing map[int64][]recoveryLine, err error) {
	if g.rdb == nil {
		return out, nil, fmt.Errorf("no shared state")
	}
	rows, err := recoveryIndex.Run(ctx, g.rdb, []string{redisx.Key("gw", "{lines-v1}", "index")}, lineStateLimit).Slice()
	if err != nil || len(rows) == 0 {
		return out, nil, fmt.Errorf("cannot read recovery index")
	}
	stamp, ok := rows[len(rows)-1].(int64)
	if !ok {
		return out, nil, fmt.Errorf("invalid shared timestamp")
	}
	at := time.UnixMicro(stamp).UTC()
	from := at.Truncate(time.Minute).Add(-59 * time.Minute)
	out = recoverySummary{AsOf: at, From: from, Events: map[string]int64{}, Items: []recoveryLine{}}
	keys := make([]string, 0, len(rows)-1)
	lines := make([]lineKey, 0, len(rows)-1)
	for _, item := range rows[:len(rows)-1] {
		raw, _ := item.(string)
		if key, valid := recoveryKey(raw); valid {
			keys = append(keys, raw)
			lines = append(lines, key)
		}
	}
	pipe := g.rdb.Pipeline()
	var states *redis.SliceCmd
	if len(keys) > 0 {
		states = pipe.MGet(ctx, keys...)
	}
	buckets := make([]*redis.MapStringStringCmd, 60)
	for i := range buckets {
		k := redisx.Key("gw", "{lines-v1}", "outcome", strconv.FormatInt(from.Unix()/60+int64(i), 10))
		buckets[i] = pipe.HGetAll(ctx, k)
	}
	if _, err = pipe.Exec(ctx); err != nil {
		return out, nil, err
	}
	for _, bucket := range buckets {
		counts := bucket.Val()
		for _, kind := range []string{"open", "limited", "trial", "trial_success", "trial_failed", "trial_released", "relapse", "recovered", "reopen"} {
			if value, exists := counts[kind]; exists {
				count, e := strconv.ParseInt(value, 10, 64)
				if e != nil || count < 0 || count > 1<<45 {
					return out, nil, fmt.Errorf("invalid recovery counter")
				}
				out.Events[kind] += count
			}
		}
	}
	byListing = make(map[int64][]recoveryLine)
	if states != nil {
		for i, raw := range states.Val() {
			text, _ := raw.(string)
			k := lines[i]
			if line, ok := observedLine(k, decodeLine(text), at); ok {
				byListing[k.id] = append(byListing[k.id], line)
			}
		}
	}
	return out, byListing, nil
}
