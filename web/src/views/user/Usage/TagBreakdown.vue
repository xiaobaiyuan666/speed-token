<script setup lang="ts">
/**
 * 按用量标签汇总：团队共用一个 Key 时，按调用方自己打的标签看各自用了多少。
 * 数据：GET /api/console/buy/usage?group_by=tag（读明细，最多列 200 个标签，其余合并为「其他标签」），随时间、模型、Key、挂牌筛选联动。
 * 标签来源：请求头 X-ST-Tag，没带时取请求体 user（/v1/messages 另认 metadata.user_id）；都不会转发给卖家。
 * 点某一行 = 用这个标签筛选下面的明细。
 */
import { computed, ref, watch } from 'vue'
import Money from '@/components/Money.vue'
import { getUsage, type UsageItem } from '@/api/console/usage'
import { formatNumber, formatPercent, formatTokensShort } from '@/utils/format'
import { errMsg } from './util'
import { UNTAGGED, hasTagged, tagLabel } from './tags'

const props = defineProps<{ from: string; to: string; model?: string; keyId?: string; listingId?: string; reloadToken: number; active?: string }>()
const emit = defineEmits<{ pick: [value: string] }>()

const items = ref<UsageItem[]>([])
const loading = ref(false)
const err = ref('')
const open = ref(true)

async function load() {
  loading.value = true
  err.value = ''
  try {
    const r = await getUsage(
      { from: props.from, to: props.to, model: props.model || undefined, key: props.keyId || undefined, listing_id: props.listingId || undefined, group_by: 'tag' },
      { silent: true },
    )
    items.value = (r.items ?? []).filter((x) => x.req_n > 0)
  } catch (e) {
    err.value = errMsg(e, '按标签汇总加载失败')
  } finally {
    loading.value = false
  }
}
watch(() => [props.from, props.to, props.model, props.keyId, props.listingId, props.reloadToken], load, { immediate: true })

const tagged = computed(() => hasTagged(items.value))
const rows = computed(() => items.value.map((x) => ({ ...x, rk: x.other ? '\u0000other' : (x.tag ?? '') })))
const valueOf = (it: UsageItem) => (it.other ? '' : it.tag ? it.tag : UNTAGGED)
function pick(it: UsageItem) {
  if (it.other) return
  emit('pick', valueOf(it))
}
</script>

<template>
  <div class="st-card tb">
    <div class="tb__head">
      <div class="tb__title">按标签</div>
      <span class="tb__muted">通过请求头 <code>X-ST-Tag</code> 为调用设置标签，标签仅自己可见。</span>
      <a-button type="text" size="mini" class="tb__toggle" @click="open = !open">{{ open ? '收起' : '展开' }}</a-button>
    </div>
    <template v-if="open">
      <a-alert v-if="err" type="error">{{ err }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>
      <div v-else-if="!loading && !tagged" class="tb__empty">
        暂无带标签的调用，标签设置方法见<router-link to="/docs/headers">开发者文档</router-link>。
      </div>
      <a-table v-else :data="rows" :loading="loading" :pagination="false" size="small" :bordered="false" row-key="rk" :scroll="{ y: 320 }">
        <template #columns>
          <a-table-column title="标签">
            <template #cell="{ record }">
              <a v-if="!record.other" class="tb__tag" :class="{ 'tb__tag--on': active === valueOf(record) }" @click="pick(record)">{{ tagLabel(record) }}</a>
              <span v-else class="tb__muted">{{ tagLabel(record) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="请求数" :width="90" align="right"><template #cell="{ record }"><span class="st-num">{{ formatNumber(record.req_n) }}</span></template></a-table-column>
          <a-table-column title="成功率" :width="80" align="right">
            <template #cell="{ record }"><span class="st-num">{{ record.success_rate_ppm === null ? '—' : formatPercent(record.success_rate_ppm / 1_000_000) }}</span></template>
          </a-table-column>
          <a-table-column title="Token" :width="90" align="right"><template #cell="{ record }"><span class="st-num">{{ formatTokensShort(record.total_tokens) }}</span></template></a-table-column>
          <a-table-column title="消费金额" :width="120" align="right"><template #cell="{ record }"><Money :value="record.cost_micros" /></template></a-table-column>
          <a-table-column title="占比" :width="80" align="right">
            <template #cell="{ record }"><span class="st-num">{{ record.share_ppm === null ? '—' : formatPercent(record.share_ppm / 1_000_000) }}</span></template>
          </a-table-column>
        </template>
      </a-table>
    </template>
  </div>
</template>

<style scoped>
.tb__head { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; margin-bottom: 8px; }
.tb__title { font-weight: 600; }
.tb__muted { color: var(--st-text-3); font-size: 12px; }
.tb__toggle { margin-left: auto; }
.tb__empty { font-size: 13px; color: var(--st-text-2); line-height: 1.7; }
.tb__tag { cursor: pointer; color: var(--st-primary); word-break: break-all; }
.tb__tag--on { font-weight: 600; text-decoration: underline; }
code { font-size: 12px; padding: 0 4px; background: var(--st-fill-2, rgba(0, 0, 0, 0.04)); border-radius: 3px; }
</style>
