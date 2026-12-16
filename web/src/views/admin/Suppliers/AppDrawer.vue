<script setup lang="ts">
/**
 * 供应商申请详情抽屉：企业、可供应资产（引用挂牌的实时状态、承诺容量、报价）、付款方式与税率、资质材料（查看写审计）、
 * 联系人、审核记录、由它生成的采购单。操作：
 * - 待初审（运营）：通过 / 退回补充 / 驳回；单管理员模式下初审通过即通过（写供应商档案、起草采购单草稿），不再转财务复核；
 * - 待复核（只在多人模式下出现；财务，不能是初审人）：通过（写供应商档案）/ 退回补充 / 驳回；
 * - 已通过且是当前档案（运营）：生成采购单草稿（预填后进入采购单编辑页）。
 * 与申请人在同一关联账户组的审核人会被后端 403 拦下（须回避），这里原样提示。
 */
import LabelTag from '../admin2/LabelTag.vue'
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import CopyText from '@/components/CopyText.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { draftPOFromSupplierApp, getAdminSupplierApp, getSupplierAppChecklist, initialSupplierApp, reviewSupplierApp, type SupplierApp } from '@/api/admin/suppliers'
import type { Checklist } from '@/api/admin/procurement'
import AutoTag from '@/components/AutoTag.vue'
import ChecklistPanel from '../Procurement/ChecklistPanel.vue'
import { formatNumber, formatTime, microToUnitPrice } from '@/utils/format'
import { APP_ACTION, APP_KIND, APP_STATUS, QUAL_KIND, SUPPLIER_TYPE_TEXT, TERMS_TEXT } from '@/utils/supplier'
import { toastErr } from '../admin2/helpers'
import { poStatusLabel } from '../Procurement/labels'
import { LISTING_STATUS, type ListingStatus } from '@/utils/status'
import ReasonModal from '@/components/ReasonModal.vue'

const props = defineProps<{ visible: boolean; appId: string | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [] }>()
const router = useRouter()
const admin = useAdminSessionStore()

const a = ref<SupplierApp | null>(null)
const loading = ref(false)
const failed = ref(false)
async function load() {
  if (!props.appId) return
  loading.value = true
  failed.value = false
  try {
    a.value = await getAdminSupplierApp(props.appId, { silent: true })
    void loadChecklist()
  } catch (e) {
    failed.value = true
    toastErr(e)
  } finally {
    loading.value = false
  }
}
watch(
  () => [props.visible, props.appId],
  () => {
    if (props.visible) void load()
  },
  { immediate: true },
)

const isOps = computed(() => admin.hasRole(['ops']))
const isFin = computed(() => admin.hasRole(['finance']))
const canInitial = computed(() => a.value?.status === 'pending_initial' && isOps.value)
const canReview = computed(() => a.value?.status === 'pending_review' && isFin.value && !admin.blockedBySelf(a.value.initial_by))
const canDraft = computed(() => !!a.value && a.value.status === 'approved' && a.value.current && isOps.value)

// 审核抽屉顶部的核对清单（实时数据）；全绿时「初审通过 / 复核通过」为主按钮并预填意见
const checklist = ref<Checklist | null>(null)
const clLoading = ref(false)
async function loadChecklist() {
  checklist.value = null
  const x = a.value
  if (!x || !['pending_initial', 'pending_review'].includes(x.status)) return
  clLoading.value = true
  try {
    checklist.value = await getSupplierAppChecklist(x.id, { silent: true })
  } catch {
    checklist.value = null
  } finally {
    clLoading.value = false
  }
}
const passNote = ref('')
watch(checklist, (c) => (passNote.value = c?.all_pass ? c.suggest_note : ''))

const busy = ref(false)
async function pass() {
  const x = a.value
  if (!x) return
  busy.value = true
  try {
    const note = passNote.value.trim() || undefined
    a.value = x.status === 'pending_initial'
      ? await initialSupplierApp(x.id, { action: 'pass', note }, { silent: true })
      : await reviewSupplierApp(x.id, { action: 'approve', note }, { silent: true })
    void loadChecklist()
    Message.success(a.value?.status === 'approved' ? '已通过，供应商已入驻' : '初审通过，已转财务复核')
    emit('changed')
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = false
  }
}
const reason = ref<{ visible: boolean; kind: 'return' | 'reject' }>({ visible: false, kind: 'return' })
function openReason(kind: 'return' | 'reject') {
  reason.value = { visible: true, kind }
}
async function submitReason(note: string) {
  const x = a.value
  if (!x) return
  try {
    const body = { action: reason.value.kind, note }
    a.value = x.status === 'pending_initial' ? await initialSupplierApp(x.id, body, { silent: true }) : await reviewSupplierApp(x.id, body, { silent: true })
    Message.success(reason.value.kind === 'return' ? '已退回供应商补充' : '已驳回')
    emit('changed')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

async function draftPO() {
  const x = a.value
  if (!x) return
  busy.value = true
  try {
    const r = await draftPOFromSupplierApp(x.id, undefined, { silent: true })
    if (r.skipped.length) Message.warning(`有 ${r.skipped.length} 行没带进采购单：${r.skipped.map((s) => `${s.model_code || '第 ' + (s.line + 1) + ' 行'}（${s.reason}）`).join('；')}`)
    else Message.success('已生成采购单草稿，请核对售价、预留量和条款后提交')
    emit('changed')
    emit('update:visible', false)
    void router.push(`/admin/procurement/orders/${r.purchase_order.id}/edit`)
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = false
  }
}

const termsText = (xs: SupplierApp['payment_terms']) => xs.map((x) => TERMS_TEXT[x]).join('、') || '—'
const price = (l: SupplierApp['lines'][number]) =>
  l.price_mode === 'ref_discount'
    ? `参考价 ${((l.discount_ppm ?? 0) / 10_000).toFixed(2).replace(/\.?0+$/, '')}%` +
      (l.cost_preview ? `（约 ${microToUnitPrice(l.cost_preview.in_micros_per_m)} / ${microToUnitPrice(l.cost_preview.out_micros_per_m)}）` : '')
    : `${microToUnitPrice(l.cost_in_micros_per_m)} / ${microToUnitPrice(l.cost_out_micros_per_m)}` +
      (l.cost_cache_read_micros_per_m || l.cost_cache_write_micros_per_m
        ? `，缓存 ${microToUnitPrice(l.cost_cache_read_micros_per_m ?? l.cost_in_micros_per_m)} / ${microToUnitPrice(l.cost_cache_write_micros_per_m ?? l.cost_in_micros_per_m)}`
        : '')
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(960px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <span v-if="a">{{ APP_KIND[a.kind] }} {{ a.app_no }}</span>
      <span v-else>供应商申请</span>
    </template>
    <a-spin :loading="loading" style="width: 100%">
      <a-result v-if="failed && !a" status="error" title="加载失败"><template #extra><a-button @click="load">重试</a-button></template></a-result>
      <template v-else-if="a">
        <div class="ad-bar">
          <LabelTag :map="APP_STATUS" :value="a.status" />
          <AutoTag v-if="a.auto_rule" :rule="a.auto_rule" label="资料变更只改联系人，系统直接生效" />
          <a-tag v-if="a.overdue" class="st-tag st-tag--red">已超 3 个工作日</a-tag>
          <span v-else-if="a.due_at" class="ad-muted">目标 {{ formatTime(a.due_at) }} 前处理</span>
          <span class="ad-grow" />
          <template v-if="canInitial || canReview">
            <a-button status="danger" :disabled="busy" @click="openReason('reject')">驳回</a-button>
            <a-button :disabled="busy" @click="openReason('return')">退回补充</a-button>
            <a-button :type="!checklist || checklist.all_pass ? 'primary' : 'secondary'" :loading="busy" @click="pass">{{ canInitial ? '初审通过' : '复核通过' }}</a-button>
          </template>
          <a-button v-if="canDraft" type="primary" :loading="busy" @click="draftPO">生成采购单草稿</a-button>
        </div>
        <ChecklistPanel v-if="['pending_initial', 'pending_review'].includes(a.status)" :list="checklist" :loading="clLoading" title="系统核对清单" />
        <a-input v-if="(canInitial || canReview) && checklist?.all_pass" v-model="passNote" :max-length="500" class="ad-gap" placeholder="通过意见（已按核对清单预填，可改）" />
        <a-alert v-if="!admin.singleAdmin && a.status === 'pending_review' && isFin && a.initial_by === admin.staff?.id" type="warning" class="ad-gap">初审与复核须由不同人员完成。</a-alert>
        <a-alert v-if="a.status === 'approved' && !a.current" type="info" class="ad-gap">这张申请已被之后通过的资料变更取代，生成采购单请用最新的申请。</a-alert>
        <a-alert v-if="a.return_reason && a.status !== 'approved'" type="warning" class="ad-gap">上次退回（共 {{ a.return_count }} 次）：{{ a.return_reason }}</a-alert>
        <a-alert v-if="a.reject_reason" type="error" class="ad-gap">驳回原因：{{ a.reject_reason }}</a-alert>

        <div class="ad-sec">企业</div>
        <a-descriptions :column="{ xs: 1, md: 2 }" size="small" :label-style="{ width: '110px' }">
          <a-descriptions-item label="企业名称">{{ a.company_name || '—' }}<span v-if="a.uscc_tail" class="ad-muted">（信用代码尾号 {{ a.uscc_tail }}）</span></a-descriptions-item>
          <a-descriptions-item label="平台账号"><CopyText :text="a.supplier.id" /> {{ a.supplier.display_name }}</a-descriptions-item>
          <a-descriptions-item label="类型">{{ a.supplier_type ? SUPPLIER_TYPE_TEXT[a.supplier_type] : '—' }}</a-descriptions-item>
          <a-descriptions-item label="提交时间">{{ formatTime(a.submitted_at) }}</a-descriptions-item>
          <a-descriptions-item label="简介" :span="2">{{ a.intro || '—' }}</a-descriptions-item>
        </a-descriptions>

        <div class="ad-sec">可供应资产（{{ a.lines.length }} 行）</div>
        <a-table :data="a.lines" :pagination="false" size="small" row-key="listing_id" :scroll="{ x: 860 }">
          <template #columns>
            <a-table-column title="模型 / 挂牌" :width="220">
              <template #cell="{ record }">
                <div>{{ record.model_code || '—' }}</div>
                <div class="ad-muted">{{ record.asset_name }} · {{ record.short_code }}</div>
                <div v-if="record.problem" class="ad-warn">{{ record.problem }}</div>
              </template>
            </a-table-column>
            <a-table-column title="挂牌状态" :width="110">
              <template #cell="{ record }">{{ record.listing_status ? LISTING_STATUS[String(record.listing_status).toUpperCase() as ListingStatus]?.label ?? '—' : '—' }}<div class="ad-muted">{{ record.verified ? '验真通过' : '未验真' }}</div></template>
            </a-table-column>
            <a-table-column title="承诺容量" :width="200">
              <template #cell="{ record }">
                RPM {{ formatNumber(record.rpm) }} / TPM {{ formatNumber(record.tpm) }}
                <div class="ad-muted">挂牌限速 {{ formatNumber(record.rpm_limit) }} / {{ formatNumber(record.tpm_limit) }}<template v-if="record.daily_m_tokens"> · 日量 {{ formatNumber(record.daily_m_tokens) }} 百万</template></div>
              </template>
            </a-table-column>
            <a-table-column title="报价（元 / 百万 token，输入 / 输出）"><template #cell="{ record }">{{ price(record) }}<div v-if="record.note" class="ad-muted">{{ record.note }}</div></template></a-table-column>
          </template>
        </a-table>

        <div class="ad-sec">付款与开票</div>
        <a-descriptions :column="{ xs: 1, md: 2 }" size="small" :label-style="{ width: '110px' }">
          <a-descriptions-item label="接受的付款方式">{{ termsText(a.payment_terms) }}</a-descriptions-item>
          <a-descriptions-item label="开票税率">
            {{ a.tax_rate_ppm === null ? '—' : `${a.tax_rate_ppm / 10_000}%` }}
            <!-- 9%、13% 转人工复核 -->
            <div v-if="a.tax_rate_review" class="st-text-warning" style="font-size: 12px; color: var(--st-warning, #ff7d00)">{{ a.tax_rate_review }}</div>
          </a-descriptions-item>
        </a-descriptions>
        <div class="ad-muted">收款用供应商已验证的对公收款账户（户名须与企业名称一致），采购单提交时校验。</div>

        <div class="ad-sec">资质材料</div>
        <div v-if="!a.qual_files.length" class="ad-muted">—</div>
        <div v-for="f in a.qual_files" :key="f.key" class="ad-file">
          <a-tag size="small">{{ QUAL_KIND[f.kind] ?? f.kind }}</a-tag>
          <a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener">{{ f.name || '查看' }}</a>
          <span v-else-if="f.restricted" class="ad-muted">{{ f.name }}（法人证件仅运营、超管可看）</span>
          <span v-else>{{ f.name }}（文件不存在）</span>
        </div>

        <div class="ad-sec">联系人</div>
        <a-table :data="a.contacts" :pagination="false" size="small" row-key="phone">
          <template #columns>
            <a-table-column title="姓名"><template #cell="{ record }">{{ record.name }}<a-tag v-if="record.primary" size="small" color="arcoblue" class="ad-tag">主联系人</a-tag></template></a-table-column>
            <a-table-column title="角色" data-index="role" />
            <a-table-column title="手机" data-index="phone" />
            <a-table-column title="邮箱"><template #cell="{ record }">{{ record.email || '—' }}</template></a-table-column>
          </template>
        </a-table>

        <template v-if="a.purchase_orders.length">
          <div class="ad-sec">关联采购单</div>
          <div v-for="p in a.purchase_orders" :key="p.id" class="ad-file">
            <a-link @click="router.push(`/admin/procurement/orders/${p.id}`)">{{ p.po_no }}</a-link><span class="ad-muted">（{{ poStatusLabel(p.status) }}）</span>
          </div>
        </template>

        <div class="ad-sec">审核记录</div>
        <a-timeline>
          <a-timeline-item v-for="(e, i) in a.events" :key="i" :label="formatTime(e.created_at)">
            {{ APP_ACTION[e.action] ?? e.action }}<span class="ad-muted">（{{ e.actor_type === 'staff' ? e.actor ?? '平台' : e.actor_type === 'user' ? '供应商' : '系统' }}）</span>
            <span v-if="e.note">：{{ e.note }}</span>
          </a-timeline-item>
        </a-timeline>
        <div class="ad-muted">{{ a.agreement_note }}。</div>
      </template>
    </a-spin>
    <ReasonModal
      v-model:visible="reason.visible"
      :title="reason.kind === 'return' ? '退回补充' : '驳回申请'"
      :tip="reason.kind === 'return' ? '供应商改完可以重新提交（回到待初审）。' : '驳回后这张申请结束，供应商可以重新发起。'"
      label="理由（5～500 字，供应商可见）"
      :danger="reason.kind === 'reject'"
      :submit="submitReason"
    />
  </a-drawer>
</template>

<style scoped>
.ad-bar { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 12px; }
.ad-grow { flex: 1; }
.ad-gap { margin-bottom: 8px; }
.ad-sec { margin: 18px 0 8px; font-weight: 600; }
.ad-muted { color: var(--st-text-3); font-size: 12px; }
.ad-warn { color: rgb(var(--danger-6)); font-size: 12px; }
.ad-file { display: flex; align-items: center; gap: 8px; margin-bottom: 6px; font-size: 13px; }
.ad-tag { margin-left: 6px; }
</style>
