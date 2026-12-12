/**
 * 全站有没有官方直连挂牌：用行情表 GET /api/market/ticker 已有的 official_count 判断，不新增接口。
 * 一个都没有时，引导「只用官方直连」的地方（隐私提示条、快速开始页开关、新建 / 编辑 Key 的来源偏好、路由配置）置灰并注明
 * NO_OFFICIAL_TEXT，避免买家勾上后每次调用都返回 no_official_listing。
 * 全站共用一次请求（模块级缓存，5 分钟内不重拉）；读不到时按「未知」处理，不置灰（不因网络问题挡住设置）。
 */
import { computed, ref } from 'vue'
import { getTicker, type Ticker } from '@/api/market'
import { officialListingCount } from '@/utils/official'

export { NO_OFFICIAL_TEXT, officialSwitchDisabled } from '@/utils/official'

const count = ref<number | null>(null)
let loadedAt = 0
let inflight: Promise<void> | null = null
const TTL_MS = 5 * 60 * 1000

function load() {
  if (inflight || (loadedAt && Date.now() - loadedAt < TTL_MS)) return
  inflight = getTicker(undefined, { silent: true })
    .then((r) => {
      if (r.data) count.value = officialListingCount(r.data)
      loadedAt = Date.now()
    })
    .catch(() => {})
    .finally(() => (inflight = null))
}

/** 已经从别处拿到行情表时直接喂进来（快速开始页本来就要拉），省一次请求 */
export function feedOfficialTicker(t: Pick<Ticker, 'summary' | 'items'> | null | undefined) {
  const n = officialListingCount(t)
  if (n === null) return
  count.value = n
  loadedAt = Date.now()
}

/** none：确定全站一个官方直连挂牌都没有（读不到时为 false）。fetch: false 时只读缓存，不发请求 */
export function useOfficialAvailability(opts: { fetch?: boolean } = {}) {
  if (opts.fetch !== false) load()
  return { none: computed(() => count.value === 0), count: computed(() => count.value) }
}
