/**
 * 争议时间线：按后端 dispute_events 排出处理进度，买家 / 卖家 / 管理端三个抽屉共用。
 * 事件里的 files 是对象键，按 buyer_materials / seller_materials 对上文件名、大小和预览地址（双方材料互相可见）。
 * 事件之后按当前状态补一条「进行中」的步骤（等平台初筛、等卖家回应、等买家表态、等裁决、等超管复核）。
 * 纯函数、不依赖接口模块，测试见 tests/dispute-timeline.test.ts。
 */

export type TimelineSide = 'buyer' | 'seller' | 'admin'

export interface DisputeMaterial {
  /** fil_…；对象键在文件表里找不到时为 null */
  id: string | null
  key: string
  name: string
  size: number
  content_type: string
  /** 买家 / 卖家走争议当事人鉴权的地址，管理端走后台文件预览；找不到文件时为 null */
  preview_url: string | null
  uploaded_at?: string | null
}

export interface DisputeEvent {
  kind: string
  actor: 'buyer' | 'seller' | 'staff' | 'system' | string
  /** 只给管理端：处理的后台账号 */
  actor_id?: string | null
  /** 只给管理端：处理人的后台用户名；旧后端或账号已删时没有，退回显示 actor_id */
  actor_name?: string | null
  /** 这一步之后的状态；回填时推不准的为 null */
  status: string | null
  note: string | null
  files: string[]
  at: string
  /** 迁移前的争议回填时按其他字段推算的时间（界面写「约」） */
  time_approx: boolean
}

/** 时间线需要的争议字段（买家端与管理端的争议类型都满足） */
export interface TimelineDispute {
  status: string
  reason: string
  buyer_statement: string | null
  created_at: string
  seller_reply: string | null
  seller_reply_deadline: string | null
  evidence_refs?: string[] | null
  seller_offer?: { buyer_deadline?: string | null; buyer_response?: string | null } | null
  buyer_appeal: unknown
  seller_appeal: unknown
  appeal_decided_at: string | null
  seller_compensation_micros?: number | null
  events?: DisputeEvent[] | null
  buyer_materials?: DisputeMaterial[] | null
  seller_materials?: DisputeMaterial[] | null
}

export type Dot = 'green' | 'orange' | 'gray' | 'red' | 'blue'

export interface TimelineStep {
  title: string
  at?: string | null
  approx?: boolean
  state: 'done' | 'pending'
  dot: Dot
  lines: { k?: string; v: string }[]
  files: DisputeMaterial[]
}

export interface TimelineOptions {
  reasonLabel?: Record<string, string>
  refLabel?: Record<string, string>
  /** 格式化期限（默认原样） */
  fmtTime?: (t: string | null | undefined) => string
  now?: Date
}

const RESULT: Record<string, string> = { rejected: '驳回', partial_refund: '部分退款', full_refund: '全额退款' }

// 同意部分退款后，状态暂为 arbitrating，买家表态前无需平台裁决。
export function awaitingBuyer(d?: Pick<TimelineDispute, 'status' | 'seller_offer'> | null): boolean {
  return d?.status === 'arbitrating' && !!d.seller_offer?.buyer_deadline && !d.seller_offer.buyer_response
}

type Stage = Pick<TimelineDispute, 'status' | 'seller_offer' | 'seller_reply' | 'seller_reply_deadline' |
  'buyer_appeal' | 'seller_appeal' | 'appeal_decided_at'> & {
  can_appeal?: boolean
  appeal_deadline?: string | null
  can_resubmit?: boolean
  resubmit_deadline?: string | null
  decision_reminder_at?: string | null
  escalated_at?: string | null
}

/** 按实际到期时刻计算。未到一分钟也保留「不足 1 分钟」，不提前宣告过期。 */
export function timeLeft(deadline: string | null | undefined, now: number) {
  if (!deadline) return ''
  const delta = Date.parse(deadline) - now
  if (!Number.isFinite(delta) || delta < 0) return ''
  const mins = Math.floor(delta / 60000)
  if (!mins) return '不足 1 分钟'
  if (mins < 60) return '剩余 ' + mins + ' 分钟'
  const hours = Math.floor(mins / 60)
  if (hours >= 24) return '剩余 ' + Math.floor(hours / 24) + ' 天' + (hours % 24 ? ' ' + hours % 24 + ' 小时' : '')
  return '剩余 ' + hours + ' 小时' + (mins % 60 ? ' ' + mins % 60 + ' 分钟' : '')
}

// 裁决后复核和补证重提各自有独立期限，不能用其中一个推断另一个。
export function disputeProgress(d: Stage, side: TimelineSide, now: number, canSell = true) {
  const buyer = side === 'buyer'
  const seller = side === 'seller'
  const active = ['open', 'seller_reply', 'arbitrating'].includes(d.status)
  const offer = awaitingBuyer(d)
  const reply = d.status === 'seller_reply' && !d.seller_reply
  const deadline = offer ? d.seller_offer?.buyer_deadline : reply ? d.seller_reply_deadline : null
  const expired = !!deadline && Date.parse(deadline) < now
  const canReply = seller && reply && canSell && !expired
  const canConfirm = buyer && offer && !expired
  const canWithdraw = buyer && active && !(offer && expired)
  const appeal = !active && d.status !== 'withdrawn' && !d.appeal_decided_at
  const pending = appeal && !!(d.buyer_appeal || d.seller_appeal)
  const canAppeal = appeal && (buyer || (seller && canSell)) && !!d.can_appeal &&
    !(buyer ? d.buyer_appeal : d.seller_appeal) && !!d.appeal_deadline && Date.parse(d.appeal_deadline) > now
  const canResubmit = buyer && d.status === 'rejected' && !!d.can_resubmit &&
    !!d.resubmit_deadline && Date.parse(d.resubmit_deadline) > now
  const reminder = side === 'admin' && active && !offer && !reply ? d.decision_reminder_at : null
  const overdue = side === 'admin' && active && !offer && !reply &&
    (!!d.escalated_at || (!!reminder && Date.parse(reminder) <= now))
  let badge = ''
  let note = ''
  if (offer || reply) {
    if (expired) {
      badge = offer ? '待自动结案' : '回应期已过'
      note = offer ? '逾期视为接受' : '等待平台处理'
    } else {
      if (offer) badge = buyer ? '待你确认' : '待买家确认'
      if (reply && seller && canSell) badge = '待你回应'
      note = reply && seller && !canSell ? '卖出已停用，暂不能回应' : timeLeft(deadline, now)
    }
  } else if (d.appeal_decided_at) note = '已复核'
  else if (pending) note = side === 'admin' ? '待超管复核' : '等待平台复核'
  else if (canAppeal || canResubmit) note = [canAppeal && '可复核', canResubmit && '可重提'].filter(Boolean).join(' · ')
  else if (reminder && !overdue) note = '距超期 ' + timeLeft(reminder, now).replace(/^剩余 /, '')
  else if (d.status === 'arbitrating' && d.seller_offer?.buyer_response === 'contest') note = '已退部分保留'
  return { badge, note, deadline, expired, canReply, canConfirm, canWithdraw, canAppeal, canResubmit, pending, reminder, overdue }
}

/** 文件大小：512 B、12.3 KB、1.5 MB */
export function formatSize(n: number | null | undefined): string {
  if (n == null || !(n >= 0)) return ''
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / 1024 / 1024).toFixed(1)} MB`
}

/** 对象键 → 材料（找不到时按键名兜底，无预览地址） */
export function materialIndex(x: Pick<TimelineDispute, 'buyer_materials' | 'seller_materials'>): Map<string, DisputeMaterial> {
  const m = new Map<string, DisputeMaterial>()
  for (const f of [...(x.buyer_materials ?? []), ...(x.seller_materials ?? [])]) m.set(f.key, f)
  return m
}

function resolveFiles(keys: string[] | null | undefined, idx: Map<string, DisputeMaterial>): DisputeMaterial[] {
  return (keys ?? []).map(
    (k) => idx.get(k) ?? { id: null, key: k, name: k.split('/').pop() ?? k, size: 0, content_type: '', preview_url: null },
  )
}

function who(actor: string, side: TimelineSide): string {
  if (actor === side) return '你'
  return actor === 'buyer' ? '买家' : actor === 'seller' ? '卖家' : actor === 'staff' ? '平台' : '系统'
}

/** 事件标题（按查看者写「你」或对方） */
export function eventTitle(e: Pick<DisputeEvent, 'kind' | 'actor' | 'status'>, side: TimelineSide): string {
  const w = who(e.actor, side)
  switch (e.kind) {
    case 'created':
      return w === '你' ? '你提交了争议' : '买家提交争议'
    case 'triage_manual':
      return '系统初筛：转人工处理'
    case 'forwarded':
      return e.actor === 'system' ? '系统初筛：通知卖家回应' : '平台初筛：通知卖家回应'
    case 'auto_refund':
      return e.status === 'partial_refund' ? '系统初筛：按调用记录部分退款' : '系统初筛：自动全额退款'
    case 'to_arbitrate':
      return '系统初筛：转平台裁决'
    case 'no_reply_refund':
      return '卖家未回应：按调用记录退款'
    case 'auto_reject':
      return '系统初筛：自动驳回'
    case 'retest_started':
      return '追加模型身份抽检'
    case 'buyer_supplement':
      return `${w}补充了材料`
    case 'seller_replied':
      return w === '你' ? '你已回应' : '卖家已回应'
    case 'seller_agreed':
      return `${w}同意退款`
    case 'offer_accepted':
      return `${w}接受了部分退款`
    case 'offer_contested':
      return `${w}不接受部分退款，请平台裁决`
    case 'offer_deemed':
      return '买家未在期限内表态，视为接受'
    case 'reply_timeout':
      return '卖家未在期限内回应'
    case 'decided':
      return e.status && RESULT[e.status] ? `平台裁决：${RESULT[e.status]}` : '平台裁决'
    case 'withdrawn':
      return w === '你' ? '你已撤回' : '买家已撤回'
    case 'appeal_requested':
      return `${w}申请复核`
    case 'appeal_decided':
      return '复核完成'
    case 'escalated':
      return '裁决超期，已升级处理'
  }
  return e.kind
}

function dotOf(e: DisputeEvent): Dot {
  switch (e.kind) {
    case 'decided':
    case 'appeal_decided':
      return e.status === 'rejected' ? 'gray' : 'green'
    case 'auto_refund':
    case 'no_reply_refund':
    case 'seller_agreed':
    case 'offer_accepted':
    case 'offer_deemed':
      return 'green'
    case 'auto_reject':
    case 'withdrawn':
    case 'reply_timeout':
      return 'gray'
    case 'escalated':
      return 'red'
  }
  return 'blue'
}

const FINAL_KINDS = new Set(['decided', 'auto_refund', 'auto_reject', 'no_reply_refund', 'appeal_decided'])

/** 排出时间线：已发生的事件 + 当前进行中的一步 */
export function buildTimeline(x: TimelineDispute, side: TimelineSide, opts: TimelineOptions = {}): TimelineStep[] {
  const fmt = opts.fmtTime ?? ((t) => t ?? '')
  const now = opts.now ?? new Date()
  const idx = materialIndex(x)
  const events = x.events ?? []
  const out: TimelineStep[] = []
  // 证据项写在最后一条裁决类事件上（复核可能改了证据项，以当前为准）
  let lastFinal = -1
  events.forEach((e, i) => {
    if (FINAL_KINDS.has(e.kind)) lastFinal = i
  })
  events.forEach((e, i) => {
    const lines: TimelineStep['lines'] = []
    if (e.kind === 'created') {
      lines.push({ k: '原因', v: opts.reasonLabel?.[x.reason] ?? x.reason })
      if (x.buyer_statement) lines.push({ k: '说明', v: x.buyer_statement })
      if (e.note) lines.push({ v: e.note })
    } else if (e.note) {
      const k = e.kind === 'decided' || e.kind === 'auto_refund' || e.kind === 'auto_reject' ? '理由' : e.kind === 'appeal_decided' ? '结论' : e.kind === 'appeal_requested' ? '理由' : undefined
      lines.push(k ? { k, v: e.note } : { v: e.note })
    }
    if (i === lastFinal && x.evidence_refs?.length && e.kind !== 'auto_reject') {
      lines.push({ k: '依据', v: x.evidence_refs.map((r) => opts.refLabel?.[r] ?? r).join('、') })
    }
    if (e.kind === 'appeal_decided' && x.seller_compensation_micros) {
      lines.push({ k: '赔付', v: `复核认定不该退，平台已赔付卖家 ¥${(x.seller_compensation_micros / 1_000_000).toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 6 })}` })
    }
    // 处理人显示后台用户名，没有时退回 stf_ 编号
    if (side === 'admin' && (e.actor_name || e.actor_id)) lines.push({ k: '处理人', v: (e.actor_name || e.actor_id) as string })
    out.push({ title: eventTitle(e, side), at: e.at, approx: e.time_approx, state: 'done', dot: dotOf(e), lines, files: resolveFiles(e.files, idx) })
  })
  if (!events.length) {
    // 接口还没返回事件（旧数据或接口未升级）：至少有发起这一步
    out.push({
      title: side === 'buyer' ? '你提交了争议' : '买家提交争议',
      at: x.created_at,
      state: 'done',
      dot: 'blue',
      lines: [{ k: '原因', v: opts.reasonLabel?.[x.reason] ?? x.reason }, ...(x.buyer_statement ? [{ k: '说明', v: x.buyer_statement }] : [])],
      files: resolveFiles(
        (x.buyer_materials ?? []).map((f) => f.key),
        idx,
      ),
    })
  }
  // 进行中的一步
  const deadlinePassed = !!x.seller_reply_deadline && new Date(x.seller_reply_deadline) < now
  if (x.status === 'open') {
    out.push({ title: '平台初筛', state: 'pending', dot: 'orange', files: [], lines: [{ v: '平台初筛中' }] })
  } else if (x.status === 'seller_reply' && !x.seller_reply && !deadlinePassed) {
    out.push({
      title: side === 'seller' ? '等待你回应' : '等待卖家回应',
      state: 'pending',
      dot: 'orange',
      files: [],
      lines: [{ k: '期限', v: `${fmt(x.seller_reply_deadline)}，超期后由平台处理，符合条件的按证据自动退款` }],
    })
  } else if (awaitingBuyer(x)) {
    const expired = !!x.seller_offer?.buyer_deadline && Date.parse(x.seller_offer.buyer_deadline) < now.getTime()
    out.push({
      title: expired ? '确认期已过，待自动结案' : side === 'buyer' ? '等待你表态' : '等待买家表态',
      state: 'pending',
      dot: 'orange',
      files: [],
      lines: [{ k: '期限', v: `${fmt(x.seller_offer?.buyer_deadline)}，不表态视为接受` }],
    })
  } else if (x.status === 'arbitrating' || (x.status === 'seller_reply' && deadlinePassed)) {
    out.push({ title: '平台裁决', state: 'pending', dot: 'orange', files: [], lines: [{ v: '平台依据调用记录、验真与抽检报告及双方材料裁决。' }] })
  }
  if ((x.buyer_appeal || x.seller_appeal) && !x.appeal_decided_at) {
    out.push({ title: '平台复核', state: 'pending', dot: 'orange', files: [], lines: [{ v: '复核只能维持或提高退款，已退的不追回。' }] })
  }
  return out
}
