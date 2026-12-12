/**
 * 上线准备：侧栏「上线准备」菜单是否显示、工作台进度条、上线准备页共用一份。只对超管读取。
 * 12 项由后端统一判定：GET /api/admin/setup-status（api/admin/setup.ts，与服务器自检共用系统设置三项的判定 SQL）。
 * 该接口失败（如服务器是旧版本）时回落到前端判定：utils/setup-check.ts 的 setupItems，数据来自现有接口
 * GET A/settings、A/channels、A/models?status=enabled、A/service-fee-rules?scope=platform、A/listings?status=listed、A/staff，
 * 单个接口失败时该项按「数据未能读取」处理，其余照常判定。AdminLayout 登录后与切换路由时调 load()（30 秒内不重复拉）。
 * 告警机器人在单管理员模式、短信与邮件都可用时为可选（前后端同口径），只差机器人时也算全部完成，菜单与工作台进度条随之不显示。
 */
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { getSettings, listStaff } from '@/api/admin/users'
import { getChannels } from '@/api/admin/channels'
import { listModels, listServiceFeeRules } from '@/api/admin/models'
import { listAdminListings } from '@/api/admin/reviews'
import { getSetupStatus } from '@/api/admin/setup'
import { useAdminSessionStore } from '@/stores/admin-session'
import { setupItems, setupProgress, type SetupInput, type SetupItem } from '@/utils/setup-check'

const silent = { silent: true, skipAuthRedirect: true } as const

export const useAdminSetupStore = defineStore('admin-setup', () => {
  const items = ref<SetupItem[]>([])
  const loaded = ref(false)
  const loading = ref(false)
  let at = 0
  let inflight: Promise<void> | null = null

  async function load(force = false): Promise<void> {
    if (inflight) return inflight
    if (!force && loaded.value && Date.now() - at < 30_000) return
    loading.value = true
    inflight = (async () => {
      const safe = async <T>(p: Promise<T>): Promise<T | null> => {
        try {
          return await p
        } catch {
          return null
        }
      }
      const remote = await safe(getSetupStatus(silent))
      if (remote && Array.isArray(remote.items)) {
        items.value = remote.items
        loaded.value = true
        at = Date.now()
        return
      }
      // 回落：旧版服务器没有统一接口时，用现有接口在前端判定
      const [settings, channels, models, fees, listings, staff] = await Promise.all([
        safe(getSettings(silent)),
        safe(getChannels(silent)),
        safe(listModels({ status: 'enabled', page_size: 1 }, silent)),
        safe(listServiceFeeRules({ scope: 'platform', page_size: 50 }, silent)),
        safe(listAdminListings({ status: 'listed', page_size: 1 }, silent)),
        safe(listStaff({ page_size: 100 }, silent)),
      ])
      const input: SetupInput = {
        settings: settings ? Object.fromEntries((settings.items ?? []).map((x) => [x.key, x.value])) : null,
        channels: channels ? channels.items ?? [] : null,
        enabledModels: models ? models.total ?? models.items?.length ?? 0 : null,
        platformFeeInEffect: fees ? (fees.items ?? []).some((r) => r.in_effect) : null,
        listedListings: listings ? listings.total ?? listings.items?.length ?? 0 : null,
        staff: staff ? staff.items ?? [] : null,
        singleAdmin: useAdminSessionStore().singleAdmin,
      }
      items.value = setupItems(input)
      loaded.value = true
      at = Date.now()
    })().finally(() => {
      inflight = null
      loading.value = false
    })
    return inflight
  }

  function clear() {
    items.value = []
    loaded.value = false
    at = 0
  }

  const progress = computed(() => setupProgress(items.value))
  /** 菜单显示「上线准备」：读到了且还有未完成项 */
  const showMenu = computed(() => loaded.value && !progress.value.complete)

  return { items, loaded, loading, progress, showMenu, load, clear }
})
