/**
 * 上新向导「登记基线」的基线 JSON 校验。纯函数，测试见 tests/baseline-import.test.ts。
 *
 * 接受两种输入：
 *   1. POST /api/admin/baselines 的请求体（type 可省略；采集工具 / e2e 的 ensure_baseline 就是这个形状）；
 *   2. 只有分词样本的映射 { "<题目 ref>": { "in": 123 }, ... }（verify/real_tokenizer.py 采集出来交给 register_baseline 的那一份），版本号另填。
 * 规则与后端 verification/http_baselines.go createBaseline 一致；后端按 DisallowUnknownFields 解析，不认识的字段在这里去掉并提示，避免整单 400。
 */

export interface SampleCount {
  in: number
  out?: number
}

export interface BaselineBody {
  type: 'baseline'
  model_code: string
  version: string
  tokenizer_samples: Record<string, SampleCount>
  meter_coef?: Record<string, number>
  answer_profile?: Record<string, unknown>
  perf_range?: Record<string, number>
  collected_at?: string
  activate: boolean
}

export interface BaselineCheck {
  /** 有错误时为 null */
  body: BaselineBody | null
  errors: string[]
  /** 不影响登记的提示（去掉的未知字段等） */
  warnings: string[]
  /** 输入里带的版本号（表单为空时预填） */
  version: string
  sampleCount: number
}

export const VERSION_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/
export const MAX_SAMPLES = 1000

const TOP_KEYS = new Set(['type', 'model_code', 'version', 'tokenizer_samples', 'meter_coef', 'answer_profile', 'perf_range', 'collected_at', 'activate'])
const METER_KEYS = ['in_coef_ppm', 'out_coef_ppm', 'tolerance_in_ppm', 'tolerance_out_ppm', 'tokenizer_tolerance_ppm']
const ANSWER_INT_KEYS = ['score_min_ppm', 'score_max_ppm']
const ANSWER_STR_KEYS = ['id_prefix', 'object']
const PERF_PAIRS: [string, string][] = [['ttft_ms_min', 'ttft_ms_max'], ['tps_min', 'tps_max']]

/** 报错写业务说法，字段路径放第二行（界面按换行拆成小字） */
const fe = (msg: string, path: string) => `基线文件格式不正确：${msg}\n字段：${path}`

const isObj = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v)
const isInt = (v: unknown): v is number => typeof v === 'number' && Number.isInteger(v)
const isNum = (v: unknown): v is number => typeof v === 'number' && Number.isFinite(v)

/** 看起来是不是「只有分词样本」的映射：每个值都是 { in: 数字 }。 */
function looksLikeSamples(o: Record<string, unknown>): boolean {
  const vals = Object.values(o)
  return vals.length > 0 && vals.every((v) => isObj(v) && 'in' in v)
}

/**
 * 校验基线 JSON 文本，返回能直接 POST 的请求体。
 * modelCode 是向导当前的模型；versionInput 是表单里填的版本号（为空时用 JSON 里的）。
 */
export function checkBaselineJSON(text: string, modelCode: string, versionInput = '', activate = true): BaselineCheck {
  const errors: string[] = []
  const warnings: string[] = []
  const res = (body: BaselineBody | null, version = '', sampleCount = 0): BaselineCheck => ({ body: errors.length ? null : body, errors, warnings, version, sampleCount })
  const t = text.trim()
  if (!t) {
    errors.push('请粘贴或上传基线 JSON')
    return res(null)
  }
  let raw: unknown
  try {
    raw = JSON.parse(t)
  } catch (e) {
    errors.push(`基线文件不是合法的 JSON\n${e instanceof Error ? e.message : String(e)}`)
    return res(null)
  }
  if (!isObj(raw)) {
    errors.push('基线文件格式不正确：顶层必须是对象')
    return res(null)
  }
  let src: Record<string, unknown> = raw
  if (!('tokenizer_samples' in raw) && looksLikeSamples(raw)) {
    src = { tokenizer_samples: raw }
    warnings.push('识别为只有分词样本的采集结果，能力题得分与速度区间不设限制')
  }
  for (const k of Object.keys(src)) {
    if (!TOP_KEYS.has(k)) warnings.push(`已忽略无法识别的字段「${k}」`)
  }
  if (src.type !== undefined && src.type !== 'baseline') errors.push(fe(`类型应为验真基线（当前为 ${String(src.type)}）`, 'type'))

  const mc = src.model_code
  if (mc !== undefined && (typeof mc !== 'string' || mc.trim().toLowerCase() !== modelCode.toLowerCase())) {
    errors.push(`基线文件中的模型「${String(mc)}」与当前模型「${modelCode}」不一致`)
  }

  const jsonVersion = typeof src.version === 'string' ? src.version.trim() : ''
  if (src.version !== undefined && typeof src.version !== 'string') errors.push(fe('版本号必须是文本', 'version'))
  const version = versionInput.trim() || jsonVersion
  if (!version) errors.push('请填写基线版本号')
  else if (!VERSION_RE.test(version)) errors.push('版本号只能包含字母、数字、点、下划线、连字符，以字母或数字开头，最长 64 个字符')

  // 分词样本
  const samples: Record<string, SampleCount> = {}
  const ts = src.tokenizer_samples
  if (ts === undefined || ts === null) errors.push(fe('缺少分词样本', 'tokenizer_samples'))
  else if (!isObj(ts)) errors.push(fe('分词样本格式不正确', 'tokenizer_samples'))
  else {
    const entries = Object.entries(ts)
    if (entries.length === 0) errors.push(fe('分词样本是空的，无法完成计数校准', 'tokenizer_samples'))
    if (entries.length > MAX_SAMPLES) errors.push(fe(`分词样本最多 ${MAX_SAMPLES} 条（当前 ${entries.length} 条）`, 'tokenizer_samples'))
    const bad: string[] = []
    for (const [ref, v] of entries) {
      const okRef = ref.length > 0 && ref.length <= 64
      const okIn = isObj(v) && isInt(v.in) && v.in > 0
      const okOut = !isObj(v) || v.out === undefined || v.out === null || (isInt(v.out) && v.out >= 0)
      if (!okRef || !okIn || !okOut) {
        bad.push(ref || '（空）')
        continue
      }
      const sc: SampleCount = { in: (v as { in: number }).in }
      const out = (v as { out?: unknown }).out
      if (isInt(out)) sc.out = out
      samples[ref] = sc
      const extra = Object.keys(v as object).filter((k) => k !== 'in' && k !== 'out')
      if (extra.length) warnings.push(`样本「${ref}」已忽略无法识别的字段 ${extra.join('、')}`)
    }
    if (bad.length) errors.push(`${bad.length} 条样本格式不正确：${bad.slice(0, 5).join('、')}${bad.length > 5 ? ' 等' : ''}\n样本编号 1–64 个字符，in 为正整数，out 为非负整数`)
  }

  // 计量容差（0–1000%）
  let meter: Record<string, number> | undefined
  if (src.meter_coef !== undefined && src.meter_coef !== null) {
    if (!isObj(src.meter_coef)) errors.push(fe('计量容差格式不正确', 'meter_coef'))
    else {
      meter = {}
      for (const [k, v] of Object.entries(src.meter_coef)) {
        if (!METER_KEYS.includes(k)) {
          warnings.push(`计量容差中已忽略字段「${k}」（计数系数由系统校准）`)
          continue
        }
        if (v === null) continue
        if (!isInt(v) || v < 0 || v > 10_000_000) errors.push(fe('计量容差须在 0–1000% 之间', `meter_coef.${k}`))
        else meter[k] = v
      }
    }
  }

  // 能力题得分区间与协议特征
  let answer: Record<string, unknown> | undefined
  if (src.answer_profile !== undefined && src.answer_profile !== null) {
    if (!isObj(src.answer_profile)) errors.push(fe('「能力题得分」格式不正确', 'answer_profile'))
    else {
      answer = {}
      for (const [k, v] of Object.entries(src.answer_profile)) {
        if (v === null) continue
        if (ANSWER_INT_KEYS.includes(k)) {
          if (!isInt(v) || v < 0 || v > 1_000_000) errors.push(fe('「能力题得分」须在 0–100% 之间', `answer_profile.${k}`))
          else answer[k] = v
        } else if (ANSWER_STR_KEYS.includes(k)) {
          if (typeof v !== 'string') errors.push(fe('「能力题得分」中的协议特征必须是文本', `answer_profile.${k}`))
          else answer[k] = v
        } else if (k === 'finish_reasons') {
          if (!Array.isArray(v) || !v.every((x) => typeof x === 'string')) errors.push(fe('「能力题得分」中的结束原因必须是文本列表', 'answer_profile.finish_reasons'))
          else answer[k] = v
        } else warnings.push(`「能力题得分」中已忽略字段「${k}」`)
      }
      const lo = answer.score_min_ppm
      const hi = answer.score_max_ppm
      if (isInt(lo) && isInt(hi) && lo > hi) errors.push(fe('能力题得分下限不能大于上限', 'answer_profile.score_min_ppm'))
    }
  }

  // 速度画像
  let perf: Record<string, number> | undefined
  if (src.perf_range !== undefined && src.perf_range !== null) {
    if (!isObj(src.perf_range)) errors.push(fe('「速度区间」格式不正确', 'perf_range'))
    else {
      perf = {}
      const known = PERF_PAIRS.flat()
      for (const [k, v] of Object.entries(src.perf_range)) {
        if (!known.includes(k)) {
          warnings.push(`「速度区间」中已忽略字段「${k}」`)
          continue
        }
        if (v === null) continue
        if (!isNum(v) || v < 0) errors.push(fe('「速度区间」须为非负数', `perf_range.${k}`))
        else perf[k] = v
      }
      for (const [a, b] of PERF_PAIRS) {
        if (isNum(perf[a]) && isNum(perf[b]) && perf[a] > perf[b]) errors.push(fe('「速度区间」下限不能大于上限', `perf_range.${a}`))
      }
    }
  }

  let collected: string | undefined
  if (src.collected_at !== undefined && src.collected_at !== null) {
    if (typeof src.collected_at !== 'string' || !/^\d{4}-\d{2}-\d{2}T/.test(src.collected_at) || Number.isNaN(Date.parse(src.collected_at))) {
      errors.push(fe('采集时间格式不正确，如 2026-11-18T08:00:00Z', 'collected_at'))
    } else collected = src.collected_at
  }

  const body: BaselineBody = { type: 'baseline', model_code: modelCode, version, tokenizer_samples: samples, activate }
  if (meter && Object.keys(meter).length) body.meter_coef = meter
  if (answer && Object.keys(answer).length) body.answer_profile = answer
  if (perf && Object.keys(perf).length) body.perf_range = perf
  if (collected) body.collected_at = collected
  return res(body, jsonVersion, Object.keys(samples).length)
}
