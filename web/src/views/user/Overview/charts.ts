/** 总览、卖家概览共用的图表工具：按需注册 ECharts 组件（只引入折线、柱状、网格、提示、图例、Canvas 渲染），颜色读 theme.css 令牌。 */
import { use } from 'echarts/core'
import { BarChart, LineChart, PieChart } from 'echarts/charts'
import { GridComponent, LegendComponent, TooltipComponent } from 'echarts/components'
import { CanvasRenderer } from 'echarts/renderers'

use([BarChart, LineChart, PieChart, GridComponent, LegendComponent, TooltipComponent, CanvasRenderer])

function cssVar(name: string, fallback: string): string {
  if (typeof document === 'undefined') return fallback
  const v = getComputedStyle(document.body).getPropertyValue(name).trim()
  return v || fallback
}

/** 图表配色顺序：主色、成功、警告、危险、灰 */
export function chartColors() {
  return {
    primary: cssVar('--st-primary', '#409EFF'),
    success: cssVar('--st-success', '#67A943'),
    warning: cssVar('--st-warning', '#B88230'),
    danger: cssVar('--st-danger', '#DC5F68'),
    info: cssVar('--st-info', '#8B9098'),
    text3: cssVar('--st-text-3', '#656B75'),
    line: cssVar('--st-table-line', '#F0F0F0'),
    font: cssVar('--st-font', 'sans-serif'),
  }
}

/** 微元 → 元（仅用于图表坐标，展示文字一律用 formatMoney） */
export const microToChart = (m: number) => Math.round(m / 10_000) / 100

/** hall/overview 的待办按工作台拆分：买入类放总览，卖出类放卖家概览 */
export const BUY_TODO_TYPES = new Set([
  'arrears', // 欠款，调用被拦（标红、最前）
  'refund_settling', // 退款等待在途结算，调用暂停（标红、最前）
  'low_balance',
  'keys_expiring',
  'used_listing_unavailable',
  'kyc_expiring',
  'dispute_decided', // 争议有结果（申诉期内）
  'dispute_seller_replied', // 卖家已回应，可补充材料
  'kyc_cap_near', // 接近未实名充值上限
  'offline_voucher_missing', // 对公转账订单未传凭证
])
export const SELL_TODO_TYPES = new Set([
  'listings_rejected',
  'listings_degraded',
  'listings_paused_by_platform',
  'statements_pending_confirm',
  'settlement_returned',
  'settlement_invoice_pending', // 待上传发票（剩余天数）
  'kyc_expiring', // 实名证件快到期（买卖两边都显示）
])
