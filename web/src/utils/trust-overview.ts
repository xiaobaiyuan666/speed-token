/**
 * 可信报告首屏的五项概览（纯逻辑，便于 node --test）：真实性、计量、稳定、能力、承诺。
 * 每项只有三种状态：达标 ok / 有偏差 flag / 待核实 pending，并给一句依据。不做综合打分——
 * 报告只公开客观指标与判定规则（口径），概览是把下面各组已有的结论摆到最前面，不引入新的判定。
 * 「有偏差」只来自报告的偏差项（deviations）、能力核实不支持、承诺未达成这三类已有结论。
 */
interface Metric {
  value: number | null
  insufficient: boolean
}
interface Deviation {
  group: string
}
type CapState = 'none' | 'declared' | 'supported' | 'unsupported'

export interface OverviewInput {
  authenticity: { verify_status: string; fingerprint_exempt: boolean; identity_pass: Metric; last_full_verify_at: string | null }
  metering: { consistency_7d: Metric; consistency_30d: Metric; last_probe: { status: string } | null; baseline: { status: string } | null }
  stability: { success_rate: Metric; probe?: { success_rate: Metric } }
  capacity: { verdict: string }
  deviations: Deviation[] | null
  caps?: {
    capabilities: { tools: CapState; vision: CapState; json_mode: CapState; verified_at: string | null }
    promise: { context_length: number | null; max_output: number | null; ttft_p50_ms: { declared: number | null; status: string } }
  } | null
}

export type OverviewState = 'ok' | 'flag' | 'pending'
export interface OverviewItem {
  key: 'identity' | 'metering' | 'stability' | 'caps' | 'promise'
  label: string
  state: OverviewState
  text: string
  /** 对应下面哪一组指标（点了滚过去）；能力与承诺在「能力与承诺」卡片 */
  anchor: 'authenticity' | 'metering' | 'stability' | 'caps'
}

export const OVERVIEW_STATE_TEXT: Record<OverviewState, string> = { ok: '达标', flag: '有偏差', pending: '待核实' }

/** ppm → 百分比，一位小数、向下取（与报告其余数字同口径） */
function pct(ppm: number): string {
  return `${(Math.floor(ppm / 1000 + 1e-9) / 10).toFixed(1)}%`
}
const has = (m: Metric | null | undefined): m is Metric & { value: number } => !!m && !m.insufficient && m.value !== null
const CAP_NAME = { tools: '工具调用', vision: '图片输入', json_mode: 'JSON 模式' } as const

export function trustOverview(rep: OverviewInput): OverviewItem[] {
  const devN = (g: string) => (rep.deviations ?? []).filter((d) => d.group === g).length
  const out: OverviewItem[] = []

  // 1 模型身份
  {
    const a = rep.authenticity
    let state: OverviewState = 'pending'
    let text = '尚未完成验真'
    if (devN('authenticity')) {
      state = 'flag'
      text = `${devN('authenticity')} 项偏差`
    } else if (a.verify_status === 'verified') {
      state = 'ok'
      text = a.fingerprint_exempt ? '验真通过（该模型免做指纹比对）' : has(a.identity_pass) ? `身份检测通过率 ${pct(a.identity_pass.value)}` : '上架验真通过'
    } else if (a.verify_status !== 'none') {
      text = '验真未通过或待复核'
    }
    out.push({ key: 'identity', label: '真实性', state, text, anchor: 'authenticity' })
  }

  // 2 计量
  {
    const m = rep.metering
    const c = has(m.consistency_7d) ? m.consistency_7d : has(m.consistency_30d) ? m.consistency_30d : null
    const probe = m.last_probe ?? m.baseline
    let state: OverviewState = 'pending'
    let text = '暂无计量检测结果'
    if (devN('metering')) {
      state = 'flag'
      text = `${devN('metering')} 项偏差`
    } else if (c) {
      state = 'ok'
      text = `与平台计数一致 ${pct(c.value)}`
    } else if (probe?.status === 'pass') {
      state = 'ok'
      text = '计量检测通过'
    }
    out.push({ key: 'metering', label: '计量', state, text, anchor: 'metering' })
  }

  // 3 稳定
  {
    const s = rep.stability
    let state: OverviewState = 'pending'
    let text = '样本不足'
    if (devN('stability')) {
      state = 'flag'
      text = `${devN('stability')} 项偏差`
    } else if (has(s.success_rate)) {
      state = 'ok'
      text = `近 7 天成功率 ${pct(s.success_rate.value)}`
    } else if (has(s.probe?.success_rate)) {
      state = 'ok'
      text = `平台探测成功率 ${pct(s.probe!.success_rate.value!)}`
    }
    out.push({ key: 'stability', label: '稳定', state, text, anchor: 'stability' })
  }

  // 4 能力
  {
    const c = rep.caps?.capabilities
    let state: OverviewState = 'pending'
    let text = '尚未核实'
    if (c) {
      const keys = ['tools', 'vision', 'json_mode'] as const
      const bad = keys.filter((k) => c[k] === 'unsupported')
      const ok = keys.filter((k) => c[k] === 'supported')
      if (bad.length) {
        state = 'flag'
        text = `实测不支持：${bad.map((k) => CAP_NAME[k]).join('、')}`
      } else if (ok.length) {
        state = 'ok'
        text = `实测支持：${ok.map((k) => CAP_NAME[k]).join('、')}`
      } else if (c.verified_at) {
        text = '卖家未声明能力'
      }
    }
    out.push({ key: 'caps', label: '能力', state, text, anchor: 'caps' })
  }

  // 5 承诺（容量声明、首字延迟承诺）
  {
    const ttft = rep.caps?.promise.ttft_p50_ms
    let state: OverviewState = 'pending'
    let text = '流量不足，暂无法核对'
    if (devN('capacity') || rep.capacity.verdict === 'below_declared' || ttft?.status === 'missed') {
      state = 'flag'
      text = ttft?.status === 'missed' ? '首字延迟未达承诺' : '容量未达声明'
    } else if (rep.capacity.verdict === 'ok' || ttft?.status === 'met') {
      state = 'ok'
      text = ttft?.status === 'met' ? '首字延迟达到承诺' : '容量达到声明'
    }
    out.push({ key: 'promise', label: '承诺', state, text, anchor: ttft?.status === 'missed' || ttft?.status === 'met' ? 'caps' : 'stability' })
  }
  return out
}
