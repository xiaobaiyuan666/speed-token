<script setup lang="ts">
/**
 * 「内容安全 › 词库」：平台敏感词库的列表、搜索、新增、批量导入、停用 / 启用。
 * 词条存规范化后的形式（大小写、全角半角、空白与分隔符已统一）；分类即命中标签，界面显示中文。
 * 改动写审计；本实例立即生效，其他 api 实例 60 秒内生效。平台不内置词表，由运营导入。
 */
import { reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import { addWord, importWords, listWords, updateWord, type WordCategory, type WordImportResult, type WordItem } from '@/api/admin/content-safety'
import { formatTime } from '@/utils/format'
import { IMPORT_MAX_LINES, WORD_CATEGORIES, WORD_CATEGORY, importLineCount, importTextError } from '@/utils/content-safety'
import { toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import { useAutoQuery } from '@/composables/auto-query'

const props = defineProps<{ canEdit: boolean }>()

const filters = reactive<{ q: string; category: WordCategory | ''; enabled: '' | 'true' | 'false' }>({ q: '', category: '', enabled: '' })
const list = usePaged<WordItem>((pq) =>
  listWords({ ...pq, q: filters.q.trim() || undefined, category: filters.category || undefined, enabled: filters.enabled || undefined }),
)
function reset() {
  Object.assign(filters, { q: '', category: '', enabled: '' })
  list.reload()
  listQuery.sync()
}
const catOpts = WORD_CATEGORIES.map((value) => ({ value, label: WORD_CATEGORY[value] }))

/* ---- 新增 ---- */
const addVisible = ref(false)
const addForm = reactive<{ word: string; category: WordCategory; note: string }>({ word: '', category: 'other', note: '' })
const addErr = ref('')
function openAdd() {
  Object.assign(addForm, { word: '', category: 'other', note: '' })
  addErr.value = ''
  addVisible.value = true
}
async function submitAdd() {
  const w = addForm.word.trim()
  if (!w) {
    addErr.value = '请填写词条'
    return false
  }
  if ([...w].length > 64) {
    addErr.value = '词条最多 64 字'
    return false
  }
  try {
    await addWord({ word: w, category: addForm.category, note: addForm.note.trim() || undefined })
    Message.success('已新增')
    list.reload()
    return true
  } catch (e) {
    toastErr(e)
    return false
  }
}

/* ---- 批量导入 ---- */
const impVisible = ref(false)
const impText = ref('')
const impCat = ref<WordCategory>('other')
const impErr = ref('')
const impResult = ref<WordImportResult | null>(null)
function openImport() {
  impText.value = ''
  impCat.value = 'other'
  impErr.value = ''
  impResult.value = null
  impVisible.value = true
}
async function submitImport() {
  impErr.value = importTextError(impText.value)
  if (impErr.value) return false
  try {
    impResult.value = await importWords({ text: impText.value, default_category: impCat.value })
    Message.success(`已导入 ${impResult.value.added} 个词`)
    list.reload()
    // 有出错行时留在弹窗里给出行号
    return impResult.value.bad_lines.length === 0
  } catch (e) {
    toastErr(e)
    return false
  }
}

/* ---- 停用 / 启用、改分类 ---- */
const busyId = ref('')
async function toggle(r: WordItem) {
  busyId.value = r.id
  try {
    await updateWord(r.id, { enabled: !r.enabled })
    Message.success(r.enabled ? '已停用' : '已启用')
    list.load()
  } catch (e) {
    toastErr(e)
  } finally {
    busyId.value = ''
  }
}
async function changeCategory(r: WordItem, c: WordCategory) {
  if (c === r.category) return
  busyId.value = r.id
  try {
    await updateWord(r.id, { category: c })
    Message.success('分类已修改')
    list.load()
  } catch (e) {
    toastErr(e)
  } finally {
    busyId.value = ''
  }
}

defineExpose({ reload: () => list.reload() })
list.reload()
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.category, filters.enabled], text: () => [filters.q], run: () => list.reload() })
</script>

<template>
  <div>
    <div class="wt-tip">
      匹配时忽略大小写、全半角与空格符号，同时检查输入与输出；修改约 1 分钟内生效，停用的词条可随时启用。
    </div>
    <a-form :model="filters" layout="inline" class="wt-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
      <a-form-item label="词条"><a-input v-model="filters.q" allow-clear placeholder="搜索" style="width: 180px" /></a-form-item>
      <a-form-item label="分类"><a-select v-model="filters.category" :options="catOpts" allow-clear placeholder="全部" style="width: 130px" /></a-form-item>
      <a-form-item label="状态">
        <a-select v-model="filters.enabled" allow-clear placeholder="全部" style="width: 110px">
          <a-option value="true">启用</a-option>
          <a-option value="false">已停用</a-option>
        </a-select>
      </a-form-item>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
        </a-space>
      </a-form-item>
      <a-form-item v-if="props.canEdit" class="wt-ops">
        <a-space>
          <a-button type="primary" @click="openAdd">新增词条</a-button>
          <a-button @click="openImport">批量导入</a-button>
        </a-space>
      </a-form-item>
    </a-form>

    <a-table size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 900 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="词条" :width="220">
          <template #cell="{ record }"><span class="wt-word" :class="{ 'wt-off': !record.enabled }">{{ record.word }}</span></template>
        </a-table-column>
        <a-table-column title="分类" :width="150">
          <template #cell="{ record }">
            <a-select
              v-if="props.canEdit"
              :model-value="record.category"
              :options="catOpts"
              size="mini"
              style="width: 120px"
              :loading="busyId === record.id"
              @change="(v: unknown) => changeCategory(record, v as WordCategory)"
            />
            <span v-else>{{ record.category_label || WORD_CATEGORY[record.category as WordCategory] || record.category }}</span>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="90">
          <template #cell="{ record }">
            <a-tag size="small" :class="['st-tag', record.enabled ? 'st-tag--green' : 'st-tag--gray']">{{ record.enabled ? '启用' : '已停用' }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="备注"><template #cell="{ record }">{{ record.note || '—' }}</template></a-table-column>
        <a-table-column title="录入" :width="170">
          <template #cell="{ record }">
            <div>{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</div>
            <div class="wt-sub">{{ record.created_by || '—' }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="props.canEdit" title="操作" :width="80" fixed="right">
          <template #cell="{ record }">
            <a-button type="text" size="small" :status="record.enabled ? 'danger' : 'normal'" :loading="busyId === record.id" @click="toggle(record)">
              {{ record.enabled ? '停用' : '启用' }}
            </a-button>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="暂无词条" description="请新增或批量导入词条" compact />
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="addVisible" title="新增词条" :on-before-ok="submitAdd" ok-text="新增" unmount-on-close>
      <a-form :model="addForm" layout="vertical">
        <a-form-item label="词条" required :validate-status="addErr ? 'error' : undefined" :help="addErr || '相同词条不可重复添加'">
          <a-input v-model="addForm.word" :max-length="64" show-word-limit @input="addErr = ''" />
        </a-form-item>
        <a-form-item label="分类" required><a-select v-model="addForm.category" :options="catOpts" /></a-form-item>
        <a-form-item label="备注"><a-input v-model="addForm.note" :max-length="200" show-word-limit /></a-form-item>
      </a-form>
    </a-modal>

    <a-modal :mask-closable="false" v-model:visible="impVisible" title="批量导入词条" :on-before-ok="submitImport" ok-text="导入" width="min(640px, 100vw)" unmount-on-close>
      <a-form layout="vertical" :model="{}">
        <a-form-item
          label="词条（每行一个词，可带分类）"
          :validate-status="impErr ? 'error' : undefined"
          :help="impErr || `每行一个词条，可用逗号附加分类，如「xxx,违禁违法」；未指定分类时使用默认分类；单次最多 ${IMPORT_MAX_LINES} 行，重复词条自动跳过。`"
        >
          <a-textarea v-model="impText" :auto-size="{ minRows: 8, maxRows: 16 }" class="wt-mono" @input="impErr = ''" />
        </a-form-item>
        <a-form-item label="默认分类"><a-select v-model="impCat" :options="catOpts" style="width: 160px" /></a-form-item>
        <div class="wt-sub">有效行 {{ importLineCount(impText) }}</div>
        <a-alert v-if="impResult" :type="impResult.bad_lines.length ? 'warning' : 'success'" class="wt-res">
          新增 {{ impResult.added }}，已存在跳过 {{ impResult.skipped_duplicate }}
          <template v-if="impResult.bad_lines.length">；出错的行：{{ impResult.bad_lines.slice(0, 50).join('、') }}{{ impResult.bad_lines.length > 50 ? ' …' : '' }}（分类无效、词条为空或超过 64 字）</template>
        </a-alert>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.wt-tip { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; line-height: 20px; }
.wt-filter { margin-bottom: 12px; row-gap: 8px; }
.wt-ops { margin-left: auto; }
.wt-word { font-family: var(--st-mono); }
.wt-off { color: var(--st-text-3); text-decoration: line-through; }
.wt-sub { font-size: 12px; color: var(--st-text-3); }
.wt-mono :deep(textarea) { font-family: var(--st-mono); font-size: 13px; }
.wt-res { margin-top: 8px; }
</style>
