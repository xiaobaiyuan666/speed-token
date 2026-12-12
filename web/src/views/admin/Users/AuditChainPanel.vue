<script setup lang="ts">
/**
 * 审计日志页签顶部的「审计日志防篡改校验」区块（仅超管）：
 * 概况（已存证记录数、最近存证日期、未存档天数）；链尾、每日校验值与存档状态收在「存证明细」；任选区间（最长 92 天）重算校验。
 * 接口：GET /api/admin/audit/chain、GET /api/admin/audit/chain/verify?from=&to=（北京日期，含两端）。
 */
import { computed, onMounted, ref } from 'vue'
import { getAuditChain, verifyAuditChain, type AuditChainRoot, type AuditChainStatus, type AuditChainVerify } from '@/api/admin/audit-chain'
import { formatTime } from '@/utils/format'
import { BREAK_KIND_LABEL, STORAGE_LABEL, bjDay, checkRange, shortHash, verifySummary } from './audit-chain'

const status = ref<AuditChainStatus | null>(null)
const roots = ref<AuditChainRoot[]>([])
const loading = ref(false)
const loadError = ref('')
const range = ref<string[]>([bjDay(-7), bjDay(-1)])
const verifying = ref(false)
const rangeError = ref('')
const result = ref<AuditChainVerify | null>(null)
const showRoots = ref(false)
const breakRows = computed(() => (result.value?.breaks ?? []).map((b) => ({ ...b, key: `${b.chain_seq}-${b.kind}` })))

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await getAuditChain({ silent: true })
    status.value = r.status
    roots.value = r.roots ?? []
  } catch {
    loadError.value = '加载失败'
  } finally {
    loading.value = false
  }
}

async function verify() {
  const [from, to] = range.value
  rangeError.value = checkRange(from ?? '', to ?? '')
  if (rangeError.value) return
  verifying.value = true
  try {
    result.value = await verifyAuditChain(from, to)
  } catch {
    result.value = null
  } finally {
    verifying.value = false
  }
}

onMounted(load)
</script>

<template>
  <div class="ac">
    <div class="ac__head">
      <div>
        <span class="ac__title">审计日志防篡改校验</span>
        <span class="ac__sub">审计日志每日生成校验值并另行存档，可随时校验记录是否被修改或删除。</span>
      </div>
      <a-button size="mini" :loading="loading" @click="load">刷新</a-button>
    </div>
    <a-alert v-if="loadError" type="error">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
    <div v-if="status" class="ac__stats">
      <div><span class="ac__k">已存证记录数</span><span class="st-num">{{ status.sealed_rows }}</span></div>
      <div><span class="ac__k">最近存证日期</span>{{ status.last_root_day || '—' }}</div>
      <div>
        <span class="ac__k">未存档天数</span>
        <span class="st-num" :class="{ 'ac__warn': status.roots_unpublished > 0 }">{{ status.roots_unpublished }} 天</span>
      </div>
      <a-link @click="showRoots = !showRoots">{{ showRoots ? '收起' : '查看' }}存证明细</a-link>
    </div>
    <div v-if="status && showRoots" class="ac__stats ac__detail">
      <div>
        <span class="ac__k">待存证</span><span class="st-num">{{ status.unsealed_rows }}</span>
        <span v-if="status.oldest_unsealed_created_at" class="ac__sub">（最早 {{ formatTime(status.oldest_unsealed_created_at) }}）</span>
      </div>
      <div><span class="ac__k">最新记录</span><span class="st-num">#{{ status.last_seq }}</span> <span class="st-num ac__hash">{{ shortHash(status.last_hash) }}</span></div>
    </div>
    <a-table v-if="showRoots" :data="roots" row-key="day" size="small" :pagination="false" :scroll="{ x: 860, y: 280 }" class="ac__roots">
      <template #columns>
        <a-table-column title="日期" data-index="day" :width="110" />
        <a-table-column title="当天条数" :width="90" align="right"><template #cell="{ record }"><span class="st-num">{{ record.row_count }}</span></template></a-table-column>
        <a-table-column title="截至记录" :width="90" align="right"><template #cell="{ record }"><span class="st-num">#{{ record.last_seq }}</span></template></a-table-column>
        <a-table-column title="校验值"><template #cell="{ record }"><span class="st-num ac__hash" :title="record.root_hash">{{ shortHash(record.root_hash) }}</span></template></a-table-column>
        <a-table-column title="存档" :width="120">
          <template #cell="{ record }">
            <a-tag v-if="record.storage_key" color="green" size="small">已存档</a-tag>
            <a-tag v-else color="orange" size="small">未存档</a-tag>
          </template>
        </a-table-column>
      </template>
      <template #empty><div class="ac__sub">暂无存证记录（每日结束后生成）</div></template>
    </a-table>

    <div class="ac__verify">
      <span class="ac__k">校验区间</span>
      <a-range-picker v-model="range" value-format="YYYY-MM-DD" style="width: 240px" />
      <a-button type="primary" size="small" :loading="verifying" @click="verify">校验</a-button>
      <span v-if="rangeError" class="ac__err">{{ rangeError }}</span>
    </div>
    <template v-if="result">
      <a-alert :type="result.ok ? 'success' : 'error'" class="ac__result">{{ verifySummary(result) }}</a-alert>
      <a-table v-if="breakRows.length" :data="breakRows" row-key="key" size="small" :pagination="false" class="ac__roots">
        <template #columns>
          <a-table-column title="记录序号" :width="90"><template #cell="{ record }"><span class="st-num">#{{ record.chain_seq }}</span></template></a-table-column>
          <a-table-column title="审计 ID" :width="200"><template #cell="{ record }"><span class="st-num">{{ record.audit_id || '—' }}</span></template></a-table-column>
          <a-table-column title="问题" :width="180"><template #cell="{ record }">{{ BREAK_KIND_LABEL[record.kind as keyof typeof BREAK_KIND_LABEL] }}</template></a-table-column>
          <a-table-column title="说明" data-index="detail" />
        </template>
      </a-table>
      <a-table :data="result.days" row-key="day" size="small" :pagination="false" :scroll="{ y: 260 }" class="ac__roots">
        <template #columns>
          <a-table-column title="日期" data-index="day" :width="110" />
          <a-table-column title="条数" :width="80" align="right"><template #cell="{ record }"><span class="st-num">{{ record.row_count }}</span></template></a-table-column>
          <a-table-column title="重算校验值"><template #cell="{ record }"><span class="st-num ac__hash" :title="record.recomputed_root">{{ shortHash(record.recomputed_root) }}</span></template></a-table-column>
          <a-table-column title="存证校验值" :width="120">
            <template #cell="{ record }">
              <span v-if="record.stored_match === null" class="ac__sub">未生成</span>
              <a-tag v-else :color="record.stored_match ? 'green' : 'red'" size="small">{{ record.stored_match ? '一致' : '不一致' }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="存证文件" :width="130">
            <template #cell="{ record }">
              <a-tooltip :content="record.storage_detail || STORAGE_LABEL[record.storage as keyof typeof STORAGE_LABEL].label">
                <a-tag :color="STORAGE_LABEL[record.storage as keyof typeof STORAGE_LABEL].color" size="small">{{ STORAGE_LABEL[record.storage as keyof typeof STORAGE_LABEL].label }}</a-tag>
              </a-tooltip>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </template>
  </div>
</template>

<style scoped>
.ac { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 12px; margin-bottom: 16px; }
.ac__head { display: flex; justify-content: space-between; align-items: flex-start; gap: 12px; margin-bottom: 8px; }
.ac__title { font-weight: 600; margin-right: 8px; }
.ac__sub { font-size: 12px; color: var(--st-text-3); }
.ac__stats { display: flex; flex-wrap: wrap; gap: 8px 24px; align-items: center; font-size: 13px; }
.ac__k { color: var(--st-text-3); margin-right: 6px; }
.ac__hash { font-family: var(--st-mono); font-size: 12px; }
.ac__warn { color: rgb(var(--orange-6)); }
.ac__err { color: rgb(var(--red-6)); font-size: 12px; }
.ac__verify { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-top: 12px; }
.ac__result { margin-top: 10px; }
.ac__roots { margin-top: 8px; }
.ac__detail { margin-top: 8px; }
</style>
