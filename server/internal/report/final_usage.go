package report

// 网关同一请求的重试共用开始时间，可能跨模型和挂牌。跨批入账时，先落库的失败
// 不一定被标为中间尝试。与账单查询一致，优先保留已计费记录，再按结束时间取末次结果。
// 在筛模型和挂牌前去重，不用可重复的买家追踪号。
const finalUsageKey = `u.user_id, COALESCE(NULLIF(u.base_request_id,''), u.litellm_call_id)`
const finalUsageOrder = finalUsageKey + `, (u.billing_state = 1) DESC, COALESCE(u.ended_at,u.request_time) DESC, u.id DESC`
