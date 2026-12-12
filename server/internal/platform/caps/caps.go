// Package caps 是挂牌能力声明与核实的取值和状态转换。
//
// listings.cap_tools / cap_vision / cap_json（迁移 20261122000001）取值：
//
//	0 未声明（未核实）  1 已声明、待核实  2 已核实支持  3 已核实不支持
//
// 卖家的声明本身另存在 declared_tools / declared_vision / declared_json（迁移 20261122000201），
// 验真复测据此判定「声明了却不支持」（功能声明组失败）与「未声明、实测不支持」（只记 3，不判失败）。
package caps

import (
	"fmt"
	"time"
)

// 能力状态取值。
const (
	None        int16 = 0 // 未声明（未核实）
	Declared    int16 = 1 // 已声明、待核实
	Supported   int16 = 2 // 已核实支持
	Unsupported int16 = 3 // 已核实不支持
)

// 能力名（对外 JSON 键、验真指标键）。
const (
	Tools  = "tools"
	Vision = "vision"
	JSON   = "json"
)

// Names 是固定展示顺序。
var Names = []string{Tools, Vision, JSON}

// Code 返回取值的英文码（对外 DTO）：none / declared / supported / unsupported。
func Code(v int16) string {
	switch v {
	case Declared:
		return "declared"
	case Supported:
		return "supported"
	case Unsupported:
		return "unsupported"
	}
	return "none"
}

// OnDeclare 是卖家改声明后的取值：
//   - 声明且当前未声明 → 1（待核实）；已核实的 2、3 保持（3 要等卖家修好上游后重新验真才会改写）
//   - 取消声明且当前是 1 → 0；已核实的 2、3 保持（实测结论与声明无关）
func OnDeclare(cur int16, declared bool) int16 {
	switch {
	case declared && cur == None:
		return Declared
	case !declared && cur == Declared:
		return None
	}
	return cur
}

// OnVerify 是验真实测后的取值：measured 为 nil 表示本次没测出结论（预算、通道、前置失败），保持原值。
func OnVerify(cur int16, measured *bool) int16 {
	if measured == nil {
		return cur
	}
	if *measured {
		return Supported
	}
	return Unsupported
}

// Decl 是卖家对一个挂牌的能力与承诺声明。数值为 nil 表示未承诺。
type Decl struct {
	Tools      bool `json:"tools"`
	Vision     bool `json:"vision"`
	JSON       bool `json:"json_mode"`
	ContextLen *int `json:"context_length"`
	MaxOutput  *int `json:"max_output"`
	TTFTP50MS  *int `json:"ttft_p50_ms"`
}

// 声明数值的合法范围。
const (
	MaxContextLen = 10_000_000
	MaxMaxOutput  = 1_000_000
	MaxTTFTMS     = 600_000
)

// Validate 检查数值声明；catalogCtx 是目录模型的上下文长度（nil = 目录未写，不比较）；embed 为真时（向量、重排）
// 不接受工具、图片、JSON 模式、最大输出与首字延迟（这两类模型没有生成输出）。返回给卖家看的中文原因。
func (d Decl) Validate(catalogCtx *int, embed bool) error {
	if embed && (d.Tools || d.Vision || d.JSON || d.MaxOutput != nil || d.TTFTP50MS != nil) {
		return fmt.Errorf("向量、重排模型只能声明上下文长度")
	}
	if d.ContextLen != nil {
		if *d.ContextLen < 1 || *d.ContextLen > MaxContextLen {
			return fmt.Errorf("上下文长度须在 1～%d token 之间", MaxContextLen)
		}
		if catalogCtx != nil && *catalogCtx > 0 && *d.ContextLen > *catalogCtx {
			return fmt.Errorf("上下文长度不能超过模型目录的 %d token", *catalogCtx)
		}
	}
	if d.MaxOutput != nil {
		if *d.MaxOutput < 1 || *d.MaxOutput > MaxMaxOutput {
			return fmt.Errorf("最大输出须在 1～%d token 之间", MaxMaxOutput)
		}
		if d.ContextLen != nil && *d.MaxOutput > *d.ContextLen {
			return fmt.Errorf("最大输出不能超过声明的上下文长度")
		}
	}
	if d.TTFTP50MS != nil && (*d.TTFTP50MS < 1 || *d.TTFTP50MS > MaxTTFTMS) {
		return fmt.Errorf("目标首字延迟须在 1～%d 毫秒之间", MaxTTFTMS)
	}
	return nil
}

// Promise 是可信报告与报价里「承诺 vs 实测」的一项（毫秒或 token）。
type Promise struct {
	Declared *int64 `json:"declared"`
	Measured *int64 `json:"measured"`
	// Status：met 达成 / missed 未达成 / unknown 无实测或无承诺
	Status string `json:"status"`
}

// TTFTPromise 比较目标首字延迟 P50 与实测 P50：实测 ≤ 承诺为达成（延迟越低越好）。
func TTFTPromise(declared, measured *int64) Promise {
	p := Promise{Declared: declared, Measured: measured, Status: "unknown"}
	if declared == nil || measured == nil {
		return p
	}
	if *measured <= *declared {
		p.Status = "met"
	} else {
		p.Status = "missed"
	}
	return p
}

// Cols 是读能力声明与核实结果的列（表别名 l = listings），与 Raw.Dest 一一对应。
const Cols = `l.cap_tools, l.cap_vision, l.cap_json, l.declared_tools, l.declared_vision, l.declared_json,
	l.declared_context_len, l.declared_max_output, l.declared_ttft_p50_ms, l.caps_verified_at`

// Raw 是 Cols 的扫描结果。
type Raw struct {
	Tools, Vision, JSON              int16
	DeclTools, DeclVision, DeclJSON  bool
	ContextLen, MaxOutput, TTFTP50MS *int
	VerifiedAt                       *time.Time
}

// Dest 返回 Scan 的目标（顺序同 Cols）。
func (r *Raw) Dest() []any {
	return []any{&r.Tools, &r.Vision, &r.JSON, &r.DeclTools, &r.DeclVision, &r.DeclJSON,
		&r.ContextLen, &r.MaxOutput, &r.TTFTP50MS, &r.VerifiedAt}
}

// View 是对外的能力展示（卖家挂牌 DTO、报价、可信报告共用）。
type View struct {
	// 核实状态：none 未声明 / declared 声明待核实 / supported 核实支持 / unsupported 核实不支持
	Tools  string `json:"tools"`
	Vision string `json:"vision"`
	JSON   string `json:"json_mode"`
	// 卖家的声明（勾选）本身
	Declared   Decl       `json:"declared"`
	VerifiedAt *time.Time `json:"verified_at"`
}

// View 转成对外展示。
func (r Raw) View() View {
	return View{Tools: Code(r.Tools), Vision: Code(r.Vision), JSON: Code(r.JSON),
		Declared:   Decl{Tools: r.DeclTools, Vision: r.DeclVision, JSON: r.DeclJSON, ContextLen: r.ContextLen, MaxOutput: r.MaxOutput, TTFTP50MS: r.TTFTP50MS},
		VerifiedAt: r.VerifiedAt}
}
