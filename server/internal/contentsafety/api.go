package contentsafety

import "time"

// 管理端接口约定（组 3 实现处理函数、组 4 写 web/src/api/admin/content-safety.ts；字段一律 snake_case，时间 RFC3339 UTC，
// 对外 ID 带前缀：命中 csh_、查看申请 csv_、用户 usr_、Key key_、项目 prj_、挂牌 lst_、员工 stf_、风控事件 rsk_）。
// 列表与详情只给元数据和标签代码，不给正文；正文只有 reveal 返回。全部只给 app.Operator（超管照常通过），财务看不到。
//
//	GET  /api/admin/content-hits                                   列表：?status=pending|confirmed|false_positive&direction=input|output
//	                                                               &from=&to=（RFC3339 或 YYYY-MM-DD）&q=（usr_… / key_… / 请求 ID / 手机号）
//	                                                               &hold=1（只看法律保全中）&page=&page_size= → httpx.List[HitItem]
//	GET  /api/admin/content-hits/{id}                              详情 → HitDetail
//	POST /api/admin/content-hits/{id}/view-requests                申请查看正文 ViewRequestBody → ViewRequest（同一人同一记录只能有一张待审批）
//	GET  /api/admin/content-hits/view-requests?status=pending      待审批的查看申请（审批人用；&reviewable=1 不含自己发起的）→ httpx.List[ViewRequest]
//	POST /api/admin/content-hits/view-requests/{id}/review         审批（审批人 ≠ 申请人，否则 403）ViewReviewBody → ViewRequest
//	POST /api/admin/content-hits/{id}/reveal                       查看正文 RevealBody → RevealResponse（申请人本人、已批准、未过期、未看过；
//	                                                               同一事务写 viewed_at 与审计 kms.decrypt；Cache-Control: no-store）
//	POST /api/admin/content-hits/{id}/review                       复核结论 ReviewBody → HitDetail（待复核才能提交，否则 409）
//	POST /api/admin/content-hits/{id}/hold                         设置 / 解除法律保全 HoldBody → HitDetail
//	POST /api/admin/content-hits/{id}/unlock-key                   解除这条记录关联 Key 的平台停用 UnlockKeyBody{note 必填} → HitDetail
//	                                                               （Key 仍是停用状态，由买家自己决定是否重新启用；审计 api_key.platform_unlock）
//
// 审计动作（audit.Write，ObjectType "content_hit" / "content_hit_view_request"，Before/After 只放状态与 ID，不放正文）：
// content_hit.view_request、content_hit.view_review、kms.decrypt、content_hit.review、content_hit.hold、content_hit.release。

// HitItem 是列表的一行（界面草图第 4 节：时间、用户、方向、模型、标签、处置、状态）。
type HitItem struct {
	ID            string    `json:"id"` // csh_…
	RequestID     string    `json:"request_id"`
	CreatedAt     time.Time `json:"created_at"`
	UserID        string    `json:"user_id"`    // usr_…
	UserLabel     string    `json:"user_label"` // 脱敏手机号或昵称（与其他后台列表同口径）
	Direction     string    `json:"direction"`  // input / output（DirectionCodes）
	Stage         string    `json:"stage"`      // input / output_body / stream_segment / stream_final（StageCodes）
	ModelCode     string    `json:"model_code"`
	Labels        []string  `json:"labels"`     // 服务商标签代码；前端按代码映射中文（未知代码原样显示）
	RiskLevel     string    `json:"risk_level"` // none / low / medium / high；可空串
	Action        string    `json:"action"`     // rejected / interrupted / withheld（ActionCodes）
	Status        string    `json:"status"`     // pending / confirmed / false_positive（StatusCodes）
	LegalHold     bool      `json:"legal_hold"` // 法律保全中（legal_hold_until 晚于现在）
	BodyAvailable bool      `json:"body_available"`
}

// HitDetail 是详情抽屉（元数据、标签与等级、该用户近 24 小时命中次数、查看申请；不含正文）。
type HitDetail struct {
	HitItem
	CallID       string `json:"call_id,omitempty"`
	APIKeyID     string `json:"api_key_id,omitempty"` // key_…
	APIKeyName   string `json:"api_key_name,omitempty"`
	APIKeyStatus string `json:"api_key_status,omitempty"` // active / disabled …（与 Key 管理同口径）
	// APIKeyPlatformLocked：这把 Key 被平台停用（内容安全确认违规或重复命中自动停用），买家不能自己重新启用；
	// 运营复核后用 POST /api/admin/content-hits/{id}/unlock-key 解除
	APIKeyPlatformLocked bool       `json:"api_key_platform_locked"`
	ProjectID            string     `json:"project_id,omitempty"` // prj_…
	ProjectName          string     `json:"project_name,omitempty"`
	ListingID            string     `json:"listing_id,omitempty"` // lst_…
	ListingShortCode     string     `json:"listing_short_code,omitempty"`
	SellerID             string     `json:"seller_id,omitempty"` // usr_…
	SellerLabel          string     `json:"seller_label,omitempty"`
	CallType             string     `json:"call_type"` // chat / messages / responses / embeddings / rerank
	IsStream             bool       `json:"is_stream"`
	Provider             string     `json:"provider"`
	ProviderRequestID    string     `json:"provider_request_id,omitempty"`
	Suggestion           string     `json:"suggestion"`
	ClientIP             string     `json:"client_ip,omitempty"`
	BodyChars            int        `json:"body_chars"`
	BodyTruncated        bool       `json:"body_truncated"`
	BodyPurgeAt          time.Time  `json:"body_purge_at"`            // 正文清除时间（「6 个月后清除：2027-05-21」）
	BodyPurgedAt         *time.Time `json:"body_purged_at,omitempty"` // 已清除时
	LegalHoldUntil       *time.Time `json:"legal_hold_until,omitempty"`
	HoldReason           string     `json:"hold_reason,omitempty"`
	HoldBy               string     `json:"hold_by,omitempty"` // 员工显示名
	ReviewedBy           string     `json:"reviewed_by,omitempty"`
	ReviewedAt           *time.Time `json:"reviewed_at,omitempty"`
	Note                 string     `json:"note,omitempty"`
	RiskEventID          string     `json:"risk_event_id,omitempty"` // rsk_…（重复命中升级的风控事件）
	// UserHits24h 是该用户截至现在、近 UserHitsWindowHours 小时（content_safety_repeat_window_hours，默认 24）的命中次数，
	// 按买家请求 ID 去重（与重复命中升级同口径）；字段名沿用旧名。RepeatMax 是升级阈值（content_safety_repeat_max）
	UserHits24h         int           `json:"user_hits_24h"`
	UserHitsWindowHours int           `json:"user_hits_window_hours"`
	RepeatMax           int           `json:"repeat_max"`
	ViewRequests        []ViewRequest `json:"view_requests"` // 本条的查看申请，新的在前
}

// ViewRequest 是一张查看正文申请。
type ViewRequest struct {
	ID          string     `json:"id"`     // csv_…
	HitID       string     `json:"hit_id"` // csh_…
	ApplicantID string     `json:"applicant_id"`
	Applicant   string     `json:"applicant"` // 员工显示名
	Reason      string     `json:"reason"`
	Status      string     `json:"status"` // pending / approved / rejected（ViewStatusCodes）
	ReviewerID  string     `json:"reviewer_id,omitempty"`
	Reviewer    string     `json:"reviewer,omitempty"`
	ReviewNote  string     `json:"review_note,omitempty"`
	ReviewedAt  *time.Time `json:"reviewed_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	ViewedAt    *time.Time `json:"viewed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	CanReview   bool       `json:"can_review"` // 当前员工可以审批（待审批且不是申请人）
	CanReveal   bool       `json:"can_reveal"` // 当前员工可以查看（申请人本人、已批准、未过期、未看过、正文未清除）
}

// ViewRequestBody 是申请查看正文。
type ViewRequestBody struct {
	Reason string `json:"reason"` // 1～500 字，必填
}

// ViewReviewBody 是审批查看申请。
type ViewReviewBody struct {
	Decision string `json:"decision"`       // approve / reject
	Note     string `json:"note,omitempty"` // 驳回时必填，≤ 500 字
}

// RevealBody 是查看正文（用哪一张已批准的申请）。
type RevealBody struct {
	ViewRequestID string `json:"view_request_id"` // csv_…
}

// RevealResponse 是解密后的正文（只此一次；前端不缓存、不写本地存储）。
type RevealResponse struct {
	Input         string    `json:"input"`
	Output        string    `json:"output"`
	BodyTruncated bool      `json:"body_truncated"`
	ViewedAt      time.Time `json:"viewed_at"`
}

// ReviewBody 是复核结论（参照 risk.ReviewEventOp）。
type ReviewBody struct {
	Status string   `json:"status"`        // confirmed（确认违规）/ false_positive（误判）
	Note   string   `json:"note"`          // 必填，1～500 字
	Ops    []string `json:"ops,omitempty"` // 快捷处置（同一事务）：disable_key（停用该 Key）、disable_user（冻结用户）；只在 confirmed 时允许
}

// 快捷处置代码（ReviewBody.Ops）。
const (
	OpDisableKey  = "disable_key"
	OpDisableUser = "disable_user"
)

// UnlockKeyBody 是解除 Key 的平台停用（note 必填，1～500 字，写复核结论）。
type UnlockKeyBody struct {
	Note string `json:"note"`
}

// HoldBody 是设置或解除法律保全。
type HoldBody struct {
	Until   *time.Time `json:"until,omitempty"` // 保全截止（晚于现在）；Release 为 true 时忽略
	Reason  string     `json:"reason"`          // 必填，1～500 字（如执法机关协查文号）
	Release bool       `json:"release,omitempty"`
}
