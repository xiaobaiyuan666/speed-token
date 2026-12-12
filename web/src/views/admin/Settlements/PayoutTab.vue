<script setup lang="ts">
/**
 * 「收款账户核验」页签：财务填写核验方式（查询回单 / 电话核实 / 首笔打款验证）和结论。
 * 户名与实名主体不一致的不能通过；不通过必填原因。个人同名卡已由要素核验自动通过的只留只读记录。
 */
import { onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import StatusTag from '@/components/StatusTag.vue'
import { listAdminPayoutAccounts, verifyAdminPayoutAccount, type AdminPayoutAccount, type AdminPayoutStatus } from '@/api/admin/settlements'
import { formatTime } from '@/utils/format'
import { statusOptions } from '@/utils/status'
import { KYC_TYPE, toastErr, up } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import { useRoute } from 'vue-router'
import { queryStr } from '@/utils/route-query'
import UserPicker from '@/components/UserPicker.vue'
import { useAutoQuery } from '@/composables/auto-query'

const emit = defineEmits<{ counts: [number] }>()

// 地址栏 ?status= 预选（待办「收款账户待验证」带 status=pending）
const route = useRoute()
const qStatus = queryStr(route.query.status)
const status = ref<AdminPayoutStatus | ''>(qStatus && ['pending', 'verified', 'failed', 'disabled'].includes(qStatus) ? (qStatus as AdminPayoutStatus) : 'pending')
const userId = ref('')
const list = usePaged<AdminPayoutAccount>((pq) => listAdminPayoutAccounts({ ...pq, status: status.value || undefined, user_id: userId.value.trim() || undefined }))
const statusOpts = statusOptions('payoutAccount')
  .filter((o) => o.value !== 'DISABLED')
  .map((o) => ({ label: o.label, value: o.value.toLowerCase() }))

const METHODS = [
  { value: 'voucher', label: '查询回单' },
  { value: 'phone', label: '电话核实' },
  { value: 'first_payment', label: '首笔打款验证' },
] as const
/** 账户核验渠道结论（渠道没接入时按实名户名比对系统自动验证，例外留给财务人工核验） */
const CHANNEL_OUTCOME: Record<string, string> = { matched: '一致', mismatched: '户名与账号不一致', bounced: '打款退票或卡状态异常', unavailable: '服务不可用' }
const VERIFY_METHOD: Record<string, string> = { channel: '系统核验', kyc_name_match: '系统核验（实名户名比对）' }
const methodLabel = (m: string | null) => (m ? VERIFY_METHOD[m] : undefined) ?? METHODS.find((x) => x.value === m)?.label ?? '—'

const visible = ref(false)
const target = ref<AdminPayoutAccount | null>(null)
const form = reactive<{ result: 'verified' | 'failed'; method: 'voucher' | 'phone' | 'first_payment'; note: string }>({ result: 'verified', method: 'voucher', note: '' })
const noteError = ref('')
const loading = ref(false)
function open(a: AdminPayoutAccount) {
  target.value = a
  Object.assign(form, { result: a.name_matches === false ? 'failed' : 'verified', method: 'voucher', note: '' })
  noteError.value = ''
  visible.value = true
}
async function submit() {
  const a = target.value
  if (!a) return false
  if (form.result === 'verified' && a.name_matches === false) {
    Message.warning('户名与实名主体不一致，不能通过')
    return false
  }
  if (form.result === 'failed' && !form.note.trim()) {
    noteError.value = '验证失败必须填写原因'
    return false
  }
  loading.value = true
  try {
    await verifyAdminPayoutAccount(a.id, { result: form.result, method: form.method, note: form.note.trim() || undefined }, { silent: true })
    Message.success(form.result === 'verified' ? '已验证' : '已标记验证失败')
    list.load()
    countPending()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    loading.value = false
  }
}
async function countPending() {
  try {
    const r = await listAdminPayoutAccounts({ status: 'pending', page_size: 1 }, { silent: true })
    emit('counts', r.total)
  } catch {
    /* 页签数字可缺省 */
  }
}

onMounted(() => {
  list.reload()
  countPending()
})
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [status.value, userId.value], run: () => list.reload() })
</script>

<template>
  <div>
    <a-form :model="{}" layout="inline" class="pa-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
      <a-form-item label="验证状态">
        <a-select v-model="status" :options="statusOpts" allow-clear placeholder="全部" style="width: 130px" />
      </a-form-item>
      <a-form-item label="用户"><UserPicker v-model="userId" /></a-form-item>
    </a-form>
    <a-table size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1310 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="用户" :width="170">
          <template #cell="{ record }"><span class="st-num pa-mono">{{ record.user_id }}</span></template>
        </a-table-column>
        <a-table-column title="实名主体" :width="200">
          <template #cell="{ record }">
            <div>{{ record.subject_name || '—' }}</div>
            <div class="pa-sub">{{ KYC_TYPE[record.kyc_type ?? 'none'] }}实名</div>
          </template>
        </a-table-column>
        <a-table-column title="户名" :width="200">
          <template #cell="{ record }">
            <div>{{ record.holder_name }}</div>
            <div :class="record.name_matches ? 'pa-ok' : 'pa-bad'">{{ record.name_matches ? '与主体一致' : '与主体不一致' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="账户类型" :width="110">
          <template #cell="{ record }">{{ record.account_kind === 'personal' ? '个人同名卡' : '对公' }}</template>
        </a-table-column>
        <a-table-column title="开户行 / 尾号" :width="200">
          <template #cell="{ record }">{{ record.bank_name }} ****{{ record.account_no_tail }}</template>
        </a-table-column>
        <a-table-column title="提交时间" :width="170">
          <template #cell="{ record }">{{ formatTime(record.changed_at) }}</template>
        </a-table-column>
        <a-table-column title="验证状态" :width="160">
          <template #cell="{ record }">
            <StatusTag kind="payoutAccount" :value="up(record.status)" />
            <div v-if="record.verify_method || record.verify_note" class="pa-sub">{{ methodLabel(record.verify_method) }}{{ record.verify_note ? ` · ${record.verify_note}` : '' }}</div>
            <div v-if="record.channel_outcome && record.status === 'pending'" class="pa-sub" :class="{ 'pa-warn': record.channel_outcome !== 'matched' }">
              系统核验：{{ CHANNEL_OUTCOME[record.channel_outcome] }}{{ record.channel_note ? ` · ${record.channel_note}` : '' }}，请人工复核
            </div>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="100" fixed="right">
          <template #cell="{ record }">
            <a-button v-if="record.status === 'pending' || record.status === 'failed'" type="text" size="small" @click="open(record)">核验</a-button>
            <span v-else class="pa-sub">—</span>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="没有待核验的收款账户" compact />
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="visible" title="核验收款账户" :width="520" ok-text="提交" :ok-loading="loading" :on-before-ok="submit" unmount-on-close>
      <template v-if="target">
        <a-descriptions :column="1" size="small" bordered class="pa-desc">
          <a-descriptions-item label="实名主体">{{ target.subject_name || '—' }}</a-descriptions-item>
          <a-descriptions-item label="户名">
            {{ target.holder_name }}
            <span :class="target.name_matches ? 'pa-ok' : 'pa-bad'">（{{ target.name_matches ? '一致' : '不一致，不能通过' }}）</span>
          </a-descriptions-item>
          <a-descriptions-item label="账户">{{ target.bank_name }} ****{{ target.account_no_tail }}（{{ target.account_kind === 'personal' ? '个人同名卡' : '对公' }}）</a-descriptions-item>
        </a-descriptions>
        <a-form layout="vertical" :model="form">
          <a-form-item label="核验方式" required>
            <a-radio-group v-model="form.method" type="button">
              <a-radio v-for="m in METHODS" :key="m.value" :value="m.value">{{ m.label }}</a-radio>
            </a-radio-group>
          </a-form-item>
          <a-form-item label="结论" required>
            <a-radio-group v-model="form.result">
              <a-radio value="verified" :disabled="target.name_matches === false">通过（已验证）</a-radio>
              <a-radio value="failed">不通过（验证失败）</a-radio>
            </a-radio-group>
          </a-form-item>
          <a-form-item :label="form.result === 'failed' ? '原因' : '说明'" :required="form.result === 'failed'" :validate-status="noteError ? 'error' : undefined" :help="noteError || undefined">
            <a-textarea v-model="form.note" :max-length="500" :auto-size="{ minRows: 2 }" @input="noteError = ''" />
          </a-form-item>
        </a-form>
      </template>
    </a-modal>
  </div>
</template>

<style scoped>
.pa-filter { margin-bottom: 12px; }
.pa-mono { font-size: 12px; }
.pa-sub { font-size: 12px; color: var(--st-text-3); }
.pa-ok { font-size: 12px; color: var(--st-success); }
.pa-bad { font-size: 12px; color: var(--st-danger); }
.pa-desc { margin-bottom: 12px; }
.pa-warn { color: var(--st-danger); }
</style>
