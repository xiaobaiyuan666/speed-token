<script setup lang="ts">
/**
 * 「用户留言」页签：用户点「联系平台」发来的留言（带当时所在页面和对象编号）。
 * 回复以站内信发给用户（点开回到他当时的页面）；重复、无效的可以写原因关闭（不发站内信）。运营统一待办「用户留言待回复」落到这里。
 */
import { onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import CopyText from '@/components/CopyText.vue'
import { Message } from '@arco-design/web-vue'
import { listContactRequests, replyContactRequest } from '@/api/admin/catalog-gaps'
import type { ContactItem } from '@/api/console/contact'
import EmptyState from '@/components/EmptyState.vue'
import { formatTime } from '@/utils/format'

type St = 'open' | 'replied' | 'closed'
const router = useRouter()
/** 留言来源页面：按路由表取页面名称；查不到的显示「来源页面」链接 */
function pageTitle(path: string | null | undefined): string {
  if (!path) return ''
  try {
    const r = router.resolve(path)
    if (!r.matched.length || r.matched[0].path.startsWith('/:pathMatch')) return ''
    return typeof r.meta?.title === 'string' ? r.meta.title : ''
  } catch {
    return ''
  }
}
const status = ref<St>('open')
const page = reactive({ current: 1, pageSize: 20, total: 0 })
const rows = ref<ContactItem[]>([])
const loading = ref(false)
const loadError = ref(false)
async function load() {
  loading.value = true
  try {
    const r = await listContactRequests({ status: status.value, page: page.current, page_size: page.pageSize }, { silent: true })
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

const rp = reactive({ visible: false, item: null as ContactItem | null, text: '', close: false })
function open(item: ContactItem, close: boolean) {
  Object.assign(rp, { visible: true, item, text: '', close })
}
async function send(): Promise<boolean> {
  if (!rp.item || !rp.text.trim()) {
    Message.warning(rp.close ? '请写关闭原因' : '请写回复内容')
    return false
  }
  try {
    await replyContactRequest(rp.item.id, { reply: rp.text.trim(), close: rp.close })
    Message.success(rp.close ? '已关闭' : '已回复，站内信已发给用户')
    void load()
    return true
  } catch {
    return false
  }
}
</script>

<template>
  <div>
    <a-radio-group v-model="status" type="button" class="ct-bar" @change="() => { page.current = 1; load() }">
      <a-radio value="open">待回复</a-radio>
      <a-radio value="replied">已回复</a-radio>
      <a-radio value="closed">已关闭</a-radio>
    </a-radio-group>
    <a-table size="small" :data="rows" :loading="loading" row-key="id" :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true }"
      @page-change="(p: number) => { page.current = p; load() }">
      <template #empty><EmptyState v-if="loadError" title="加载失败"><a-button @click="load()">重试</a-button></EmptyState><EmptyState v-else compact title="没有留言" /></template>
      <template #columns>
        <a-table-column title="时间" :width="150"><template #cell="{ record: x }">{{ formatTime(x.created_at, 'MM-DD HH:mm') }}</template></a-table-column>
        <a-table-column title="用户" :width="160"><template #cell="{ record: x }">{{ x.user_name }}<div class="ct-muted"><CopyText :text="x.user_id" /></div></template></a-table-column>
        <a-table-column title="主题" :width="130"><template #cell="{ record: x }">{{ x.topic_label }}</template></a-table-column>
        <a-table-column title="内容">
          <template #cell="{ record: x }">
            <div class="ct-body">{{ x.body }}</div>
            <div class="ct-muted">
              <template v-if="x.page">来源页面：<template v-if="pageTitle(x.page)">{{ pageTitle(x.page) }}</template><a-tooltip v-else :content="x.page"><span class="ct-page">其他页面</span></a-tooltip></template>
              <template v-if="x.object_ref"> · 关联编号 <CopyText :text="x.object_ref" /></template>
            </div>
            <div v-if="x.reply" class="ct-reply">{{ x.status === 'closed' ? '关闭原因' : '回复' }}：{{ x.reply }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="status === 'open'" title="操作" :width="140">
          <template #cell="{ record: x }">
            <a-button type="text" size="small" @click="open(x, false)">回复</a-button>
            <a-button type="text" size="small" @click="open(x, true)">关闭</a-button>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <a-modal :mask-closable="false" v-model:visible="rp.visible" :title="rp.close ? '关闭留言' : '回复留言'" :on-before-ok="send" unmount-on-close>
      <div v-if="rp.item" class="ct-muted ct-quote">{{ rp.item.body }}</div>
      <a-textarea v-model="rp.text" :max-length="2000" show-word-limit :auto-size="{ minRows: 4 }" :placeholder="rp.close ? '关闭原因（不通知用户），如：重复留言' : '回复内容，将以站内信发送给用户'" />
    </a-modal>
  </div>
</template>

<style scoped>
.ct-bar { margin-bottom: 12px; }
.ct-muted { font-size: 12px; color: var(--st-text-3); }
.ct-body { white-space: pre-wrap; }
.ct-reply { margin-top: 4px; font-size: 12px; color: var(--st-text-2); }
.ct-quote { margin-bottom: 8px; white-space: pre-wrap; }
</style>
