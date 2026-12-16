<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { isApiError } from '@/api/errors'
import { getSellerStore, saveStorePicks, type SellerStore, type StoreListing } from '@/api/console/sell-store'
import { useSessionStore } from '@/stores/session'
import { copyToClipboard } from '@/utils/clipboard'
import { formatMoneyTrim } from '@/utils/format'
import { isSelfOperated } from '@/utils/self-operated'
import { movePick, pickDraft, pickLimit } from './SellerStore/picks'

const session = useSessionStore()
const router = useRouter()
const store = shallowRef<SellerStore>()
const codes = ref<string[]>([])
const keyword = ref('')
const page = ref(1)
const size = 5
const reload = ref(0)
const saving = ref(false)
const error = ref('')
const manualCopy = ref(false)
const frozen = computed(() => session.sellFrozen || store.value?.frozen)
const name = computed(() => session.account?.nickname || (isSelfOperated(session.account) ? 'SpeedToken 自营' : ''))
const draft = computed(() => store.value && pickDraft(store.value, codes.value, keyword.value))
const rows = computed(() => draft.value?.matches.slice((page.value - 1) * size, page.value * size))
const address = computed(() => {
  if (!store.value?.visible || frozen.value) return ''
  const path = router.resolve('/sellers/' + encodeURIComponent(store.value.seller_ref)).href
  return new URL(path, window.location.origin).href
})
let active: AbortController | undefined

watch(keyword, () => { page.value = 1 })
watch(draft, d => { page.value = Math.min(page.value, Math.ceil((d?.matches.length ?? 0) / size) || 1) })

function reset(data: SellerStore) {
  store.value = data
  codes.value = [...data.short_codes]
  keyword.value = ''
  page.value = 1
}

watch([() => session.account?.id, reload], async ([uid], _, cleanup) => {
  store.value = undefined
  saving.value = manualCopy.value = false
  error.value = ''
  if (!uid) return
  const controller = new AbortController()
  active = controller
  const { signal } = controller
  cleanup(() => controller.abort())
  try {
    const data = await getSellerStore({ signal, silent: true })
    if (!signal.aborted) reset(data)
  } catch (e) {
    if (!signal.aborted) error.value = isApiError(e) ? e.display : '读取店铺失败'
  }
}, { immediate: true })

async function save() {
  if (!active || saving.value || frozen.value || !draft.value?.canSave) return
  const { signal } = active
  saving.value = true
  error.value = ''
  try {
    const data = await saveStorePicks(codes.value, { signal, silent: true })
    if (signal.aborted) return
    reset(data)
    Message.success(data.short_codes.length ? '店铺推荐已更新' : '已清空店铺推荐')
  } catch (e) {
    if (!signal.aborted) error.value = isApiError(e) ? e.display : '未能确认保存结果，请刷新核对'
  } finally {
    if (!signal.aborted) saving.value = false
  }
}

async function copyLink() {
  if (await copyToClipboard(address.value)) Message.success('已复制店铺链接')
  else manualCopy.value = true
}

function price(row: StoreListing) {
  const input = '输入 ' + formatMoneyTrim(row.price_in_micros_per_m)
  return row.kind === 'chat' ? input + ' · 输出 ' + formatMoneyTrim(row.price_out_micros_per_m) : input
}
</script>

<template>
  <section class="st-card shop">
    <a-alert v-if="error" type="error">
      {{ error }} <a-link @click="reload++">刷新</a-link>
    </a-alert>
    <template v-if="store && draft">
      <div class="shop__row">
        <div class="shop__actions">
          <strong>{{ name || '未设置展示名' }}</strong>
          <router-link v-if="!frozen" to="/account?tab=profile">修改展示名</router-link>
        </div>
        <div v-if="address" class="shop__actions">
          <a :href="address" target="_blank" rel="noopener">预览店铺 ↗</a>
          <a-button size="small" @click="copyLink">复制店铺链接</a-button>
        </div>
      </div>
      <a-input v-if="manualCopy && address" readonly :model-value="address" aria-label="请手动复制店铺链接" />
      <p v-if="frozen">卖出能力已冻结，店铺暂不公开，仅可查看已保存的推荐。</p>
      <p v-else-if="!store.visible">暂无在售挂牌，店铺暂不公开。<router-link to="/sell/listings">管理挂牌</router-link></p>
      <p v-else-if="!name">店名沿用首份在售挂牌的资产名称。</p>
      <div v-if="store.visible || store.short_codes.length" class="shop__columns">
        <section>
          <div class="shop__row">
            <h3 class="st-section-title">推荐挂牌　{{ codes.length }} / {{ pickLimit }}</h3>
            <a-link v-if="!frozen && codes.length" :disabled="saving" @click="codes = []">清空推荐</a-link>
          </div>
          <p v-if="!frozen">按顺序展示在店铺顶部，不影响平台评级和选路。</p>
          <p v-if="!draft.picks.length">尚未选择推荐挂牌</p>
          <article v-for="({ row, code }, i) in draft.picks" :key="code" class="shop__row">
            <div>
              <b>{{ i + 1 }}. {{ row?.model_code }}</b>　@{{ code }}
              <small v-if="row?.eligible">{{ price(row) }}</small>
              <small v-else class="shop__warn">已失效，暂不展示</small>
            </div>
            <div v-if="!frozen" class="shop__actions">
              <template v-if="codes.length > 1">
                <a-button size="small" :disabled="saving || i === 0" @click="codes = movePick(codes, i, -1)">上移</a-button>
                <a-button size="small" :disabled="saving || i === codes.length - 1" @click="codes = movePick(codes, i, 1)">下移</a-button>
              </template>
              <a-link :disabled="saving" @click="codes.splice(i, 1)">移除</a-link>
            </div>
          </article>
          <template v-if="!frozen">
            <p v-if="draft.invalid" class="shop__warn">失效项恢复后会自动展示。如需保存其他修改，请先移除失效项。</p>
            <div class="shop__actions shop__save">
              <a-button type="primary" :loading="saving" :disabled="!draft.canSave" @click="save">保存推荐</a-button>
              <a-button v-if="draft.changed" :disabled="saving" @click="reset(store)">撤销修改</a-button>
            </div>
          </template>
        </section>
        <section v-if="!frozen && store.visible">
          <div class="shop__row">
            <h3 class="st-section-title">可推荐的挂牌</h3>
            <router-link to="/sell/listings">管理挂牌</router-link>
          </div>
          <p>仅限已验真且可正常供给的在售挂牌。单价按每百万 Token 计。</p>
          <a-input v-if="draft.choiceCount > size || keyword" v-model="keyword" allow-clear placeholder="搜索模型或短码" aria-label="搜索模型或短码" />
          <article v-for="row in rows" :key="row.short_code" class="shop__row">
            <div>
              <b>{{ row.model_code }}</b>　@{{ row.short_code }}
              <small>{{ price(row) }}</small>
            </div>
            <a-button type="outline" size="small" :disabled="saving || codes.length >= pickLimit" @click="codes.push(row.short_code)">添加推荐</a-button>
          </article>
          <p v-if="!draft.matches.length">{{ keyword ? '没有匹配的挂牌' : '暂无其他可推荐的挂牌' }}</p>
          <a-pagination v-if="draft.matches.length > size" v-model:current="page" simple size="small" :page-size="size" :total="draft.matches.length" />
        </section>
      </div>
    </template>
    <a-spin v-else-if="!error" />
  </section>
</template>

<style scoped>
.shop { font-size: 13px; color: var(--st-text-2); overflow-wrap: anywhere; }
.shop a[href] { color: var(--st-primary); text-decoration: none; }
.shop a[href]:hover { text-decoration: underline; }
.shop__row, .shop__actions { display: flex; align-items: center; gap: 8px 12px; flex-wrap: wrap; }
.shop__row { justify-content: space-between; min-height: 32px; }
.shop__columns { margin-top: 16px; display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 24px; }
.shop__columns section { min-width: 0; border-top: 1px solid var(--st-table-line); padding-top: 12px; }
.shop__columns section:only-child { grid-column: 1 / -1; }
.shop .st-section-title { margin: 0; }
.shop strong { font-size: 16px; color: var(--st-text-1); }
.shop article { border-bottom: 1px solid var(--st-table-line); padding: 12px 0; }
.shop small, .shop p { display: block; font-size: 12px; margin: 4px 0 0; line-height: 1.6; color: var(--st-text-3); }
.shop .shop__warn { color: var(--st-warning); }
.shop__save, .shop :deep(.arco-pagination), .shop :deep(.arco-input-wrapper) { margin-top: 12px; }
@media (max-width: 940px) {
  .shop__columns { grid-template-columns: minmax(0, 1fr); gap: 16px; }
}
</style>
