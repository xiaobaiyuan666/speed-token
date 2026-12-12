/**
 * 模型详情页「供应方式」（纯逻辑）：自动选择 / 按偏好选择 / 指定卖家三选一，由两样东西推出——
 * 当前页选没选定挂牌（请求级，写成「模型名@短码」），和账号级的路由排序（智能均衡 = 自动；低价优先、稳定优先等 = 按偏好）。
 */
export type SupplyMode = 'auto' | 'pref' | 'pin'

/** sort：账号级路由排序（null / 缺省 = 智能均衡）；游客没有账号偏好，传 null */
export function supplyMode(pinned: string | null | undefined, sort: string | null | undefined): SupplyMode {
  if (pinned) return 'pin'
  return sort && sort !== 'balanced' ? 'pref' : 'auto'
}

/** 请求级路由后缀：加在模型名后面，只对这一次请求生效；与「模型@短码」不能同时用 */
export const SORT_SUFFIXES: { suffix: string; label: string }[] = [
  { suffix: ':cheap', label: '本次低价优先' },
  { suffix: ':fast', label: '本次首字延迟优先' },
  { suffix: ':stable', label: '本次成功率优先' },
]

/** 调用时填写的模型名 */
export const supplyModelName = (modelCode: string, pinned: string | null | undefined) => (pinned ? `${modelCode}@${pinned}` : modelCode)

/** 各方式下怎么选、怎么计费、失败了怎样的一句话；n = 可调用的挂牌数 */
/** 只有一个可用挂牌、又没有指定时，三种方式没有区别：页面不出三张方式卡，只留一句说明 */
export const supplySingle = (n: number, pinned: string | null | undefined) => n <= 1 && !pinned

export function supplyNote(mode: SupplyMode, n: number, sortText = ''): string {
  if (mode === 'pin') return '只使用选定的这一个挂牌，按它的挂牌价计费。它不可用时默认直接报错，可在右侧「高级」里改为改走智能路由一次。'
  // 只有一个可用挂牌时不写「综合选择、失败自动切换」（没有第二个可切换），如实写现状和以后会怎样
  if (n === 1) return '当前只有 1 个可用挂牌，调用时直接使用它，按它的挂牌价计费。更多挂牌上架后，平台会在其中自动选择，并在失败时切换。'
  if (n <= 0) return '当前没有可调用的挂牌。'
  const from = `在 ${n} 个可用挂牌中`
  if (mode === 'pref') return `平台${from}按「${sortText || '你的偏好'}」选择，失败自动切换，按实际命中的挂牌计费。偏好保存在账号上，对全部模型生效。`
  return `平台${from}按价格、成功率与延迟综合选择，失败自动切换，按实际命中的挂牌计费。`
}
