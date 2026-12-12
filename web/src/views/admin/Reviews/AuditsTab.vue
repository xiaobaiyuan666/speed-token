<script setup lang="ts">
/**
 * 免审抽查：系统上架的挂牌按比例进这里（新卖家 100%，其余 10%；平台自营不抽查）。
 * 到期时由系统按抽检结果出结论（review.listing_followups）：抽检通过且无异常记「无问题」，挂牌已被暂停或违规下架的记「强制暂停」
 * 交给暂停的处理流程，样本不足最多顺延 3 天。员工不用逐条处理；发现问题仍可随时「强制暂停」。
 */
import { onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import { decideListingAudit, listListingAudits, type ListingAudit } from '@/api/admin/reviews'
import { formatTime } from '@/utils/format'
import ReasonModal from '@/components/ReasonModal.vue'

const emit = defineEmits<{ (e: 'changed'): void }>()
const status = ref<'open' | 'done'>('open')
const rows = ref<ListingAudit[]>([])
const loading = ref(false)
const loadError = ref(false)
const page = reactive({ current: 1, pageSize: 20, total: 0 })

async function load() {
  loading.value = true
  try {
    const r = await listListingAudits({ status: status.value, page: page.current, page_size: page.pageSize }, { silent: true })
    rows.value = r.items ?? []
    page.total = r.total
    loadError.value = false
  } catch {
    rows.value = []
    loadError.value = true
  } finally {
    loading.value = false
  }
}
onMounted(load)

const pauseModal = ref({ visible: false, title: '', action: async (_r: string) => undefined as unknown })
function onPause(a: ListingAudit) {
  pauseModal.value = {
    visible: true,
    title: `强制暂停　${a.listing_name} / ${a.model_code}`,
    action: async (r: string) => {
      await decideListingAudit(a.review_id, { result: 'pause', note: r })
      Message.success('已暂停')
    },
  }
}
function onDone() {
  load()
  emit('changed')
}
const reasonText = (r: string) => (r === 'new_seller' ? '新卖家' : '随机抽查')
</script>

<template>
  <div>
    <div class="au-bar">
      <a-radio-group v-model="status" type="button" @change="() => { page.current = 1; load() }">
        <a-radio value="open">抽查期内</a-radio>
        <a-radio value="done">已出结论</a-radio>
      </a-radio-group>
      <span class="au-tip">抽查到期时系统按抽检结果出结论，无需逐条处理；发现问题可随时强制暂停。</span>
    </div>
    <a-table size="small"
      :data="rows"
      :loading="loading"
      row-key="review_id"
      :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true }"
      @page-change="(p: number) => { page.current = p; load() }"
    >
      <template #empty><EmptyState v-if="loadError" title="加载失败"><a-button @click="load()">重试</a-button></EmptyState><EmptyState v-else :title="status === 'open' ? '没有抽查期内的挂牌' : '还没有出结论的抽查'" description="" /></template>
      <template #columns>
        <a-table-column title="挂牌 / 模型" :width="220">
          <template #cell="{ record }">
            <div>{{ record.listing_name }}</div>
            <div class="au-sub st-num">{{ record.model_code }}<span v-if="record.listing_short_code"> · {{ record.listing_short_code }}</span></div>
          </template>
        </a-table-column>
        <a-table-column title="卖家" :width="160"><template #cell="{ record }">{{ record.seller_name ?? '—' }}</template></a-table-column>
        <a-table-column title="抽查原因" :width="130"><template #cell="{ record }">{{ reasonText(record.reason) }}</template></a-table-column>
        <a-table-column title="系统上架时间" :width="140"><template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'MM-DD HH:mm') }}</span></template></a-table-column>
        <a-table-column :title="status === 'open' ? '出结论时间' : '抽查期至'" :width="150">
          <template #cell="{ record }"><span class="st-num">{{ formatTime(record.due_at, 'MM-DD HH:mm') }}</span></template>
        </a-table-column>
        <a-table-column v-if="status === 'done'" title="结论" :width="220">
          <template #cell="{ record }">
            <a-tag size="small" :class="['st-tag', record.result === 'pause' ? 'st-tag--red' : 'st-tag--green']">{{ record.result === 'pause' ? '强制暂停' : '无问题' }}</a-tag>
            <span class="au-sub">{{ record.handled_by ?? '系统' }} {{ record.note }}</span>
          </template>
        </a-table-column>
        <a-table-column v-else title="操作" :width="120" fixed="right">
          <template #cell="{ record }">
            <a-button type="text" size="small" status="danger" @click="onPause(record)">强制暂停</a-button>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <ReasonModal
      :min-length="2"
      audit
      v-model:visible="pauseModal.visible"
      :title="pauseModal.title"
      tip="仅暂停此挂牌，立即停止接单，卖家将收到暂停原因。"
      label="暂停原因"
      ok-text="强制暂停"
      danger
      :quick="['抽查发现模型一致性存疑', '抽查发现计量偏差', '名称或简介与实际不符']"
      :action="pauseModal.action"
      @done="onDone"
    />
  </div>
</template>

<style scoped>
.au-bar { display: flex; gap: 12px; align-items: center; margin-bottom: 12px; flex-wrap: wrap; }
.au-tip { font-size: 12px; color: var(--st-text-3); }
.au-sub { font-size: 12px; color: var(--st-text-3); margin-left: 4px; }
</style>
