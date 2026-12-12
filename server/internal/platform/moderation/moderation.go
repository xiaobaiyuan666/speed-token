// Package moderation 是内容安全检查的接口、开发假实现与配置位。
//
// 网关（internal/gateway safety.go）在进程内调用 Checker：买家输入在转发前检查，模型输出边生成边检查。
// 审核分两层：第一层平台敏感词库（子包 moderation/keyword，始终开），第二层是这里的护栏（按次收费，
// content_safety_guard_mode 控制 off / sample / always；抽检与调用计数见 guard.go）。
// 正文只在内存里传给审核服务，不写 Redis、日志、指标标签或任何明文列；
// Redis 里只放已通过分片的 HMAC（ChunkKey），传给服务商的 accountId 是用户 ID 的 HMAC（AccountHash）。
//
// 实现：
//
//	Fake          开发与测试：不发请求，按特征串判定（见 Fake 注释），可计数
//	Unconfigured  没配护栏：一律 ErrNotConfigured（Deps.GuardConfigured=false，护栏模式只能是 off，网关不会调用它）
//	aliguard      阿里云 AI 安全护栏 MultiModalGuard（子包 moderation/aliguard，init 里 Register("aliyun", …)）
//
// 审核服务出错一律返回包装了 ErrUnavailable 的错误，调用方按 content_safety_fail_mode 决定拦截还是放行。
package moderation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"unicode/utf8"
)

// Direction 是检查方向。
type Direction int16

const (
	DirInput  Direction = 1 // 买家输入（服务 query_security_check）
	DirOutput Direction = 2 // 模型输出（服务 response_security_check）
)

// String 返回指标与日志用的方向名（input / output）。
func (d Direction) String() string {
	switch d {
	case DirInput:
		return "input"
	case DirOutput:
		return "output"
	}
	return "unknown"
}

// 审核建议（MultiModalGuard Data.Suggestion，优先级 block > mask > watch > pass）。只有 block 算命中（Verdict.Hit）。
const (
	SuggestPass  = "pass"
	SuggestWatch = "watch"
	SuggestMask  = "mask"
	SuggestBlock = "block"
)

// 风险等级（Detail[].Level / Result[].Level）。
const (
	LevelNone   = "none"
	LevelLow    = "low"
	LevelMedium = "medium"
	LevelHigh   = "high"
)

// MaxChunkRunes 是单次送检的文本上限（MultiModalGuard content 不超过 2000 字符）。
const MaxChunkRunes = 2000

// Req 是一次检查请求。Text 不超过 MaxChunkRunes 个字符（长文本先用 Chunk 切开，或用 CheckAll）。
type Req struct {
	Direction   Direction
	Text        string // 待审文本（明文，只在内存里）
	ChatID      string // 一轮交互的标识（网关传买家可见的请求 ID）；流式输出必填
	SessionID   string // 同一回答的多个分片归为一组（网关传 请求 ID + "." + 选项序号）
	Done        bool   // 流式输出的最后一片
	AccountHash string // 用户 ID 的 HMAC（AccountHash），不传明文用户 ID
}

// Verdict 是检查结论。Labels 只放服务商的标签代码（如 contraband、sexual），不放命中词与原文。
type Verdict struct {
	Hit           bool     `json:"hit"`        // Suggestion == block
	Suggestion    string   `json:"suggestion"` // pass / watch / mask / block
	Level         string   `json:"level"`      // none / low / medium / high；服务商没给时为空
	Labels        []string `json:"labels"`
	ProviderReqID string   `json:"provider_request_id"` // 服务商 RequestId（排障、对账）
}

// Checker 是内容安全检查服务。Check 返回 error 时 Verdict 无意义；服务不可用类错误都包装 ErrUnavailable。
type Checker interface {
	Name() string // 服务商名，写 content_hits.provider（fake / unconfigured / aliyun）
	Check(ctx context.Context, req Req) (Verdict, error)
}

var (
	// ErrUnavailable 表示审核服务不可用（未配置、超时、限流、服务商出错）。调用方按失败策略处理。
	ErrUnavailable = errors.New("moderation: 内容安全检查服务不可用")
	// ErrNotConfigured 表示没有配置审核服务。
	ErrNotConfigured = fmt.Errorf("%w：未配置审核服务（ST_MODERATION_PROVIDER）", ErrUnavailable)
	// ErrTimeout 表示审核服务超时（含 ctx 到期；服务商 581）。
	ErrTimeout = fmt.Errorf("%w：审核服务超时", ErrUnavailable)
	// ErrRateLimited 表示审核服务限流（服务商 588，或平台全局限流 content_safety_qps_limit 拿不到令牌）。
	ErrRateLimited = fmt.Errorf("%w：审核服务限流", ErrUnavailable)
	// ErrTooLong 是调用方的错误：单次文本超过 MaxChunkRunes（不包装 ErrUnavailable，测试里能直接看出没切片）。
	ErrTooLong = fmt.Errorf("moderation: 单次送检文本超过 %d 字", MaxChunkRunes)
)

// IsUnavailable 判断 err 是否属于「服务不可用」（按失败策略处理的那一类）。
func IsUnavailable(err error) bool { return errors.Is(err, ErrUnavailable) }

// Unconfigured 是没配审核服务时的占位：不发请求，一律 ErrNotConfigured。
type Unconfigured struct{}

// Name 实现 Checker。
func (Unconfigured) Name() string { return "unconfigured" }

// Check 实现 Checker。
func (Unconfigured) Check(context.Context, Req) (Verdict, error) { return Verdict{}, ErrNotConfigured }

// ---- 分片与合并 ----

// Chunk 按字符（rune）把 text 切成不超过 max 个字符的片段；max <= 0 或超过 MaxChunkRunes 时按 MaxChunkRunes。
// 空串返回 nil。非法 UTF-8 字节按单个字符计（与 utf8.DecodeRuneInString 一致），切点不会落在多字节字符中间。
func Chunk(text string, max int) []string {
	if max <= 0 || max > MaxChunkRunes {
		max = MaxChunkRunes
	}
	if text == "" {
		return nil
	}
	var out []string
	for len(text) > 0 {
		n, cut := 0, 0
		for cut < len(text) && n < max {
			_, size := utf8.DecodeRuneInString(text[cut:])
			cut += size
			n++
		}
		out = append(out, text[:cut])
		text = text[cut:]
	}
	return out
}

func suggestionRank(s string) int {
	switch s {
	case SuggestBlock:
		return 4
	case SuggestMask:
		return 3
	case SuggestWatch:
		return 2
	case SuggestPass:
		return 1
	}
	return 0
}

func levelRank(s string) int {
	switch s {
	case LevelHigh:
		return 4
	case LevelMedium:
		return 3
	case LevelLow:
		return 2
	case LevelNone:
		return 1
	}
	return 0
}

// MoreSevere 判断 a 是否比 b 更严重：先比建议（block > mask > watch > pass），再比等级（high > medium > low > none）。
func MoreSevere(a, b Verdict) bool {
	if ra, rb := suggestionRank(a.Suggestion), suggestionRank(b.Suggestion); ra != rb {
		return ra > rb
	}
	return levelRank(a.Level) > levelRank(b.Level)
}

// Merge 合并多个分片的结论：取最严重的一个（其 Suggestion、Level、ProviderReqID），Labels 取全部命中分片
// （Suggestion 不是 pass 的）的并集，去重排序。没有输入时返回 pass。
func Merge(vs ...Verdict) Verdict {
	out := Verdict{Suggestion: SuggestPass}
	if len(vs) == 0 {
		return out
	}
	worst := vs[0]
	var labels []string
	for _, v := range vs {
		if MoreSevere(v, worst) {
			worst = v
		}
		if v.Suggestion != SuggestPass && v.Suggestion != "" {
			labels = append(labels, v.Labels...)
		}
	}
	slices.Sort(labels)
	out = worst
	out.Labels = slices.Compact(labels)
	if out.Labels == nil {
		out.Labels = []string{}
	}
	out.Hit = out.Suggestion == SuggestBlock
	return out
}

// CheckAll 把 req.Text 按 MaxChunkRunes 切片后逐片检查、合并结论；遇到命中立即停止（后面的不再花钱）。
// 任一分片出错返回该错误（调用方按失败策略处理）。空文本直接返回 pass、不调用服务。
// 流式输出的分段检查由网关自己切段（带重叠），不走这里。
func CheckAll(ctx context.Context, c Checker, req Req) (Verdict, error) {
	parts := Chunk(req.Text, MaxChunkRunes)
	vs := make([]Verdict, 0, len(parts))
	for _, p := range parts {
		r := req
		r.Text = p
		v, err := c.Check(ctx, r)
		if err != nil {
			return Verdict{}, err
		}
		vs = append(vs, v)
		if v.Hit {
			break
		}
	}
	return Merge(vs...), nil
}

// ---- HMAC ----

// Keyer 是带密钥的 HMAC（*crypto.Hasher 实现，密钥 ST_HASH_PEPPER；app.Deps.Hasher）。
type Keyer interface {
	MAC(kind string, value []byte) string
}

// ChunkKey 返回已通过分片的缓存键材料：HMAC(pepper, 方向 + 分片)，64 位十六进制（Redis 里只有它，没有正文）。
// 网关拼成 redisx.Key("cs", "ok", ChunkKey(...)) 存 24 小时。
func ChunkKey(k Keyer, d Direction, chunk string) string {
	return k.MAC("moderation_chunk:"+strconv.Itoa(int(d)), []byte(chunk))
}

// AccountHash 返回传给服务商的 accountId：用户 ID 的 HMAC 前 32 位十六进制（不传明文用户 ID）。
// userID 为 0 返回空串（不传）。
func AccountHash(k Keyer, userID int64) string {
	if userID == 0 {
		return ""
	}
	return k.MAC("moderation_account", []byte(strconv.FormatInt(userID, 10)))[:32]
}
