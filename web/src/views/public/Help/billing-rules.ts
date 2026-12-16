/**
 * 帮助中心《计费细则》的内容。
 * 每一行都按代码实际行为写（server/var/billing-rules-facts.md 逐条标了代码位置：billing/ingest.go、meter.go、poll.go、process.go，gateway/proxy.go、counter.go）。
 * 不写代码里没有的承诺：例如不能笼统写「偏差超 5% 以平台计数为准」，只有开启了计量改判的模型才按平台计数计费。
 * 容差数字是系统设置的当前默认值（usage_tolerance_in_ppm、usage_tolerance_out_ppm、usage_abs_floor），运营改设置时这里要同步。
 */

export type Charge = 'yes' | 'no' | 'partial'

export interface BillingCase {
  /** 情况 */
  case: string
  /** 你收到什么 */
  receive: string
  input: Charge
  output: Charge
  /** 输入 / 输出计不计的补充说明（显示在「计」「不计」后面） */
  inputNote?: string
  outputNote?: string
  /** 怎么计 / 怎么核对 */
  how: string
  /** 用量明细里的计费状态 */
  status: string
}

export const BILLING_CASES: BillingCase[] = [
  {
    case: '正常成功',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '按上游报的用量计费（推理 / 思考 token 计入输出）。平台同时自己数一遍，两边一致或上游报得更少时按上游。',
    status: '已计费',
  },
  {
    case: '上游报的用量比平台计数多出超过容差，且该模型开启了计量改判',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '超出容差的那一侧改按平台计数计费（输入侧的缓存读写按上游报的比例同比缩小；看不到的推理 token 仍按上游）。另一侧照常按上游。',
    status: '已计费·按平台计数',
  },
  {
    case: '同上，但该模型没有开启计量改判（默认不开）',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '照常按上游报的用量计费；平台记一条计量异常，异常多的挂牌会被降权或自动暂停。',
    status: '已计费',
  },
  {
    case: '上游报的用量比平台计数少',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '按上游报的计费（对你有利，不纠正）。',
    status: '已计费',
  },
  {
    case: '模型没有公开分词器（如 Claude 系列），平台只能按字符估算',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '按上游报的用量计费；输入、输出两侧的平台计数都只做记录，不据此判定偏差，也不改判。',
    status: '已计费',
  },
  {
    case: '请求里带工具调用消息（历史 tool_calls、tool_use / tool_result），或输入超过 512KB',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '只有输入侧没法准确计数：输入按上游报的计费，平台输入计数只做记录、不判定偏差。输出侧照常核对——输出多报超过容差时，和上面「多出超过容差」那两行一样（开启了计量改判的模型，输出改按平台计数计费；没开的照常按上游计费并记异常）。',
    status: '已计费；输出侧改判时：已计费·按平台计数',
  },
  {
    case: '请求里有图片、音频、文件',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '按上游报的用量计费；这条请求不做平台计数核对（平台不按固定 token 数估算图片、音频）。',
    status: '已计费',
  },
  {
    case: '上游成功，但响应里没有返回用量',
    receive: '完整回答',
    input: 'yes',
    output: 'yes',
    how: '平台自动补录上游用量；无法补录的，请求结束约 15 分钟后按平台计数估算（输入按非缓存输入价）。补录的用量同样与平台计数核对。',
    status: '补录到：已计费；估算：已计费·估算',
  },
  {
    case: '流式输出中途，你这边断开（已收到一部分）',
    receive: '已收到的那部分',
    input: 'yes',
    output: 'partial',
    outputNote: '到断开为止',
    how: '网关读到了上游用量就按上游；没读到按上一行的顺序补录，估算时输出只算已经转给你的内容。',
    status: '同上一行',
  },
  {
    case: '流式输出中途，上游断开或报错（已收到一部分）',
    receive: '已收到的那部分',
    input: 'yes',
    output: 'partial',
    outputNote: '已收到的部分',
    how: '已转发的内容可能计费，计法同上一行。即使显示 HTTP 200，中途断流也不会计入完整交付。',
    status: '同上一行',
  },
  {
    case: '上游失败（4xx / 5xx / 超时），一个字都没转给你',
    receive: '错误响应',
    input: 'no',
    output: 'no',
    how: '不扣费。5xx、超时等失败计入该挂牌的成功率；429（被限流）不计入成功率（成功率的分母先扣掉 429），单独计入 429 比例；400、403、413 这类请求本身的问题不计入挂牌质量。',
    status: '未计费·失败',
  },
  {
    case: '网关自动重试：前几次失败，最后一次成功',
    receive: '最后一次的回答',
    input: 'yes',
    output: 'yes',
    inputNote: '只计成功那次',
    outputNote: '只计成功那次',
    how: '只按最后成功的那次计费；失败的中间尝试不计费，也不单独出调用记录。',
    status: '已计费',
  },
  {
    case: '智能路由试了几个挂牌都失败（429 / 5xx）',
    receive: '错误响应',
    input: 'no',
    output: 'no',
    how: '不扣费。5xx 等失败计入实际被试过的挂牌的成功率；429（被限流）不计入成功率，只计入该挂牌的 429 比例。',
    status: '未计费·失败',
  },
  {
    case: '被网关拦截：余额不足或欠款、Key 失效、额度用完、限流、模型不在 Key 范围、请求格式错误等（请求没有发往上游）',
    receive: '错误响应',
    input: 'no',
    output: 'no',
    how: '不扣费。',
    status: '未计费·拦截',
  },
  {
    case: '请求内容未通过内容安全检查（请求没有发往上游）',
    receive: '错误响应 content_blocked',
    input: 'no',
    output: 'no',
    how: '不扣费。认为是误判的，可凭请求 ID 申请人工复核。',
    status: '内容安全拦截',
  },
  {
    case: '生成内容中途未通过内容安全检查（流式在中途收到错误分片后结束；非流式直接返回错误）',
    receive: '已收到的那部分（非流式为错误响应）',
    input: 'yes',
    output: 'yes',
    outputNote: '上游实际产生的部分',
    how: '上游已经真实产生了用量，按实际用量计费（与官方接口因内容过滤中断时的做法一致；上游没报用量的按平台计数估算）；卖家照常结算，不计入挂牌失败。认为是误判的，可凭请求 ID 申请人工复核。',
    status: '内容安全拦截',
  },
  {
    case: '内容安全检查服务暂时不可用（content_check_unavailable，请求没有发往上游）',
    receive: '错误响应',
    input: 'no',
    output: 'no',
    how: '不扣费，可稍后重试。',
    status: '未计费·拦截',
  },
]

/** 附加提示词（只影响标了「附加提示词」的中转挂牌） */
export const OVERHEAD_RULES: { mode: string; how: string }[] = [
  {
    mode: '纯净计费（默认）',
    how: '上游每次注入的附加提示词由平台按实测量扣掉，只按你自己发的内容计费（按单价从高到低扣，每项扣到 0 为止）。',
  },
  {
    mode: '附加提示词由买家承担',
    how: '附加部分计入你的输入费用，报价表公示「每次 +N 输入 token / 约 ¥x」。默认智能路由不选这类挂牌，你在「路由配置 › 高级设置」中允许，或用「模型名@短码」指定时才会用到。',
  },
  {
    mode: '两种方式的核对',
    how: '都先扣掉附加量再和平台计数比，卖家注入的提示词不会被误判成多报。',
  },
  {
    mode: '平台计数估算时（上表「没有返回用量」的最后一档）',
    how: '只按你发的请求体计数，本来就不含附加量；买家承担的挂牌也不补加附加量。',
  },
]

/** 「平台独立计数并与上游核对」的口径 */
export const CROSS_CHECK = {
  /** 当前系统设置的默认值 */
  tolInPct: 5,
  tolOutPct: 10,
  absFloor: 50,
}
