/**
 * Key 自查接口的纯逻辑：用 API Key 本身鉴权的只读查询，给 Key 页「用 Key 查余额与用量」说明用。
 *   GET /v1/credits                余额与这把 Key 的额度（总额度、周期额度的上限 / 已用 / 剩余 / 重置时间）、自定义限速
 *   GET /v1/usage?start=&end=      这把 Key 的用量合计与按模型分项（北京时间自然日，含两端，最多 31 天，默认近 7 天）
 *   GET /v1/generation?id=         单次请求明细（平台请求 ID 或自带的 X-Request-Id；只能查本 Key 的请求）
 * 不计费、不受 Key 的模型范围限制；受 IP 白名单、停用、过期约束；每个 Key 每分钟 60 次。
 */

export type KeyQueryEndpoint = 'credits' | 'usage' | 'generation'

export interface KeyQueryItem {
  key: KeyQueryEndpoint
  title: string
  path: string
  desc: string
  curl: string
}

/** 接入地址规范化成以 /v1 结尾（loadBaseUrl 给的就是 …/v1；容错去掉末尾斜杠、补 /v1） */
export function v1Base(baseUrl: string): string {
  let b = (baseUrl || '').trim().replace(/\/+$/, '')
  if (!b) b = 'https://api.example.com/v1'
  if (!/\/v1$/.test(b)) b += '/v1'
  return b
}

/** 北京时间自然日 YYYY-MM-DD（now 偏移 offsetDays 天） */
export function beijingDay(now: Date, offsetDays = 0): string {
  const t = new Date(now.getTime() + 8 * 3600_000 + offsetDays * 86400_000)
  return t.toISOString().slice(0, 10)
}

/** 三个查询接口的说明与 curl 示例；key 不传时用占位 $SPEEDTOKEN_API_KEY（不在页面上拼明文 Key） */
export function keyQueryItems(baseUrl: string, now: Date = new Date(), key = '$SPEEDTOKEN_API_KEY'): KeyQueryItem[] {
  const b = v1Base(baseUrl)
  const auth = `-H "Authorization: Bearer ${key}"`
  const start = beijingDay(now, -6)
  const end = beijingDay(now)
  return [
    {
      key: 'credits',
      title: '余额与额度',
      path: '/v1/credits',
      desc: '返回账户余额（现金、赠送、可用），以及该 Key 的总额度与周期额度：上限、已用、剩余、下次重置时间（北京时间），和自定义 RPM / TPM。',
      curl: `curl ${b}/credits ${auth}`,
    },
    {
      key: 'usage',
      title: '用量统计',
      path: '/v1/usage',
      desc: '该 Key 在指定日期范围（北京时间自然日，含两端，最多 31 天，默认近 7 天）的请求数、完整交付、已扣费未完整交付、重试恢复、Token 用量和费用，含按模型分项。',
      curl: `curl "${b}/usage?start=${start}&end=${end}" ${auth}`,
    },
    {
      key: 'generation',
      title: '单次请求明细',
      path: '/v1/generation',
      desc: '按平台请求 ID（响应头 X-ST-Request-Id）或你自带的 X-Request-Id 查一次请求：模型、挂牌短码、token、费用、交付结果、耗时和用量标签。入账前显示 pending，费用未确定。',
      curl: `curl "${b}/generation?id=<请求 ID>" ${auth}`,
    },
  ]
}

/** 接口共同规则（页面底部一行说明） */
export const KEY_QUERY_RULES =
  '只读，不计费；仅返回本 Key 的数据，每个 Key 每分钟最多 60 次。字段与金额单位见开发者文档。'
