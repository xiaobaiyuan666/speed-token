<script setup lang="ts">
/**
 * 钱包「账单与发票」页签（开票信息表单直接嵌在本页签底部，?section=invoice 直达）。
 * 每月 1 日系统生成上月账单（内置；在线申请开票由 buyer_invoice_enabled 控制）；每月明细 CSV（按模型、按 Key）任何时候都能下；
 * 一键申请开票（抬头取本页签的「开票信息」），开好后在这里看发票号、下载电子发票。开具由财务人工处理。
 * 按项目「按项目」一节按 usage_records.project_id（请求当时 Key 所属的项目）拆分某月消费，未分组单列；
 * 明细 CSV 可选只看某个项目 / 未分组。退回、可开票金额与资金流水（充值、退款）只按账号算，不拆到项目。
 * 接口：server/internal/billing/buyerbill/http.go。
 */
import { useOperator } from '@/composables/operator'
import { computed, onMounted, ref, watch } from 'vue'
import { IconDown, IconRight } from '@arco-design/web-vue/es/icon'
import { useRoute } from 'vue-router'
import InvoiceTab from '../Account/InvoiceTab.vue'
import { Message, Modal } from '@arco-design/web-vue'
import { openContact } from '@/composables/contact'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  applyInvoice,
  cancelInvoice,
  INVOICE_FIELD_LABEL,
  INVOICE_STATUS_LABEL,
  INVOICE_TYPE_LABEL,
  listBills,
  statementCSVURL,
  type BillsResponse,
  type BuyerBill,
  type InvoiceType,
} from '@/api/console/billing'
import { formatNumber, formatTime } from '@/utils/format'
import { downloadFile } from '@/utils/download'
import { projectFilterOptions, projectShares, UNASSIGNED } from '@/utils/bill-projects'
import { errText } from './helpers'

const data = ref<BillsResponse | null>(null)
const loading = ref(false)
const error = ref('')

/** 「按项目」看的月份（空 = 本月，由服务端定） */
const projectMonth = ref('')
const projectLoading = ref(false)
async function load() {
  loading.value = true
  try {
    data.value = await listBills({ silent: true, projectMonth: projectMonth.value || undefined })
    error.value = ''
  } catch (e) {
    error.value = errText(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)
async function changeProjectMonth(m: string) {
  projectMonth.value = m
  projectLoading.value = true
  try {
    const r = await listBills({ silent: true, projectMonth: m })
    if (data.value) data.value.project_breakdown = r.project_breakdown
  } catch (e) {
    Message.error(errText(e))
  } finally {
    projectLoading.value = false
  }
}
const projectRows = computed(() => projectShares(data.value?.project_breakdown?.items ?? []).map((r) => ({ ...r, rk: r.project_id ?? UNASSIGNED })))
const projectOptions = computed(() => projectFilterOptions(data.value?.project_breakdown?.items ?? []))
defineExpose({ load })

/** 近 12 个月可下载明细（含本月） */
const months = computed(() => {
  const cur = data.value?.current.month
  if (!cur) return []
  const [y, m] = cur.split('-').map(Number)
  const out: string[] = []
  for (let i = 0; i < 12; i++) {
    const d = new Date(y, m - 1 - i, 1)
    out.push(`${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}`)
  }
  return out
})
const csvMonth = ref('')
/** 明细 CSV 的项目筛选：空 = 整月（含「按项目」一节），prj_… / none = 只看该项目 / 未分组 */
const csvProject = ref('')
function downloadCSV(month: string, projectId = '') {
  const suffix = projectId ? `_${projectId === UNASSIGNED ? '未分组' : projectId}` : ''
  void downloadFile(statementCSVURL(month, projectId || undefined), `账单_${month}${suffix}.csv`)
}

const STATUS_CLASS: Record<string, string> = {
  draft: 'st-tag--gray',
  requested: 'st-tag--blue',
  exported: 'st-tag--blue',
  issued: 'st-tag--green',
  returned: 'st-tag--orange',
  voided: 'st-tag--gray',
}

/* 申请开票 */
const applying = ref<BuyerBill | null>(null)
const applyType = ref<InvoiceType>('normal')
const submitting = ref(false)
const specialMissing = computed(() => (data.value?.profile.missing_special ?? []).map((k) => INVOICE_FIELD_LABEL[k] ?? k))
function openApply(b: BuyerBill) {
  applying.value = b
  applyType.value = 'normal'
}
async function submitApply() {
  const b = applying.value
  if (!b) return
  if (applyType.value === 'special' && specialMissing.value.length) {
    Message.warning(`开专用发票还需要在开票信息里填：${specialMissing.value.join('、')}`)
    return
  }
  submitting.value = true
  try {
    await applyInvoice(b.id, { invoice_type: applyType.value })
    Message.success('已提交开票申请，财务开好后会发站内信通知你')
    applying.value = null
    await load()
  } catch {
    /* http 已提示 */
  } finally {
    submitting.value = false
  }
}
function onCancel(b: BuyerBill) {
  Modal.confirm({
    title: '撤回开票申请',
    content: `撤回 ${b.month} 的开票申请？撤回后可以修改开票信息再重新申请。`,
    okText: '撤回',
    onBeforeOk: async () => {
      try {
        await cancelInvoice(b.id)
        Message.success('已撤回')
        await load()
        return true
      } catch {
        return false
      }
    },
  })
}
/** 对账单 / 账单抬头、开票方都是运营主体（系统设置 operator_entity） */
const { operator } = useOperator()

/* 开票信息表单嵌在本页签底部。未填写、或从 ?section=invoice（旧地址 /account?tab=invoice）进来时展开 */
const route = useRoute()
const invoiceOpen = ref(route.query.section === 'invoice')
const invoiceAnchor = ref<HTMLElement | null>(null)
function openInvoiceForm() {
  invoiceOpen.value = true
  setTimeout(() => invoiceAnchor.value?.scrollIntoView({ behavior: 'smooth', block: 'start' }), 0)
}
onMounted(() => {
  if (invoiceOpen.value) openInvoiceForm()
})
// 还没填写开票信息时默认展开表单（只在首次取回账单时判断一次）
const stopAutoOpen = watch(data, (d) => {
  if (!d) return
  if (!d.profile.filled) invoiceOpen.value = true
  stopAutoOpen()
})
</script>

<template>
  <div class="bt">
    <a-alert v-if="error" type="error" class="bt__gap">{{ error }} <a-link @click="load">重试</a-link></a-alert>
    <a-spin :loading="loading" class="bt__spin">
      <template v-if="data">
        <div class="bt__sub bt__gap">账单出具方：{{ operator.name }}</div>
        <a-alert v-if="data.notice" class="bt__gap">{{ data.notice }}</a-alert>
        <a-alert v-if="!data.enabled" type="warning" class="bt__gap">
          暂不支持在线申请开票，请联系平台。
          <template #action>
            <a-button size="mini" type="primary" @click="openContact({ topic: 'invoice', draft: `需要开具发票：月份 ${data.current.month}，抬头和税号：` })">联系平台开票</a-button>
          </template>
        </a-alert>

        <div class="bt__head">
          <div class="bt__cur">
            <div class="bt__cur-title">本月至今（{{ data.current.month }}）</div>
            <div class="bt__cur-line">
              消费 <Money :value="data.current.totals.consumed_micros" />，其中赠送余额抵扣 <Money :value="data.current.totals.gift_micros" />，
              预计可开票 <Money :value="data.current.totals.invoiceable_micros" />
            </div>
          </div>
          <span class="bt__ops">
            <a-select v-model="csvMonth" placeholder="选择月份" style="width: 140px">
              <a-option v-for="m in months" :key="m" :value="m">{{ m }}</a-option>
            </a-select>
            <a-select v-model="csvProject" style="width: 170px" :options="projectOptions" placeholder="全部项目（整月）" />
            <a-button :disabled="!csvMonth" @click="downloadCSV(csvMonth, csvProject)"><template #icon><icon-download /></template>下载明细 CSV</a-button>
            <a-button @click="openInvoiceForm">开票信息</a-button>
          </span>
        </div>
        <div v-if="!data.profile.filled" class="bt__hint">
          未填写开票信息，请先在下方<a-link @click="openInvoiceForm">开票信息</a-link>中填写发票抬头。
        </div>
        <div v-else class="bt__hint">发票抬头：{{ data.profile.title }}<span v-if="data.profile.tax_no">（税号 {{ data.profile.tax_no }}）</span></div>
        <div v-if="csvProject" class="bt__hint">
          项目明细仅含该项目用量；争议退回、开票金额与资金流水按账户计算。
        </div>

        <div v-if="data.project_breakdown" class="bt__proj">
          <div class="bt__proj-head">
            <span class="bt__cur-title">按项目（{{ data.project_breakdown.month }}）</span>
            <a-select :model-value="data.project_breakdown.month" size="small" style="width: 120px" @change="(v) => changeProjectMonth(String(v))">
              <a-option v-for="m in months" :key="m" :value="m">{{ m }}</a-option>
            </a-select>
          </div>
          <a-table :data="projectRows" row-key="rk" :pagination="false" :loading="projectLoading" size="small" :scroll="{ x: 640 }">
            <template #columns>
              <a-table-column title="项目" :width="200">
                <template #cell="{ record }">
                  <span :class="{ bt__sub: !record.project_id }">{{ record.project_name }}</span>
                  <a-tag v-if="record.archived" size="small" class="st-tag st-tag--gray bt__tag">已归档</a-tag>
                </template>
              </a-table-column>
              <a-table-column title="请求数" align="right" :width="100"><template #cell="{ record }"><span class="st-num">{{ formatNumber(record.req_n) }}</span></template></a-table-column>
              <a-table-column title="消费" align="right" :width="120"><template #cell="{ record }"><Money :value="record.consumed_micros" /></template></a-table-column>
              <a-table-column title="其中赠送抵扣" align="right" :width="120"><template #cell="{ record }"><Money :value="record.gift_micros" /></template></a-table-column>
              <a-table-column title="占比" align="right" :width="80"><template #cell="{ record }"><span class="st-num">{{ record.share }}%</span></template></a-table-column>
              <a-table-column title="操作" :width="100">
                <template #cell="{ record }">
                  <a-button type="text" size="small" @click="downloadCSV(data!.project_breakdown.month, record.project_id ?? UNASSIGNED)">明细</a-button>
                </template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState compact title="这个月还没有已计费的消费" />
            </template>
          </a-table>
        </div>

        <a-table :data="data.items" row-key="id" :pagination="false" :scroll="{ x: 980 }">
          <template #columns>
            <a-table-column title="账期" :width="100"><template #cell="{ record }"><span class="st-num">{{ record.month }}</span></template></a-table-column>
            <a-table-column title="消费" align="right" :width="120"><template #cell="{ record }"><Money :value="record.consumed_micros" /></template></a-table-column>
            <a-table-column title="赠送抵扣 / 退回" align="right" :width="160">
              <template #cell="{ record }"><Money :value="record.gift_micros" /> / <Money :value="record.returned_micros" /></template>
            </a-table-column>
            <a-table-column title="可开票" align="right" :width="120"><template #cell="{ record }"><b><Money :value="record.invoiceable_micros" /></b></template></a-table-column>
            <a-table-column title="开票状态" :width="200">
              <template #cell="{ record }">
                <a-tag size="small" :class="['st-tag', STATUS_CLASS[record.invoice_status]]">{{ INVOICE_STATUS_LABEL[record.invoice_status as keyof typeof INVOICE_STATUS_LABEL] }}</a-tag>
                <div v-if="record.invoice_amount_micros !== null && record.invoice_status !== 'draft'" class="bt__sub">
                  {{ record.invoice_type ? INVOICE_TYPE_LABEL[record.invoice_type as InvoiceType] : '' }} <Money :value="record.invoice_amount_micros" />
                </div>
                <div v-if="record.invoice_no" class="bt__sub st-num">发票号 {{ record.invoice_no }}</div>
                <div v-if="record.invoice_status === 'returned' && record.return_reason" class="bt__warn">退回原因：{{ record.return_reason }}</div>
                <div v-if="record.red_flagged_at && !record.red_done_at && record.invoice_status === 'issued'" class="bt__warn">
                  有消费已退回，财务会冲红并按新金额重开
                </div>
              </template>
            </a-table-column>
            <a-table-column title="时间" :width="150">
              <template #cell="{ record }">
                <div class="bt__sub">生成 {{ formatTime(record.generated_at, 'MM-DD HH:mm') }}</div>
                <div v-if="record.requested_at" class="bt__sub">申请 {{ formatTime(record.requested_at, 'MM-DD HH:mm') }}</div>
                <div v-if="record.issued_at" class="bt__sub">开具 {{ formatTime(record.issued_at, 'MM-DD HH:mm') }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="220" fixed="right">
              <template #cell="{ record }">
                <span class="bt__acts">
                  <a-button type="text" size="small" @click="downloadCSV(record.month)">明细</a-button>
                  <a-tooltip v-if="record.invoice_status === 'draft' || record.invoice_status === 'returned'" :content="record.apply_block" :disabled="record.can_apply">
                    <a-button type="text" size="small" :disabled="!record.can_apply" @click="openApply(record)">申请开票</a-button>
                  </a-tooltip>
                  <a-button v-if="record.invoice_status === 'requested'" type="text" size="small" @click="onCancel(record)">撤回</a-button>
                  <a-link v-if="record.invoice_file_url" :href="record.invoice_file_url" target="_blank" class="bt__link">下载发票</a-link>
                </span>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState compact title="还没有月度账单" description="每月 1 日生成上个月的账单；本月的消费明细可以先用上方「下载明细 CSV」导出。" />
          </template>
        </a-table>
      </template>
    </a-spin>

    <!-- 开票信息表单直接嵌在本页签（原「账号 › 开票信息」） -->
    <div ref="invoiceAnchor" class="bt__inv">
      <button type="button" class="bt__inv-head" :aria-expanded="invoiceOpen" @click="invoiceOpen = !invoiceOpen">
        <IconDown v-if="invoiceOpen" /><IconRight v-else />
        <span class="bt__cur-title">开票信息</span>
        <span v-if="!invoiceOpen && data" class="bt__sub">{{ data.profile.filled ? `发票抬头：${data.profile.title}` : '未填写，申请开票前请先填写' }}</span>
      </button>
      <InvoiceTab v-if="invoiceOpen" @saved="load" />
    </div>

    <a-modal :visible="!!applying" title="申请开票" :ok-loading="submitting" ok-text="提交申请" @ok="submitApply" @cancel="applying = null">
      <template v-if="applying">
        <p>账期 <b>{{ applying.month }}</b>，开票金额 <b><Money :value="applying.invoiceable_micros" /></b>（赠送余额抵扣和已退回的部分不开票）。</p>
        <p>发票抬头：{{ data?.profile.title }}<span v-if="data?.profile.tax_no">，税号 {{ data.profile.tax_no }}</span>。抬头不对请先到开票信息里改。</p>
        <p class="bt__sub">开票方：{{ operator.name }}</p>
        <a-radio-group v-model="applyType" direction="vertical">
          <a-radio value="normal">电子普通发票</a-radio>
          <a-radio value="special" :disabled="specialMissing.length > 0">
            增值税专用发票<span v-if="specialMissing.length" class="bt__sub">（还缺：{{ specialMissing.join('、') }}）</span>
          </a-radio>
        </a-radio-group>
      </template>
    </a-modal>
  </div>
</template>

<style scoped>
.bt__gap { margin-bottom: 12px; }
.bt__inv { margin-top: 16px; scroll-margin-top: 72px; }
.bt__inv-head { display: flex; align-items: center; gap: 6px; width: 100%; padding: 8px 0; border: 0; border-top: 1px solid var(--st-table-line); background: transparent; color: var(--st-text-1); font-size: 14px; text-align: left; cursor: pointer; }
.bt__spin { display: block; min-height: 120px; }
.bt__head { display: flex; flex-wrap: wrap; gap: 12px; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.bt__cur-title { font-weight: 600; }
.bt__cur-line { font-size: 13px; color: var(--st-text-2); margin-top: 4px; }
.bt__ops { display: inline-flex; flex-wrap: wrap; gap: 8px; }
.bt__hint { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.bt__sub { font-size: 12px; color: var(--st-text-3); }
.bt__warn { font-size: 12px; color: var(--st-warning, #d97706); }
.bt__acts { display: inline-flex; gap: 4px; align-items: center; flex-wrap: wrap; }
.bt__link { font-size: 13px; }
.bt__proj { margin: 4px 0 16px; }
.bt__proj-head { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; justify-content: space-between; margin-bottom: 4px; }
.bt__tag { margin-left: 6px; }
</style>
