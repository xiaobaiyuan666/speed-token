// Package contentsafety 是内容安全命中记录：表读写、管理端接口（命中列表与详情、
// 两人审批查看正文、复核、法律保全）、正文 6 个月清除与元数据清理任务、重复命中升级 L3 风控事件。
//
// 分工（接口约定见同目录 CONTRACT.md）：
//   - 网关（internal/gateway safety.go）命中时组好 Hit、用 SealBody 加密正文，调 Store.Record 写一行（异步，不阻塞买家）。
//   - 正文只以 KMS 信封密文存在于 content_hits.body_enc（用途 crypto.PurposeContentHit）；不写 Redis、日志、audit_logs、
//     指标标签或任何明文列。api 进程只在两人审批通过后的查看接口里 OpenBody 解密，写 kms.decrypt 审计。
//   - 命中正文不作争议证据。
package contentsafety

import (
	"time"

	"speedtoken/server/internal/platform/moderation"
)

// 检查阶段（content_hits.stage）。
const (
	StageInput         int16 = 1 // 输入检查（转发前）
	StageOutputBody    int16 = 2 // 非流式输出（整段查完再返回）
	StageStreamSegment int16 = 3 // 流式分段（异步）
	StageStreamFinal   int16 = 4 // 流式结束前同步检查最后一段
)

// 处置（content_hits.action）。
const (
	ActionRejected    int16 = 1 // 拒绝转发（输入命中）
	ActionInterrupted int16 = 2 // 中断输出（流式命中，发 SSE 错误分片后断开上游）
	ActionWithheld    int16 = 3 // 拦截响应（非流式输出命中，返回 400）
)

// 复核状态（content_hits.status）。
const (
	StatusPending       int16 = 1 // 待复核
	StatusConfirmed     int16 = 2 // 确认违规
	StatusFalsePositive int16 = 3 // 误判
)

// 方向（content_hits.direction）与 moderation.Direction 同值：1 输入 2 输出。
const (
	DirectionInput  = int16(moderation.DirInput)
	DirectionOutput = int16(moderation.DirOutput)
)

// 接口里的字符串取值（JSON 一律用这些代码，界面文案见 *Labels）。
var (
	StageCodes     = map[int16]string{StageInput: "input", StageOutputBody: "output_body", StageStreamSegment: "stream_segment", StageStreamFinal: "stream_final"}
	ActionCodes    = map[int16]string{ActionRejected: "rejected", ActionInterrupted: "interrupted", ActionWithheld: "withheld"}
	StatusCodes    = map[int16]string{StatusPending: "pending", StatusConfirmed: "confirmed", StatusFalsePositive: "false_positive"}
	DirectionCodes = map[int16]string{DirectionInput: "input", DirectionOutput: "output"}
	// ViewStatusCodes 是查看申请状态（enum.ApprovalPending / Approved / Rejected）。
	ViewStatusCodes = map[int16]string{1: "pending", 2: "approved", 3: "rejected"}
)

// 界面文案（正式术语，00 界面标签规则；说明小字另写在前端）。
var (
	StageLabels      = map[int16]string{StageInput: "输入检查", StageOutputBody: "非流式输出", StageStreamSegment: "流式分段", StageStreamFinal: "流式结束前检查"}
	ActionLabels     = map[int16]string{ActionRejected: "拒绝转发", ActionInterrupted: "中断输出", ActionWithheld: "拦截响应"}
	StatusLabels     = map[int16]string{StatusPending: "待复核", StatusConfirmed: "确认违规", StatusFalsePositive: "误判"}
	DirectionLabels  = map[int16]string{DirectionInput: "输入", DirectionOutput: "输出"}
	ViewStatusLabels = map[int16]string{1: "待审批", 2: "已批准", 3: "已驳回"}
)

// Hit 是 content_hits 一行。网关写入时填「识别」「结论」「正文」「处置」四组；复核、保全、清除由运营与任务填。
// 零值的可空列写 NULL（APIKeyID、ProjectID、ListingID、SellerID 为 0，字符串为空）。
type Hit struct {
	// 识别
	ID        int64  // 0 时 Insert 用 ids.New() 生成；网关要先用它算 AAD 再加密正文，所以通常由网关先生成
	RequestID string // 买家可见的请求 ID（X-ST-Request-Id）
	CallID    string // 输出命中时那次尝试的 litellm_call_id；输入命中为空
	UserID    int64
	APIKeyID  int64
	ProjectID int64
	ModelCode string
	ListingID int64 // 输出命中时实际命中的挂牌；输入命中时只有「模型名@短码」才有
	SellerID  int64
	CallType  int16 // enum.Call*
	IsStream  bool

	// 结论（来自 moderation.Verdict，Labels 只有标签代码）
	Direction         int16 // DirectionInput / DirectionOutput
	Stage             int16 // Stage*
	Provider          string
	ProviderRequestID string
	Suggestion        string // block / mask / watch / pass
	Labels            []string
	RiskLevel         string // none / low / medium / high；空 = 服务商没给

	// 正文（已由 SealBody 加密打包；nil = 不留存正文）
	BodyEnc       []byte
	BodyChars     int
	BodyTruncated bool

	// 处置
	Action    int16 // Action*
	ClientIP  string
	CreatedAt time.Time // 零值时 Insert 填当前时间
	// BodyPurgeAt 零值时 Insert 按 retention.ContentHitBodyPurgeAt(CreatedAt) 填
	BodyPurgeAt  time.Time
	BodyPurgedAt *time.Time

	// 保全与复核（运营填；网关写入时都为零值）
	LegalHoldUntil *time.Time
	HoldReason     string
	HoldBy         int64
	Status         int16 // 0 按 StatusPending 写
	ReviewedBy     int64
	ReviewedAt     *time.Time
	Note           string
	RiskEventID    int64
}

// FromVerdict 把审核结论填进命中记录（Suggestion、Level、Labels、ProviderReqID）。
func (h *Hit) FromVerdict(provider string, v moderation.Verdict) {
	h.Provider, h.ProviderRequestID, h.Suggestion, h.RiskLevel = provider, v.ProviderReqID, v.Suggestion, v.Level
	h.Labels = append([]string(nil), v.Labels...)
	if h.Suggestion == "" {
		h.Suggestion = moderation.SuggestBlock
	}
}
