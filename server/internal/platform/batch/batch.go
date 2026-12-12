// Package batch 是管理端低风险批量操作的公共写法。
//
// 约定：
//   - 请求体 {ids: [...], note: "..."}，一次最多 MaxItems（50）条，id 不能重复；
//   - 逐条各自一个事务处理，各业务包原有的单条检查（状态、四眼、回避）一条不少，审计照单条写（每笔记处理人）；
//   - 一条失败不影响其他条，响应逐条给结果：{items: [{id, ok, code, message}], ok, failed}；
//   - 有不允许批量的条件（超线、需两人复核的通过等）由调用方先整体校验，命中就整批拒绝（400），不做部分批量。
//
// 系统不能算双人复核里的一个人（第 2 节第 10 条）：批量只替员工省点击，每条的处理人都是当前员工。
package batch

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"speedtoken/server/internal/platform/httpx"
)

// MaxItems 是一次批量最多处理的条数。
const MaxItems = 50

// Body 是批量请求体。
type Body struct {
	IDs  []string `json:"ids"`
	Note string   `json:"note"`
	// Confirm 是资金类批量的二次确认：前端显示合计金额后带回同一个合计（微元），与后端现算的不一致就拒绝（列表在确认期间变了）。
	ConfirmTotal *int64 `json:"confirm_total_micros,omitempty"`
}

// Item 是一条的处理结果。
type Item struct {
	ID      string `json:"id"`
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// Result 是批量处理结果。
type Result struct {
	Items  []Item `json:"items"`
	OK     int    `json:"ok"`
	Failed int    `json:"failed"`
}

// Read 读请求体并做通用校验：1～MaxItems 条、不重复；note 去空白后不超过 maxNote 字（minNote > 0 时必填至少这么多字）。
func Read(w http.ResponseWriter, r *http.Request, minNote, maxNote int) (*Body, error) {
	var b Body
	if err := httpx.ReadJSON(w, r, &b, 64<<10); err != nil {
		return nil, err
	}
	if len(b.IDs) == 0 {
		return nil, httpx.BadRequest("请至少选择一条")
	}
	if len(b.IDs) > MaxItems {
		return nil, httpx.BadRequest("一次最多批量处理 50 条")
	}
	seen := map[string]bool{}
	for i, id := range b.IDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return nil, httpx.BadRequest("ids 里有空值或重复")
		}
		seen[id] = true
		b.IDs[i] = id
	}
	b.Note = strings.TrimSpace(b.Note)
	n := utf8.RuneCountInString(b.Note)
	if minNote > 0 && n < minNote {
		return nil, httpx.BadRequest("请填写说明（至少 " + strconv.Itoa(minNote) + " 个字）")
	}
	if maxNote > 0 && n > maxNote {
		return nil, httpx.BadRequest("说明不超过 " + strconv.Itoa(maxNote) + " 字")
	}
	return &b, nil
}

// Run 逐条调用 fn，收集结果。fn 返回的业务错误按错误码和中文说明写进结果；非业务错误统一写「服务内部错误」（原因不外露）。
func Run(ctx context.Context, idList []string, fn func(ctx context.Context, id string) error) Result {
	out := Result{Items: make([]Item, 0, len(idList))}
	for _, id := range idList {
		if err := ctx.Err(); err != nil {
			out.Items = append(out.Items, Item{ID: id, Code: string(httpx.CodeUnavailable), Message: "请求已取消，这条没有处理"})
			out.Failed++
			continue
		}
		if err := fn(ctx, id); err != nil {
			e := httpx.AsError(err)
			out.Items = append(out.Items, Item{ID: id, Code: string(e.Code), Message: e.Message})
			out.Failed++
			continue
		}
		out.Items = append(out.Items, Item{ID: id, OK: true})
		out.OK++
	}
	return out
}
