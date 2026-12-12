<script setup lang="ts">
/**
 * 供应商上传的采购发票：供应商在卖家中心对已确认的采购对账单上传专票，价税合计已在提交时校验等于应付净额。
 * 财务核对：确认 = 视同「登记发票」（对账单进入已登记发票，之后照旧「生成付款」）；驳回写理由（供应商可见、可重新上传）。
 * 查验：供应商提交后自动查验。查验一致可直接确认；查验不符、发票无效（作废 / 红冲 / 查无此票）不能确认，请驳回；
 * 待查验 / 查验失败（服务不可用）时可「重新查验」，或勾选「已人工查验一致」并写原因后确认（原因进审计日志）。
 * 查验一致且金额、开票方、购买方都对上的由系统自动确认，不符 / 作废 / 红冲 / 查无此票的由系统自动驳回（都标「系统自动」）；
 * 供应商认为查验有误、点了「申请人工查验」的回到待核对（标「申请人工查验」），财务人工查验后可确认（必须写原因）。
 * 确认的同一事务生成付款批次，成功提示里给「去登记付款」直达。
 * 用法：平台采购「供应商发票」页签；采购单详情传 poId。
 */
import { computed, h, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Message, Notification } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import AutoTag from '@/components/AutoTag.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { listPOSupplierInvoices, reverifyPOSupplierInvoice, reviewPOSupplierInvoice, type POInvoiceStatus, type POSupplierInvoice } from '@/api/admin/procurement'
import { formatTime } from '@/utils/format'
import { INVOICE_STATUS_MAP, INVOICE_VERIFY_MAP } from '@/utils/supplier'
import { toastErr } from '../admin2/helpers'
import LabelTag from '../admin2/LabelTag.vue'

const props = defineProps<{ poId?: string }>()
const emit = defineEmits<{ changed: [] }>()
const admin = useAdminSessionStore()
const isFinance = computed(() => admin.hasRole(['finance']))
const router = useRouter()

const status = ref<POInvoiceStatus | ''>('pending')
const items = ref<POSupplierInvoice[]>([])
const loading = ref(false)
const failed = ref(false)
async function load() {
  loading.value = true
  failed.value = false
  try {
    items.value = (await listPOSupplierInvoices({ status: status.value || undefined, po_id: props.poId }, { silent: true })).items ?? []
  } catch (e) {
    failed.value = true
    toastErr(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)

const rv = reactive({ visible: false, approve: true, note: '', manual: false, reason: '', err: '', saving: false })
const cur = ref<POSupplierInvoice | null>(null)
function openReview(x: POSupplierInvoice, approve: boolean) {
  cur.value = x
  // 驳回只填理由，用公共原因弹窗；确认带查验勾选与人工查验原因，仍用下面的多字段弹窗
  if (!approve) {
    rejOpen.value = true
    return
  }
  Object.assign(rv, { visible: true, approve, note: '', manual: false, reason: '', err: '', saving: false })
}
const rejOpen = ref(false)
async function doReject(note: string) {
  const x = cur.value
  if (!x) return
  try {
    await reviewPOSupplierInvoice(x.id, { approve: false, note }, { silent: true })
  } catch (e) {
    toastErr(e)
    throw e
  }
  Message.success('已驳回，供应商可重新上传')
  void load()
  emit('changed')
}
// 查验不符、发票无效不能确认；供应商申请了人工查验的例外（财务人工查验无误后可确认，必须写原因）
const blocked = computed(
  () => !!cur.value && !cur.value.recheck_requested_at && (cur.value.verify_status === 'mismatched' || cur.value.verify_status === 'invalid'),
)
// 只有查验一致可以直接确认；待查验、查验失败、需人工核对（缺开票方或购买方的比对依据）都要人工查验
const needManual = computed(() => !!cur.value && !blocked.value && cur.value.verify_status !== 'matched')
const canReverify = (x: POSupplierInvoice) => x.status === 'pending' && (x.verify_status === 'pending' || x.verify_status === 'failed' || x.verify_status === 'unchecked')
const reverifying = ref('')
async function reverify(x: POSupplierInvoice) {
  reverifying.value = x.id
  try {
    const r = await reverifyPOSupplierInvoice(x.id, { silent: true })
    Message.info(`重新查验：${r.last_check?.outcome_text ?? r.verify_status}`)
    void load()
  } catch (e) {
    toastErr(e)
  } finally {
    reverifying.value = ''
  }
}
async function doReview() {
  const x = cur.value
  if (!x) return false
  rv.err = ''
  const note = rv.note.trim()
  if (!rv.approve && ([...note].length < 5 || [...note].length > 500)) rv.err = '请写驳回理由（5～500 字，供应商可见）'
  else if (rv.approve && blocked.value) rv.err = '查验不符或发票无效，不能确认，请驳回'
  else if (rv.approve && needManual.value && !rv.manual) rv.err = '还没有可用的查验结果：请先人工查验并勾选'
  else if (rv.approve && needManual.value && [...rv.reason.trim()].length < 5) rv.err = '请写人工查验的原因（5～200 字）'
  if (rv.err) return false
  rv.saving = true
  try {
    const r = await reviewPOSupplierInvoice(
      x.id,
      { approve: rv.approve, note, manual_checked: rv.manual || undefined, manual_reason: needManual.value && rv.manual ? rv.reason.trim() : undefined },
      { silent: true },
    )
    if (!rv.approve) Message.success('已驳回，供应商可重新上传')
    else if (r.payment_id) {
      const pid = r.payment_id
      Notification.success({
        title: '已确认，付款批次已生成',
        content: `对账单 ${x.statement_no} 已登记发票，已生成付款批次 ¥${(x.total_micros / 1_000_000).toFixed(2)}，请前往付款台账登记付款。`,
        footer: () => h('a', { style: 'cursor:pointer', onClick: () => router.push({ path: '/admin/procurement', query: { tab: 'payments', register: pid } }) }, '去登记付款'),
        duration: 10000,
      })
    } else Message.success('已确认，对账单已登记发票；未自动生成付款批次，请在对账单中手动生成。')
    void load()
    emit('changed')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    rv.saving = false
  }
}
</script>

<template>
  <div>
    <div class="si-bar">
      <a-radio-group v-model="status" type="button" @change="load">
        <a-radio value="pending">待核对</a-radio>
        <a-radio value="accepted">已确认</a-radio>
        <a-radio value="rejected">已驳回</a-radio>
        <a-radio value="">全部</a-radio>
      </a-radio-group>
      <span class="si-tip">系统自动查验发票；查验服务不可用时请在全国增值税发票查验平台人工查验并注明原因。</span>
    </div>
    <a-table size="small" :data="items" :loading="loading" row-key="id" :pagination="false" :scroll="{ x: 1200 }">
      <template #empty>
        <div class="si-empty">
          <template v-if="failed">加载失败，<a-link @click="load">重试</a-link></template>
          <template v-else>没有发票</template>
        </div>
      </template>
      <template #columns>
        <a-table-column title="对账单 / 采购单" :width="200">
          <template #cell="{ record }"><div class="st-num">{{ record.statement_no }}</div><div class="si-sub">{{ record.po_no }}</div></template>
        </a-table-column>
        <a-table-column title="供应商" :width="150"><template #cell="{ record }">{{ record.supplier?.display_name }}<div class="si-sub">{{ record.supplier?.id }}</div></template></a-table-column>
        <a-table-column title="发票代码 / 号码" :width="210">
          <template #cell="{ record }"><div class="st-num">{{ record.invoice_code || '数电票' }}</div><div class="st-num">{{ record.invoice_number }}</div></template>
        </a-table-column>
        <a-table-column title="金额 + 税额 = 价税合计" :width="230">
          <template #cell="{ record }">
            <Money :value="record.amount_micros" :tooltip="false" /> + <Money :value="record.tax_micros" :tooltip="false" /> = <b><Money :value="record.total_micros" :tooltip="false" /></b>
            <div class="si-sub">税率约 {{ record.tax_rate_ppm / 10_000 }}% · 应付净额 <Money :value="record.statement_net_payable_micros" :tooltip="false" /></div>
            <div v-if="record.tax_warning" class="si-warn">{{ record.tax_warning }}</div>
          </template>
        </a-table-column>
        <a-table-column title="开票日期" data-index="invoice_date" :width="110" />
        <a-table-column title="附件" :width="80"><template #cell="{ record }"><a v-if="record.file_url" :href="record.file_url" target="_blank" rel="noopener">查看</a></template></a-table-column>
        <a-table-column title="状态" :width="170">
          <template #cell="{ record }">
            <LabelTag :map="INVOICE_STATUS_MAP" :value="record.status" />
            <LabelTag :map="INVOICE_VERIFY_MAP" :value="record.verify_status" />
            <AutoTag v-if="record.auto_rule" :label="record.auto_rule_label" :rule="record.auto_rule" />
            <a-tag v-if="record.recheck_requested_at && record.status === 'pending'" size="small" color="orangered">申请人工查验</a-tag>
            <div v-if="record.recheck_reason && record.status === 'pending'" class="si-warn">供应商说明：{{ record.recheck_reason }}</div>
            <div v-if="record.verify_note && record.verify_status !== 'matched'" class="si-warn">{{ record.verify_note }}</div>
            <div v-if="record.manual_checked" class="si-sub">已人工查验{{ record.manual_reason ? '：' + record.manual_reason : '' }}</div>
            <div v-if="record.review_note" class="si-sub">意见：{{ record.review_note }}</div>
          </template>
        </a-table-column>
        <a-table-column title="上传时间" :width="160"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
        <a-table-column title="" :width="120" fixed="right">
          <template #cell="{ record }">
            <a-space v-if="record.status === 'pending' && isFinance" direction="vertical" :size="2">
              <a-link v-if="canReverify(record)" :loading="reverifying === record.id" @click="reverify(record)">重新查验</a-link>
              <a-link @click="openReview(record, true)">确认</a-link>
              <a-link status="danger" @click="openReview(record, false)">驳回</a-link>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="rv.visible" :title="rv.approve ? '确认供应商发票' : '驳回供应商发票'" :ok-loading="rv.saving" :on-before-ok="doReview" unmount-on-close>
      <template v-if="cur">
        <p class="si-p">
          {{ cur.statement_no }}：发票 {{ cur.invoice_code ? cur.invoice_code + ' ' : '' }}{{ cur.invoice_number }}，价税合计 <Money :value="cur.total_micros" :tooltip="false" />，开票日期 {{ cur.invoice_date }}。
          <template v-if="rv.approve">确认后视同登记发票，对账单进入「已登记发票」，系统同时生成付款批次。</template>
        </p>
        <a-alert v-if="rv.approve && cur.recheck_requested_at && (cur.verify_status === 'mismatched' || cur.verify_status === 'invalid')" type="warning" class="si-gap">
          系统查验：{{ cur.verify_note }}。供应商认为查验有误、申请了人工查验（{{ cur.recheck_reason }}）。请到国家税务总局全国增值税发票查验平台人工查验，无误才确认。
        </a-alert>
        <a-alert v-else-if="rv.approve && blocked" type="error">{{ cur.verify_status === 'invalid' ? '发票无效' : '查验结果与填写的不符' }}，不能确认，请驳回：{{ cur.verify_note }}</a-alert>
        <a-alert v-else-if="rv.approve && cur.verify_status === 'matched'" type="success" class="si-gap">查验一致：{{ cur.verify_note }}</a-alert>
        <a-alert v-else-if="rv.approve && needManual" type="warning" class="si-gap">{{ cur.verify_note || '还没有查验结果' }}。可以先关掉弹窗点「重新查验」，或人工查验后确认。</a-alert>
        <a-alert v-if="cur.tax_warning" type="warning" class="si-gap">{{ cur.tax_warning }}</a-alert>
        <a-checkbox v-if="rv.approve && needManual" v-model="rv.manual" class="si-gap">已在国家税务总局全国增值税发票查验平台人工查验，结果一致</a-checkbox>
        <a-input v-if="rv.approve && needManual && rv.manual" v-model="rv.reason" :max-length="200" class="si-gap" placeholder="人工查验的原因（5～200 字，例如：查验服务超时，已在税务总局查验平台核对一致）" />
        <a-textarea v-model="rv.note" :placeholder="rv.approve ? '意见（选填）' : '驳回理由（5～500 字，供应商可见）'" :max-length="500" show-word-limit :auto-size="{ minRows: 3 }" />
        <div v-if="rv.err" class="si-warn si-gap">{{ rv.err }}</div>
      </template>
    </a-modal>
    <ReasonModal v-model:visible="rejOpen" title="驳回供应商发票" label="驳回理由" placeholder="驳回理由（5～500 字，供应商可见）" :min-length="5" :max-length="500" danger :submit="doReject">
      <p v-if="cur" class="si-p">
        {{ cur.statement_no }}：发票 {{ cur.invoice_code ? cur.invoice_code + ' ' : '' }}{{ cur.invoice_number }}，价税合计 <Money :value="cur.total_micros" :tooltip="false" />，开票日期 {{ cur.invoice_date }}。
      </p>
      <a-alert v-if="cur?.tax_warning" type="warning" class="si-gap">{{ cur.tax_warning }}</a-alert>
    </ReasonModal>
  </div>
</template>

<style scoped>
.si-bar { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; margin-bottom: 12px; }
.si-tip { font-size: 12px; color: var(--st-text-3); }
.si-sub { font-size: 12px; color: var(--st-text-3); }
.si-warn { font-size: 12px; color: rgb(var(--warning-6)); }
.si-empty { padding: 24px; color: var(--st-text-3); text-align: center; }
.si-p { margin: 0 0 10px; font-size: 13px; line-height: 22px; color: var(--st-text-2); }
.si-gap { margin: 8px 0; display: block; }
</style>
