package gateway

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// GET /v1/models：业务层直接返回，不转发。只列 Key 可用范围内、当前有在售挂牌的目录模型，
// 不含只有本人挂牌的模型。带 anthropic-version 请求头时按 Anthropic 的 /v1/models 外形返回。
func (g *Gateway) listModels(w http.ResponseWriter, r *http.Request) {
	reqID := httpx.RequestID(r.Context())
	anth := r.Header.Get("anthropic-version") != ""
	st := styleOpenAI
	if anth {
		st = styleAnthropic
	}
	c, e := g.authenticate(r.Context(), extractKey(r, true))
	if e != nil {
		writeErr(w, st, e, reqID)
		return
	}
	g.touchKey(c.KeyID)
	sn, e := g.snapshot(r.Context())
	if e != nil {
		writeErr(w, st, e, reqID)
		return
	}
	sn, err := sn.quoted(r.Context(), g.db, g.now())
	if err != nil {
		writeErr(w, st, errUnavailable, reqID)
		return
	}
	var codes []string
	for code, ls := range sn.byModel {
		if !c.allows(code) {
			continue
		}
		for _, l := range ls {
			if !l.OwnedBy(c.UserID) && !l.Blocked {
				codes = append(codes, code)
				break
			}
		}
	}
	sort.Strings(codes)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if anth {
		type item struct {
			Type        string `json:"type"`
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			CreatedAt   string `json:"created_at"`
		}
		data := make([]item, 0, len(codes))
		for _, code := range codes {
			m := sn.models[code]
			data = append(data, item{Type: "model", ID: code, DisplayName: m.DisplayName, CreatedAt: m.CreatedAt.UTC().Format("2006-01-02T15:04:05Z")})
		}
		var first, last *string
		if len(codes) > 0 {
			first, last = &codes[0], &codes[len(codes)-1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "has_more": false, "first_id": first, "last_id": last})
		return
	}
	type item struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]item, 0, len(codes))
	for _, code := range codes {
		m := sn.models[code]
		data = append(data, item{ID: code, Object: "model", Created: m.CreatedAt.Unix(), OwnedBy: m.Vendor})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// POST /v1/messages/count_tokens：网关用平台计数器本地应答，不转发、不计费、不进行情统计。
func (g *Gateway) countTokens(w http.ResponseWriter, r *http.Request) {
	reqID := httpx.RequestID(r.Context())
	c, e := g.authenticate(r.Context(), extractKey(r, true))
	if e != nil {
		writeErr(w, styleAnthropic, e, reqID)
		return
	}
	g.touchKey(c.KeyID)
	x := &exchange{g: g, w: w, r: r, ctx: r.Context(), ct: enum.CallMessages, st: styleAnthropic, reqID: reqID, c: nil}
	if e := x.readBody(); e != nil {
		writeErr(w, styleAnthropic, e, reqID)
		return
	}
	sn, e := g.snapshot(r.Context())
	if e != nil {
		writeErr(w, styleAnthropic, e, reqID)
		return
	}
	x.sn = sn
	if e := x.resolveModel(); e != nil {
		writeErr(w, styleAnthropic, e, reqID)
		return
	}
	if !c.allows(x.model.Code) {
		writeErr(w, styleAnthropic, c.modelErr(x.model.Code), reqID)
		return
	}
	if x.pinned != nil && x.pinned.OwnedBy(c.UserID) {
		writeErr(w, styleAnthropic, errSelfListing, reqID)
		return
	}
	cnt := newInputCounter(x.model.Coef)
	countMessagesInput(cnt, x.body)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": cnt.Tokens()})
}

// notWhitelisted 是 /v1/* 下未放行的路径（「只放行列出的」）：一律 404，不转发。
func (g *Gateway) notWhitelisted(w http.ResponseWriter, r *http.Request) {
	st := styleOpenAI
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		st = styleAnthropic
	}
	countRejected(errNotFoundPath)
	writeErr(w, st, errNotFoundPath, httpx.RequestID(r.Context()))
}
