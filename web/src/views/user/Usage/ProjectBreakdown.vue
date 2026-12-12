<script setup lang="ts">
/**
 * 按项目汇总：一个账号下多个项目时，按项目看各自用了多少（请求当时 Key 所属的项目；未分组单列一行）。
 * 数据：GET /api/console/buy/usage?group_by=project（读明细），随时间、模型、Key、挂牌筛选联动。点某一行 = 用这个项目筛选下面的明细。
 * 账号还没有项目、这段时间也没有记在项目名下的用量时不显示。
 */
import { computed, ref, watch } from 'vue'
import Money from '@/components/Money.vue'
import { getUsage, type UsageItem } from '@/api/console/usage'
import { formatNumber, formatPercent, formatTokensShort } from '@/utils/format'
import { UNASSIGNED } from '@/utils/projects'
import { errMsg } from './util'

const props = defineProps<{ from: string; to: string; model?: string; keyId?: string; listingId?: string; reloadToken: number; active?: string; hasProjects: boolean }>()
const emit = defineEmits<{ pick: [value: string] }>()

const items = ref<UsageItem[]>([])
const loading = ref(false)
const err = ref('')
const open = ref(true)

async function load() {
  if (!props.hasProjects) return
  loading.value = true
  err.value = ''
  try {
    const r = await getUsage(
      { from: props.from, to: props.to, model: props.model || undefined, key: props.keyId || undefined, listing_id: props.listingId || undefined, group_by: 'project' },
      { silent: true },
    )
    items.value = (r.items ?? []).filter((x) => x.req_n > 0)
  } catch (e) {
    err.value = errMsg(e, '按项目汇总加载失败')
  } finally {
    loading.value = false
  }
}
watch(() => [props.from, props.to, props.model, props.keyId, props.listingId, props.reloadToken, props.hasProjects], load, { immediate: true })

const visible = computed(() => props.hasProjects || items.value.some((x) => !x.unassigned))
const valueOf = (it: UsageItem) => (it.unassigned || !it.project_id ? UNASSIGNED : it.project_id)
const rows = computed(() => items.value.map((x) => ({ ...x, rk: valueOf(x) })))
const labelOf = (it: UsageItem) => (it.unassigned || !it.project_id ? '未分组' : it.project_name ?? it.project_id)
</script>

<template>
  <div v-if="visible" class="st-card pb">
    <div class="pb__head">
      <div class="pb__title">按项目</div>
      <span class="pb__muted">按请求时 Key 所属项目统计</span>
      <router-link to="/buy/projects" class="pb__link">管理项目</router-link>
      <a-button type="text" size="mini" class="pb__toggle" @click="open = !open">{{ open ? '收起' : '展开' }}</a-button>
    </div>
    <template v-if="open">
      <a-alert v-if="err" type="error">{{ err }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>
      <a-table v-else :data="rows" :loading="loading" :pagination="false" size="small" :bordered="false" row-key="rk">
        <template #empty><div class="pb__muted">这段时间没有调用</div></template>
        <template #columns>
          <a-table-column title="项目">
            <template #cell="{ record }">
              <a class="pb__name" :class="{ 'pb__name--on': active === valueOf(record) }" @click="emit('pick', valueOf(record))">{{ labelOf(record) }}</a>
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
.pb__head { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; margin-bottom: 8px; }
.pb__title { font-weight: 600; }
.pb__muted { color: var(--st-text-3); font-size: 12px; }
.pb__link { font-size: 12px; }
.pb__toggle { margin-left: auto; }
.pb__name { cursor: pointer; color: var(--st-primary); }
.pb__name--on { font-weight: 600; text-decoration: underline; }
</style>
