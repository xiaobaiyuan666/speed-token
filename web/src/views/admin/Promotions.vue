<script setup lang="ts">
/**
 * 拉新活动：兑换码批次、邀请奖励记录。都只发赠送余额（只能用于自营、不可退）。
 * 建批次、停用只限运营与超管（按钮按角色再分）；财务只读。明文码只在建好时显示一次，当场复制或下载 CSV。
 * 被拦（关联账号、不是新用户、没充值）的记录与证据在批次详情里看；邀请奖励的关联证据在列表「原因」列悬停看。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import {
  createCouponBatch,
  disableCouponBatch,
  getCouponBatch,
  listCouponBatches,
  listReferralRewards,
  type BatchDetail,
  type CouponBatch,
  type ReferralRewardPage,
} from '@/api/admin/promo'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatMoney, formatTime, microToYuan, yuanToMicro } from '@/utils/format'
import { copyToClipboard } from '@/utils/clipboard'
import { BATCH_STATE_COLOR, BATCH_STATE_LABEL, PROMO_SKIP_LABEL, couponCsv, giftHitText } from '@/utils/promo'
import { catName } from './AccountLinks/labels'
import { toastErr } from './admin2/helpers'
import { settingRuleLink } from '@/utils/settings-nav'
import { useRowClick } from '@/composables/row-click'
import UserPicker from '@/components/UserPicker.vue'
import ReasonModal from '@/components/ReasonModal.vue'

const session = useAdminSessionStore()
const canEdit = computed(() => session.role === 'super' || session.role === 'ops')
const tab = ref('coupons')
const t = (v: string | null | undefined) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm') : '—')

// ---- 兑换码批次 ----
const batches = ref<CouponBatch[]>([])
const batchTotal = ref(0)
const batchQ = reactive({ page: 1, page_size: 20, status: 'all' })
const batchLoading = ref(false)
const batchError = ref(false)

async function loadBatches() {
  batchLoading.value = true
  try {
    const r = await listCouponBatches({ ...batchQ }, { silent: true })
    batches.value = r.items
    batchTotal.value = r.total
    batchError.value = false
  } catch (e) {
    batches.value = []
    batchError.value = true
    toastErr(e)
  } finally {
    batchLoading.value = false
  }
}

const createOpen = ref(false)
const creating = ref(false)
const form = reactive({
  name: '',
  amount: '',
  count: 100,
  range: [] as string[],
  newOnly: false,
  newDays: 30,
  requirePaid: true,
  note: '',
})
const amountMicros = computed(() => {
  const v = yuanToMicro(form.amount)
  return v === null ? null : Number(v)
})
const formError = computed(() => {
  if (form.name.trim().length < 2) return '批次名称至少 2 个字'
  if (amountMicros.value === null || amountMicros.value <= 0 || amountMicros.value > 100_000_000 || amountMicros.value % 10_000 !== 0) return '每个码的金额 0.01～100 元，精确到分'
  if (!form.count || form.count < 1 || form.count > 10000) return '码数 1～10000'
  if (form.range.length !== 2) return '请选择有效期'
  return ''
})

function openCreate() {
  Object.assign(form, { name: '', amount: '', count: 100, range: [], newOnly: false, newDays: 30, requirePaid: true, note: '' })
  createOpen.value = true
}

const created = ref<{ batch: CouponBatch; codes: string[] } | null>(null)

/** 建批次：成功返回 true（弹窗关闭），失败留在弹窗里 */
async function submitCreate(): Promise<boolean> {
  if (formError.value || creating.value) return false
  creating.value = true
  try {
    const r = await createCouponBatch({
      name: form.name.trim(),
      amount_micros: amountMicros.value!,
      total_count: form.count,
      valid_from: new Date(form.range[0]).toISOString(),
      valid_to: new Date(form.range[1]).toISOString(),
      new_users_only: form.newOnly,
      new_user_days: form.newDays,
      require_paid: form.requirePaid,
      note: form.note.trim() || undefined,
    })
    created.value = r
    void loadBatches()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    creating.value = false
  }
}

async function copyCodes() {
  if (!created.value) return
  if (await copyToClipboard(created.value.codes.join('\n'))) Message.success(`已复制 ${created.value.codes.length} 个兑换码`)
}

function downloadCodes() {
  const c = created.value
  if (!c) return
  const blob = new Blob([couponCsv(c.batch.name, microToYuan(c.batch.amount_micros, 2, false), c.codes)], { type: 'text/csv;charset=utf-8' })
  const a = document.createElement('a')
  a.href = URL.createObjectURL(blob)
  a.download = `兑换码-${c.batch.name}-${c.batch.id}.csv`
  a.click()
  setTimeout(() => URL.revokeObjectURL(a.href), 1000)
}

const detail = ref<BatchDetail | null>(null)
const detailOpen = ref(false)
async function openDetail(b: CouponBatch) {
  detailOpen.value = true
  detail.value = null
  try {
    detail.value = await getCouponBatch(b.id)
  } catch (e) {
    toastErr(e)
    detailOpen.value = false
  }
}

const disableTarget = ref<CouponBatch | null>(null)
const disableOpen = ref(false)
function openDisable(b: CouponBatch) {
  disableTarget.value = b
  disableOpen.value = true
}
async function submitDisable(reason: string) {
  const b = disableTarget.value
  if (!b) return
  try {
    await disableCouponBatch(b.id, reason)
  } catch (e) {
    toastErr(e)
    throw e
  }
  Message.success('已停用')
  void loadBatches()
}

// ---- 邀请奖励 ----
const rewards = ref<ReferralRewardPage | null>(null)
const rewardQ = reactive({ page: 1, page_size: 20, status: 'all', reason: '', user_id: '' })
const rewardLoading = ref(false)
const rewardError = ref(false)
async function loadRewards() {
  rewardLoading.value = true
  try {
    rewards.value = await listReferralRewards({
      page: rewardQ.page,
      page_size: rewardQ.page_size,
      status: rewardQ.status,
      reason: rewardQ.reason || undefined,
      user_id: rewardQ.user_id.trim() || undefined,
    }, { silent: true })
    rewardError.value = false
  } catch (e) {
    rewards.value = null
    rewardError.value = true
    toastErr(e)
  } finally {
    rewardLoading.value = false
  }
}

function onTab(k: string | number) {
  tab.value = String(k)
  if (tab.value === 'referrals' && !rewards.value) void loadRewards()
}

const skipText = (r: string | null | undefined) => (r ? (PROMO_SKIP_LABEL[r] ?? r) : '')

onMounted(loadBatches)
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => openDetail(r))
</script>

<template>
  <div class="st-page promos">
    <PageHeader description="兑换码与邀请奖励，只发赠送余额。" help="赠送余额仅限平台自营模型使用，不可退款。关联账号不重复发放奖励。">
      <template #extra>
        <a-button v-if="canEdit && tab === 'coupons'" type="primary" @click="openCreate">新建兑换码批次</a-button>
      </template>
    </PageHeader>

    <a-tabs :active-key="tab" @change="onTab">
      <a-tab-pane key="coupons" title="兑换码">
        <div class="promos__bar">
          <a-radio-group v-model="batchQ.status" type="button" size="small" @change="batchQ.page = 1; loadBatches()">
            <a-radio value="all">全部</a-radio>
            <a-radio value="active">有效</a-radio>
            <a-radio value="disabled">已停用</a-radio>
          </a-radio-group>
        </div>
        <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
          :data="batches"
          :loading="batchLoading"
          row-key="id"
          :pagination="{ current: batchQ.page, pageSize: batchQ.page_size, total: batchTotal, showTotal: true }"
          @page-change="(p: number) => { batchQ.page = p; loadBatches() }"
        >
          <template #empty>
            <EmptyState v-if="batchError" title="加载失败"><a-button @click="loadBatches()">重试</a-button></EmptyState>
            <EmptyState v-else compact title="没有兑换码批次" />
          </template>
          <template #columns>
            <a-table-column title="批次">
              <template #cell="{ record }">
                <a-link @click="openDetail(record)">{{ record.name }}</a-link>
                <div v-if="record.note" class="promos__sub">{{ record.note }}</div>
              </template>
            </a-table-column>
            <a-table-column title="每码金额" align="right" :width="110"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
            <a-table-column title="已兑 / 总数" align="right" :width="110">
              <template #cell="{ record }">{{ record.redeemed_count }} / {{ record.total_count }}<div v-if="record.denied_count" class="promos__warn">未通过 {{ record.denied_count }}</div></template>
            </a-table-column>
            <a-table-column title="有效期" :width="200"><template #cell="{ record }">{{ t(record.valid_from) }}<br />至 {{ t(record.valid_to) }}</template></a-table-column>
            <a-table-column title="条件" :width="180">
              <template #cell="{ record }">
                <div>{{ record.require_paid ? '仅限已充值用户兑换' : '不要求充值' }}</div>
                <div v-if="record.new_users_only">注册不满 {{ record.new_user_days }} 天</div>
              </template>
            </a-table-column>
            <a-table-column title="状态" :width="100">
              <template #cell="{ record }"><a-tag size="small" :color="BATCH_STATE_COLOR[record.state]">{{ BATCH_STATE_LABEL[record.state] ?? record.state }}</a-tag></template>
            </a-table-column>
            <a-table-column title="创建人 / 时间" :width="150"><template #cell="{ record }">{{ record.created_by_name || '—' }}<div class="promos__sub">{{ t(record.created_at) }}</div></template></a-table-column>
            <a-table-column title="操作" :width="90">
              <template #cell="{ record }">
                <a-button v-if="canEdit && record.status === 'active'" type="text" size="small" status="danger" @click="openDisable(record)">停用</a-button>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </a-tab-pane>

      <a-tab-pane key="referrals" title="邀请奖励">
        <div v-if="rewards" class="promos__today">
          今天已发 {{ rewards.today.rewarded }} 对、未发 {{ rewards.today.skipped }} 对，合计 <Money :value="rewards.today.micros" />（上限 <Money :value="rewards.rules.daily_total_micros" />）。
          规则：邀请人 <Money :value="rewards.rules.inviter_reward_micros" />、被邀请人 <Money :value="rewards.rules.invitee_reward_micros" />，首次单笔到账 ≥
          <Money :value="rewards.rules.min_recharge_micros" />；邀请人每天 {{ rewards.rules.inviter_daily_max }} 次、每月 {{ rewards.rules.inviter_monthly_max }} 次（<router-link v-if="session.role === 'super'" :to="settingRuleLink('referral_inviter_reward')">在系统设置中修改</router-link><template v-else>可在系统设置中修改</template>）。
        </div>
        <div class="promos__bar">
          <a-radio-group v-model="rewardQ.status" type="button" size="small" @change="rewardQ.page = 1; loadRewards()">
            <a-radio value="all">全部</a-radio>
            <a-radio value="rewarded">已发</a-radio>
            <a-radio value="skipped">未发</a-radio>
          </a-radio-group>
          <a-select v-model="rewardQ.reason" size="small" allow-clear placeholder="未发原因" style="width: 180px" @change="rewardQ.page = 1; loadRewards()">
            <a-option v-for="k in ['related', 'inviter_daily', 'inviter_monthly', 'daily_total', 'inviter_inactive', 'invitee_inactive', 'disabled']" :key="k" :value="k">{{ skipText(k) }}</a-option>
          </a-select>
          <UserPicker v-model="rewardQ.user_id" placeholder="邀请人或被邀请人" width="240px" @change="rewardQ.page = 1; loadRewards()" />
        </div>
        <a-table size="small"
          :data="rewards?.items ?? []"
          :loading="rewardLoading"
          row-key="id"
          :pagination="{ current: rewardQ.page, pageSize: rewardQ.page_size, total: rewards?.total ?? 0, showTotal: true }"
          @page-change="(p: number) => { rewardQ.page = p; loadRewards() }"
        >
          <template #empty>
            <EmptyState v-if="rewardError" title="加载失败"><a-button @click="loadRewards()">重试</a-button></EmptyState>
            <EmptyState v-else compact title="没有邀请奖励记录" />
          </template>
          <template #columns>
            <a-table-column title="时间" :width="140"><template #cell="{ record }">{{ t(record.created_at) }}</template></a-table-column>
            <a-table-column title="邀请人"><template #cell="{ record }"><span :title="record.inviter_id">{{ record.inviter_name || record.inviter_id }}</span></template></a-table-column>
            <a-table-column title="被邀请人"><template #cell="{ record }"><span :title="record.invitee_id">{{ record.invitee_name || record.invitee_id }}</span></template></a-table-column>
            <a-table-column title="邀请人奖励" align="right" :width="100"><template #cell="{ record }"><Money :value="record.inviter_amount_micros" /></template></a-table-column>
            <a-table-column title="被邀请人奖励" align="right" :width="100"><template #cell="{ record }"><Money :value="record.invitee_amount_micros" /></template></a-table-column>
            <a-table-column title="结果 / 原因" :width="260">
              <template #cell="{ record }">
                <a-tag size="small" :color="record.status === 'rewarded' ? 'green' : 'orange'">{{ record.status === 'rewarded' ? '已发' : '未发' }}</a-tag>
                <span v-if="record.skip_reason" class="promos__reason">{{ skipText(record.skip_reason) }}</span>
                <div v-if="record.inviter_skip_reason" class="promos__sub">{{ skipText(record.inviter_skip_reason) }}</div>
                <div v-if="record.evidence" class="promos__sub">{{ giftHitText(record.evidence, catName) }}</div>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </a-tab-pane>
    </a-tabs>

    <!-- 新建批次 -->
    <a-modal :mask-closable="false" v-model:visible="createOpen" title="新建兑换码批次" :ok-loading="creating" :ok-button-props="{ disabled: !!formError }" ok-text="生成兑换码" :on-before-ok="submitCreate">
      <a-form :model="form" layout="vertical">
        <a-form-item label="批次名称" required><a-input v-model="form.name" :max-length="40" placeholder="如：11 月社群活动" /></a-form-item>
        <a-form-item label="每个码兑换的赠送余额（元）" required>
          <a-input v-model="form.amount" placeholder="0.01～100"><template #prefix>¥</template></a-input>
        </a-form-item>
        <a-form-item label="码数" required><a-input-number v-model="form.count" :min="1" :max="10000" /></a-form-item>
        <a-form-item label="有效期" required><a-range-picker v-model="form.range" show-time value-format="YYYY-MM-DD HH:mm:ss" style="width: 100%" /></a-form-item>
        <a-form-item label="条件">
          <a-space direction="vertical">
            <a-checkbox v-model="form.requirePaid">仅限已充值用户兑换</a-checkbox>
            <a-space>
              <a-checkbox v-model="form.newOnly">只限新用户：注册不满</a-checkbox>
              <a-input-number v-model="form.newDays" :min="1" :max="365" size="small" style="width: 90px" :disabled="!form.newOnly" />
              <span>天</span>
            </a-space>
          </a-space>
        </a-form-item>
        <a-form-item label="备注"><a-input v-model="form.note" :max-length="200" /></a-form-item>
      </a-form>
      <div v-if="formError" class="promos__warn">{{ formError }}</div>
      <div v-else class="promos__sub">合计最多发放 {{ formatMoney((amountMicros ?? 0) * form.count) }}；每人每批限一次，同一人的关联账号同批只能兑一个。</div>
    </a-modal>

    <!-- 建好后的明文码：只显示这一次 -->
    <a-modal :visible="!!created" title="兑换码已生成" :mask-closable="false" :footer="false" :width="560" @cancel="created = null">
      <template v-if="created">
        <a-alert type="warning" class="promos__alert">兑换码仅显示一次，请立即复制或下载。</a-alert>
        <div class="promos__sub">{{ created.batch.name }} · 每码 <Money :value="created.batch.amount_micros" /> · 共 {{ created.codes.length }} 个</div>
        <pre class="promos__codes">{{ created.codes.join('\n') }}</pre>
        <a-space>
          <a-button type="primary" @click="downloadCodes">下载 CSV</a-button>
          <a-button @click="copyCodes">复制全部</a-button>
          <a-button @click="created = null">完成</a-button>
        </a-space>
      </template>
    </a-modal>

    <!-- 批次详情 -->
    <a-drawer v-model:visible="detailOpen" width="min(760px, 100vw)" :footer="false" title="批次详情">
      <a-spin :loading="!detail" style="display: block">
        <template v-if="detail">
          <a-descriptions :column="2" size="small" bordered>
            <a-descriptions-item label="批次">{{ detail.batch.name }}</a-descriptions-item>
            <a-descriptions-item label="批次 ID"><CopyText :text="detail.batch.id" /></a-descriptions-item>
            <a-descriptions-item label="状态">{{ BATCH_STATE_LABEL[detail.batch.state] }}</a-descriptions-item>
            <a-descriptions-item label="每码金额"><Money :value="detail.batch.amount_micros" /></a-descriptions-item>
            <a-descriptions-item label="已兑 / 总数">{{ detail.batch.redeemed_count }} / {{ detail.batch.total_count }}</a-descriptions-item>
            <a-descriptions-item label="有效期" :span="2">{{ t(detail.batch.valid_from) }} 至 {{ t(detail.batch.valid_to) }}</a-descriptions-item>
            <a-descriptions-item v-if="detail.batch.disable_reason" label="停用理由" :span="2">{{ detail.batch.disable_reason }}（{{ t(detail.batch.disabled_at) }}）</a-descriptions-item>
          </a-descriptions>
          <h4 class="promos__h">兑换记录（{{ detail.redemptions.length }}）</h4>
          <a-table :data="detail.redemptions" size="small" :pagination="{ pageSize: 10 }" row-key="code_tail">
            <template #columns>
              <a-table-column title="码尾号" data-index="code_tail" :width="90" />
              <a-table-column title="账号"><template #cell="{ record }"><span :title="record.user_id">{{ record.user_name || record.user_id }}</span></template></a-table-column>
              <a-table-column title="时间" :width="150"><template #cell="{ record }">{{ t(record.redeemed_at) }}</template></a-table-column>
            </template>
          </a-table>
          <h4 class="promos__h">未通过记录（{{ detail.denials.length }}）</h4>
          <a-table :data="detail.denials" size="small" :pagination="{ pageSize: 10 }" row-key="created_at">
            <template #columns>
              <a-table-column title="账号"><template #cell="{ record }"><span :title="record.user_id">{{ record.user_name || record.user_id }}</span></template></a-table-column>
              <a-table-column title="原因">
                <template #cell="{ record }">{{ skipText(record.reason) }}<div v-if="record.evidence" class="promos__sub">{{ giftHitText(record.evidence, catName) }}</div></template>
              </a-table-column>
              <a-table-column title="时间" :width="150"><template #cell="{ record }">{{ t(record.created_at) }}</template></a-table-column>
            </template>
          </a-table>
        </template>
      </a-spin>
    </a-drawer>

    <!-- 停用 -->
    <ReasonModal v-model:visible="disableOpen" title="停用兑换码批次" label="停用理由" placeholder="停用理由（必填）" tip="停用后这一批还没兑的码不能再兑，已兑的不收回。" :min-length="2" :max-length="200" danger :submit="submitDisable" />
  </div>
</template>

<style scoped>
.promos__bar { display: flex; gap: 8px; flex-wrap: wrap; margin-bottom: 12px; align-items: center; }
.promos__sub { font-size: 12px; color: var(--color-text-3); }
.promos__warn { font-size: 12px; color: rgb(var(--warning-6)); }
.promos__reason { margin-left: 6px; font-size: 13px; }
.promos__today { font-size: 13px; color: var(--color-text-2); margin-bottom: 12px; line-height: 1.8; }
.promos__alert { margin-bottom: 8px; }
.promos__codes { max-height: 280px; overflow: auto; background: var(--color-fill-2); padding: 8px 12px; border-radius: 4px; font-size: 13px; margin: 8px 0 12px; }
.promos__h { margin: 16px 0 8px; font-size: 14px; }
</style>
