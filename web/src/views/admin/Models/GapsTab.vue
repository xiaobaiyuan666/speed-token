<script setup lang="ts">
/**
 * 「待收录模型」页签：卖家申请收录的模型，以及卖家接口已提供、目录尚未收录的模型，
 * 按「有卖家申请 → 申请卖家数 → 出现次数」排序。只读汇总，不影响上架。
 * 「加入目录」打开新建模型（预填模型名），保存后打开接入进度清单。不收录须填原因，可随时恢复。
 * 去掉前缀等写法差异后像目录里已有模型的（如 mock-gpt-4o → gpt-4o），写「可能是」并可一键「设为别名」。
 */
import { onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { aliasCatalogGap, ignoreCatalogGap, listCatalogGaps, reopenCatalogGap, type CatalogGap, type GapStatus } from '@/api/admin/catalog-gaps'
import EmptyState from '@/components/EmptyState.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { formatTime } from '@/utils/format'

const emit = defineEmits<{ start: [name: string]; view: [code: string] }>()
const status = ref<GapStatus>('open')
const page = reactive({ current: 1, pageSize: 20, total: 0 })
const rows = ref<CatalogGap[]>([])
const loading = ref(false)
const loadError = ref(false)
async function load() {
  loading.value = true
  try {
    const r = await listCatalogGaps({ status: status.value, page: page.current, page_size: page.pageSize }, { silent: true })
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
function onStatus() {
  page.current = 1
  void load()
}

const ign = reactive({ visible: false, name: '' })
async function doIgnore(note: string) {
  await ignoreCatalogGap(ign.name, note)
  Message.success('已设为不收录')
  void load()
}
async function reopen(g: CatalogGap) {
  try {
    await reopenCatalogGap(g.name)
    Message.success('已恢复为待处理')
    void load()
  } catch {
    /* 已提示 */
  }
}
const aliasBusy = ref('')
async function setAlias(g: CatalogGap, code: string) {
  aliasBusy.value = g.name
  try {
    await aliasCatalogGap(g.name, code)
    Message.success(`已把 ${g.name} 设为 ${code} 的别名`)
    void load()
  } catch {
    /* 已提示 */
  } finally {
    aliasBusy.value = ''
  }
}
defineExpose({ reload: load })
</script>

<template>
  <div>
    <div class="gp-bar">
      <a-radio-group v-model="status" type="button" @change="onStatus">
        <a-radio value="open">待处理</a-radio>
        <a-radio value="added">已收录</a-radio>
        <a-radio value="ignored">不收录</a-radio>
      </a-radio-group>
      <span class="gp-muted">卖家申请收录的模型，以及卖家接口已提供、目录尚未收录的模型。</span>
    </div>
    <a-table size="small" :data="rows" :loading="loading" row-key="name" :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true }"
      @page-change="(p: number) => { page.current = p; load() }">
      <template #empty><EmptyState v-if="loadError" title="加载失败"><a-button @click="load()">重试</a-button></EmptyState><EmptyState v-else compact title="暂无待收录模型" /></template>
      <template #columns>
        <a-table-column title="上游模型名">
          <template #cell="{ record: g }">
            <span class="st-num">{{ g.name }}</span>
            <a-tag v-if="g.requested" size="small" class="st-tag st-tag--orange">卖家申请</a-tag>
            <div v-for="n in g.notes" :key="n" class="gp-muted">「{{ n }}」</div>
            <div v-if="status === 'open' && g.suggestions?.length" class="gp-sugg">
              可能是：
              <template v-for="c in g.suggestions" :key="c.model_code">
                <a-popconfirm :content="`把 ${g.name} 设为 ${c.model_code} 的别名？买家和卖家用这个名字时都按 ${c.display_name} 处理。`" @ok="setAlias(g, c.model_code)">
                  <a-button type="text" size="mini" :loading="aliasBusy === g.name">{{ c.display_name }}（设为别名）</a-button>
                </a-popconfirm>
              </template>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="申请卖家数" :width="100"><template #cell="{ record: g }">{{ g.sellers }}</template></a-table-column>
        <a-table-column title="出现次数" :width="100"><template #cell="{ record: g }">{{ g.occurrences }}</template></a-table-column>
        <a-table-column title="最近出现" :width="150"><template #cell="{ record: g }">{{ formatTime(g.last_seen_at, 'MM-DD HH:mm') }}</template></a-table-column>
        <a-table-column v-if="status !== 'open'" title="处理" :width="200">
          <template #cell="{ record: g }">
            <span v-if="g.model_code" class="st-num">已收录为 {{ g.model_code }}</span>
            <span v-else class="gp-muted">{{ g.note ?? '—' }}</span>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="210">
          <template #cell="{ record: g }">
            <a-space :size="2">
              <template v-if="status === 'open'">
                <a-button type="text" size="small" @click="emit('start', g.name)">加入目录</a-button>
                <a-button type="text" size="small" @click="Object.assign(ign, { visible: true, name: g.name })">不收录</a-button>
              </template>
              <a-button v-else-if="status === 'added' && g.model_code" type="text" size="small" @click="emit('view', g.model_code)">接入进度</a-button>
              <a-button v-else-if="status === 'ignored'" type="text" size="small" @click="reopen(g)">恢复</a-button>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <ReasonModal v-model:visible="ign.visible" :title="`不收录 ${ign.name}`" label="不收录的原因" :max-length="200" :submit="doIgnore" />
  </div>
</template>

<style scoped>
.gp-bar { display: flex; align-items: center; gap: 12px; margin-bottom: 12px; flex-wrap: wrap; }
.gp-muted { font-size: 12px; color: var(--st-text-3); }
.gp-sugg { font-size: 12px; color: var(--st-text-2); margin-top: 2px; }
</style>
