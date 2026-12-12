<script setup lang="ts">
/** 「公告与协议」页签（运营、超管）：发布与撤回公告；登记用户服务协议、卖家协议、隐私政策的新版本和生效时间。 */
import { onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import EmptyState from '@/components/EmptyState.vue'
import {
  createAgreementVersion,
  createAnnouncement,
  listAgreementVersions,
  listAnnouncements,
  publishAnnouncement,
  withdrawAnnouncement,
  type AgreementVersionAdmin,
  type Announcement,
} from '@/api/admin/users'
import { formatTime } from '@/utils/format'
import { toastErr, type LabelMap } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'

const ANN_STATUS: LabelMap = {
  draft: { label: '草稿', color: 'gray' },
  published: { label: '已发布', color: 'green' },
  withdrawn: { label: '已撤回', color: 'gray' },
}
const KIND: Record<string, string> = { user_service: '用户服务协议', seller: '卖家服务协议', privacy: '隐私政策' }

const anns = usePaged<Announcement>((pq) => listAnnouncements(pq))
const agrs = usePaged<AgreementVersionAdmin>((pq) => listAgreementVersions(pq))

// ---- 公告 ----
const annVisible = ref(false)
const af = reactive({ title: '', content: '', publish: true })
const aerr = reactive<Record<string, string>>({})
const annSaving = ref(false)
function openAnn() {
  Object.assign(af, { title: '', content: '', publish: true })
  Object.keys(aerr).forEach((k) => delete aerr[k])
  annVisible.value = true
}
async function saveAnn() {
  Object.keys(aerr).forEach((k) => delete aerr[k])
  if (!af.title.trim() || af.title.trim().length > 100) aerr.title = '标题 1–100 字'
  if (!af.content.trim()) aerr.content = '请填写正文'
  if (Object.keys(aerr).length) return false
  annSaving.value = true
  try {
    await createAnnouncement({ title: af.title.trim(), content: af.content.trim(), publish: af.publish }, { silent: true })
    Message.success(af.publish ? '公告已发布' : '已存为草稿')
    anns.reload()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    annSaving.value = false
  }
}
const busyId = ref('')
async function publish(a: Announcement) {
  busyId.value = a.id
  try {
    await publishAnnouncement(a.id, { silent: true })
    Message.success('已发布')
    anns.load()
  } catch (e) {
    toastErr(e)
  } finally {
    busyId.value = ''
  }
}
const withdrawVisible = ref(false)
const withdrawTarget = ref<Announcement | null>(null)
function openWithdraw(a: Announcement) {
  withdrawTarget.value = a
  withdrawVisible.value = true
}
async function doWithdraw(reason: string) {
  if (!withdrawTarget.value) return
  try {
    await withdrawAnnouncement(withdrawTarget.value.id, { reason }, { silent: true })
    Message.success('已撤回')
    anns.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 协议 ----
const agrVisible = ref(false)
const gf = reactive<{ kind: AgreementVersionAdmin['kind']; version: string; content: string; effective_from: string }>({
  kind: 'user_service',
  version: '',
  content: '',
  effective_from: '',
})
const gerr = reactive<Record<string, string>>({})
const agrSaving = ref(false)
function openAgr() {
  Object.assign(gf, { kind: 'user_service', version: '', content: '', effective_from: '' })
  Object.keys(gerr).forEach((k) => delete gerr[k])
  agrVisible.value = true
}
async function saveAgr() {
  Object.keys(gerr).forEach((k) => delete gerr[k])
  if (!/^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$/.test(gf.version.trim())) gerr.version = '版本号 1–32 位，只含字母、数字、点、下划线、横线'
  if (!gf.content.trim()) gerr.content = '请填写协议正文（Markdown）'
  if (gf.effective_from && dayjs(gf.effective_from).isBefore(dayjs().subtract(5, 'minute'))) gerr.effective_from = '生效时间不能早于当前时间'
  if (Object.keys(gerr).length) return false
  agrSaving.value = true
  try {
    await createAgreementVersion(
      {
        kind: gf.kind,
        version: gf.version.trim(),
        content: gf.content.trim(),
        effective_from: gf.effective_from ? dayjs(gf.effective_from).toISOString() : undefined,
      },
      { silent: true },
    )
    Message.success('新版本已登记')
    agrs.reload()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    agrSaving.value = false
  }
}

onMounted(() => {
  anns.reload()
  agrs.reload()
})
</script>

<template>
  <div>
    <div class="ct-head">
      <div class="st-section-title">公告</div>
      <a-button type="primary" size="small" @click="openAnn"><template #icon><icon-plus /></template>新建公告</a-button>
    </div>
    <a-table size="small" row-key="id" :data="anns.items.value" :loading="anns.loading.value" :pagination="anns.pager" @page-change="anns.onPageChange" @page-size-change="anns.onPageSizeChange">
      <template #columns>
        <a-table-column title="标题">
          <template #cell="{ record }">
            <div>{{ record.title }}</div>
            <div class="ct-sub ct-clip">{{ record.content }}</div>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="90"><template #cell="{ record }"><LabelTag :map="ANN_STATUS" :value="record.status" /></template></a-table-column>
        <a-table-column title="发布时间" :width="170"><template #cell="{ record }">{{ formatTime(record.published_at) }}</template></a-table-column>
        <a-table-column title="创建" :width="160"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
        <a-table-column title="操作" :width="100">
          <template #cell="{ record }">
            <a-button v-if="record.status === 'draft'" type="text" size="small" :loading="busyId === record.id" @click="publish(record)">发布</a-button>
            <a-button v-else-if="record.status === 'published'" type="text" size="small" status="danger" @click="openWithdraw(record)">撤回</a-button>
            <span v-else class="ct-sub">—</span>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="anns.error.value" title="加载失败"><a-button @click="anns.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="暂无公告" compact />
      </template>
    </a-table>

    <div class="ct-head ct-gap">
      <div class="st-section-title">协议版本</div>
      <a-button type="primary" size="small" @click="openAgr"><template #icon><icon-plus /></template>登记新版本</a-button>
    </div>
    <a-table size="small" row-key="id" :data="agrs.items.value" :loading="agrs.loading.value" :pagination="agrs.pager" @page-change="agrs.onPageChange" @page-size-change="agrs.onPageSizeChange">
      <template #columns>
        <a-table-column title="协议" :width="140"><template #cell="{ record }">{{ KIND[record.kind] ?? record.kind }}</template></a-table-column>
        <a-table-column title="版本" :width="120">
          <template #cell="{ record }">
            <span class="st-num">{{ record.version }}</span>
            <a-tag v-if="record.is_current" size="small" class="st-tag st-tag--green ct-tag">当前</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="生效时间" :width="170"><template #cell="{ record }">{{ formatTime(record.effective_from) }}</template></a-table-column>
        <a-table-column title="已签署" align="right" :width="90"><template #cell="{ record }">{{ record.signed_count }}</template></a-table-column>
        <a-table-column title="登记时间" :width="170"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
        <a-table-column title="正文">
          <template #cell="{ record }"><a :href="record.content_url" target="_blank" rel="noopener" class="ct-link">查看正文</a></template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="agrs.error.value" title="加载失败"><a-button @click="agrs.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="暂无协议版本" compact />
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="annVisible" title="新建公告" :width="600" :ok-text="af.publish ? '发布' : '存为草稿'" :ok-loading="annSaving" :on-before-ok="saveAnn" unmount-on-close>
      <a-form layout="vertical" :model="af">
        <a-form-item label="标题" required :validate-status="aerr.title ? 'error' : undefined" :help="aerr.title || undefined">
          <a-input v-model="af.title" :max-length="100" show-word-limit />
        </a-form-item>
        <a-form-item label="正文" required :validate-status="aerr.content ? 'error' : undefined" :help="aerr.content || undefined">
          <a-textarea v-model="af.content" :max-length="20000" :auto-size="{ minRows: 5, maxRows: 12 }" />
        </a-form-item>
        <a-form-item><a-checkbox v-model="af.publish">立即发布</a-checkbox></a-form-item>
      </a-form>
    </a-modal>
    <ReasonModal v-model:visible="withdrawVisible" title="撤回公告" label="撤回原因" tip="撤回后用户端不再展示该公告。" :submit="doWithdraw" danger ok-text="撤回" />

    <a-modal :mask-closable="false" v-model:visible="agrVisible" title="登记协议新版本" :width="640" ok-text="登记" :ok-loading="agrSaving" :on-before-ok="saveAgr" unmount-on-close>
      <a-form layout="vertical" :model="gf">
        <a-form-item label="协议" required>
          <a-radio-group v-model="gf.kind" type="button">
            <a-radio v-for="(label, k) in KIND" :key="k" :value="k">{{ label }}</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item label="版本号" required :validate-status="gerr.version ? 'error' : undefined" :help="gerr.version || undefined">
          <a-input v-model="gf.version" :max-length="32" placeholder="如 2026.11" style="width: 200px" />
        </a-form-item>
        <a-form-item label="生效时间" :validate-status="gerr.effective_from ? 'error' : undefined" :help="gerr.effective_from || '不填则立即生效；不能早于当前时间'">
          <a-date-picker v-model="gf.effective_from" show-time value-format="YYYY-MM-DD HH:mm:ss" style="width: 240px" />
        </a-form-item>
        <a-form-item label="正文（Markdown）" required :validate-status="gerr.content ? 'error' : undefined" :help="gerr.content || undefined">
          <a-textarea v-model="gf.content" :auto-size="{ minRows: 6, maxRows: 14 }" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.ct-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.ct-gap { margin-top: 24px; }
.ct-sub { font-size: 12px; color: var(--st-text-3); }
.ct-clip { max-width: 520px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ct-tag { margin-left: 4px; }
.ct-link { color: var(--st-primary); }
</style>
