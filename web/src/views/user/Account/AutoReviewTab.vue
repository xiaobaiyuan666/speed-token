<script setup lang="ts">
/**
 * 「人工复核申请」：系统自动做出对你不利的结论（如自动驳回发票、自动暂停）后 30 天内，
 * 可以从站内信「申请人工复核」链接（/account?tab=auto-reviews&object_type=…&object_id=…）进来，
 * 或者直接在本页签上方「可以申请复核的系统结论」里选一单，写理由提交；工作人员复核后站内信告诉结果，结论以人工复核为准。
 * 系统对你有利的处理（如自动受理申诉）不是结论，不在这里。
 * 接口：GET/POST /api/console/auto-reviews；GET /api/console/auto-reviews/eligible。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { createAutoReview, listAutoReviewEligible, listMyAutoReviews, type AutoReviewEligible, type MyAutoReview } from '@/api/console/account'
import EmptyState from '@/components/EmptyState.vue'
import { formatTime } from '@/utils/format'
import { errMsg } from '@/views/public/Login/helpers'

const route = useRoute()
const router = useRouter()
const items = ref<MyAutoReview[]>([])
const total = ref(0)
const page = ref(1)
const loading = ref(false)
const loadError = ref('')

const eligible = ref<AutoReviewEligible[]>([])
const eligibleLoading = ref(false)
const eligibleError = ref('')

const STATUS: Record<MyAutoReview['status'], { label: string; color: string }> = {
  pending: { label: '待复核', color: 'orange' },
  upheld: { label: '维持系统结论', color: 'gray' },
  overturned: { label: '已改判', color: 'green' },
}

/** 「对象」列显示业务类别，不显示原始对象 ID */
const OBJECT_TYPE: Record<string, string> = {
  dispute: '争议',
  api_key: 'API Key',
  listing: '挂牌',
  asset: '资产',
  recharge_order: '充值订单',
  recharge_refund: '充值退款',
  statement: '对账单',
  settlement_request: '结算申请',
  income_transfer: '收入转入',
  trust_appeal: '验真申诉',
  identity_verification: '实名认证',
  user: '账户',
}
const objectText = (t: string) => OBJECT_TYPE[t] ?? '业务单据'

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listMyAutoReviews(page.value, { silent: true })
    items.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    items.value = []
    loadError.value = errMsg(e, '人工复核申请加载失败')
  } finally {
    loading.value = false
  }
}
async function loadEligible() {
  eligibleLoading.value = true
  eligibleError.value = ''
  try {
    eligible.value = (await listAutoReviewEligible({ silent: true })).items ?? []
  } catch (e) {
    eligibleError.value = errMsg(e, '加载失败')
  } finally {
    eligibleLoading.value = false
  }
}
onMounted(() => {
  load()
  loadEligible()
})

const prefill = computed(() => ({
  object_type: typeof route.query.object_type === 'string' ? route.query.object_type : '',
  object_id: typeof route.query.object_id === 'string' ? route.query.object_id : '',
}))
const prefillLabel = computed(() => eligible.value.find((x) => x.object_type === prefill.value.object_type && x.object_id === prefill.value.object_id)?.rule_label)
function pick(x: AutoReviewEligible) {
  formError.value = ''
  router.replace({ query: { ...route.query, object_type: x.object_type, object_id: x.object_id } })
}
function cancelForm() {
  const { object_type: _t, object_id: _i, ...rest } = route.query
  void _t
  void _i
  formError.value = ''
  router.replace({ query: rest })
}
const form = reactive({ reason: '' })
const formError = ref('')
const submitting = ref(false)
async function submit() {
  formError.value = ''
  const n = [...form.reason.trim()].length
  if (n < 5 || n > 1000) {
    formError.value = '请写清楚理由（5～1000 字）'
    return
  }
  submitting.value = true
  try {
    await createAutoReview({ ...prefill.value, reason: form.reason.trim() }, { silent: true })
    Message.success('已提交，工作人员复核后会站内信告诉你结果')
    form.reason = ''
    cancelForm()
    page.value = 1
    load()
    loadEligible()
  } catch (e) {
    formError.value = errMsg(e, '提交失败')
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <div>
    <a-card v-if="prefill.object_id" class="ar-form" :bordered="true" title="申请人工复核">
      <p class="ar-hint">
        <template v-if="prefillLabel">系统结论：{{ prefillLabel }}（{{ objectText(prefill.object_type) }}）。</template>请填写申请复核的理由，结果以人工复核为准。
      </p>
      <a-textarea v-model="form.reason" :max-length="1000" show-word-limit :auto-size="{ minRows: 3, maxRows: 8 }" placeholder="理由（5～1000 字）" />
      <a-alert v-if="formError" type="error" class="ar-err">{{ formError }}</a-alert>
      <a-space class="ar-actions">
        <a-button type="primary" :loading="submitting" @click="submit">提交申请</a-button>
        <a-button @click="cancelForm">取消</a-button>
      </a-space>
    </a-card>

    <a-card class="ar-form" :bordered="true" title="可申请复核的系统结论">
      <p class="ar-hint">系统自动处理结论作出后 30 天内可申请人工复核。</p>
      <EmptyState v-if="eligibleError" title="加载失败" :description="eligibleError"><a-button @click="loadEligible">重试</a-button></EmptyState>
      <a-spin v-else-if="eligibleLoading" class="ar-spin" />
      <p v-else-if="!eligible.length" class="ar-hint">暂无可申请复核的系统结论</p>
      <a-table v-else :data="eligible" row-key="object_id" :pagination="false" size="small">
        <template #columns>
          <a-table-column title="系统结论" data-index="rule_label" />
          <a-table-column title="对象" :width="200"><template #cell="{ record }">{{ objectText(record.object_type) }}</template></a-table-column>
          <a-table-column title="时间" :width="160">
            <template #cell="{ record }">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</template>
          </a-table-column>
          <a-table-column title="操作" :width="140">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="pick(record)">申请人工复核</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </a-card>

    <a-table :data="items" :loading="loading" row-key="id" :pagination="{ current: page, total, pageSize: 20 }" @page-change="(p: number) => { page = p; load() }">
      <template #columns>
        <a-table-column title="申请号" data-index="request_no" :width="200" />
        <a-table-column title="系统结论" data-index="rule_label" />
        <a-table-column title="对象" :width="180"><template #cell="{ record }">{{ objectText(record.object_type) }}</template></a-table-column>
        <a-table-column title="理由" data-index="reason" ellipsis tooltip />
        <a-table-column title="状态" :width="120">
          <template #cell="{ record }">
            <a-tag size="small" class="st-tag" :class="`st-tag--${STATUS[record.status as MyAutoReview['status']].color}`">{{ STATUS[record.status as MyAutoReview['status']].label }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="复核结论" data-index="conclusion" ellipsis tooltip>
          <template #cell="{ record }">{{ record.conclusion ?? '—' }}</template>
        </a-table-column>
        <a-table-column title="提交时间" :width="160">
          <template #cell="{ record }">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="loadError" title="加载失败" :description="loadError"><a-button @click="load">重试</a-button></EmptyState>
        <EmptyState v-else description="还没有人工复核申请" />
      </template>
    </a-table>
  </div>
</template>

<style scoped>
.ar-form { margin-bottom: 16px; }
.ar-hint { color: var(--st-text-2); margin: 0 0 8px; }
.ar-err { margin-top: 8px; }
.ar-actions { margin-top: 12px; }
.ar-spin { display: block; margin: 8px 0; }
</style>
