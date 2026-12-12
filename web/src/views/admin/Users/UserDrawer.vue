<script setup lang="ts">
/**
 * 用户详情抽屉：基本信息、实名、卖出能力与卖家档案、钱包三科目、卖出收入、挂牌与 Key 计数。
 * 操作：禁用 / 启用账号（运营、超管）；冻结 / 解冻卖出能力（运营、超管，单人执行，写审计）；
 * 修改卖家档案（运营发起、超管复核）；调账（财务发起、超管复核）。
 * 导出资金流水 CSV（财务、超管）：GET /api/admin/users/{id}/wallet-transactions/export，钱包流水与卖出收入台账合并，
 * 服务端先写审计再出文件。管理端没有全站流水列表，按用户导出。
 * 标题显示企业名称或脱敏手机号（用户编号在后）；「相关记录」一行链接带 ?user= 打开已筛好的充值、退款、调用、争议、风控、调账列表
 * （按目标页角色过滤，Users/related-links.ts）。点链接先关抽屉再跳转；目标就是当前页时整页重新挂载。
 */
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { refreshPage } from '@/utils/page-refresh'
import { Message } from '@arco-design/web-vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  changeUserPhone,
  disableUser,
  enableUser,
  getAdminUser,
  reviewSellerProfile,
  sellFreeze,
  sellUnfreeze,
  type AdminUserDetail,
  type UserActionResult,
} from '@/api/admin/users'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { LISTING_STATUS } from '@/utils/status'
import { autoApproveText, fourEyesText, KYC_TYPE, toastErr, up, USER_STATUS } from '../admin2/helpers'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import AmountCell from './AmountCell.vue'
import AdjustModal from './AdjustModal.vue'
import ProfileModal from './ProfileModal.vue'
import { downloadFile } from '@/utils/download'
import { exportFileName, exportUrl } from '@/utils/export-url'
import { drawerTitle, isSellerStatus, relatedLinks } from './related-links'

const props = defineProps<{ visible: boolean; userId: string | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [] }>()

const session = useAdminSessionStore()
const canOperate = computed(() => session.hasRole(['ops']))
const canAdjust = computed(() => session.hasRole(['finance']))
const isSuper = computed(() => session.role === 'super')
const route = useRoute()
const router = useRouter()
const related = computed(() => (u.value ? relatedLinks(u.value.id, (r) => session.hasRole(r), { isSeller: isSellerStatus(u.value.sell_status) }) : []))
/** 目标与当前同一页（如在风控事件页打开的抽屉点「风控事件」）时整页重新挂载，按新的地址栏参数重新筛选 */
function openRelated(to: string) {
  emit('update:visible', false)
  const same = router.resolve(to).path === route.path
  void router.push(to).then(() => same && refreshPage())
}

/* 导出该用户的资金流水（account 为空 = 全部科目，含卖出收入台账） */
const txAccount = ref<'' | 'wallet' | 'cash' | 'gift' | 'frozen' | 'income'>('')
const exportingTx = ref(false)
async function exportTx() {
  if (!u.value) return
  exportingTx.value = true
  try {
    await downloadFile(
      exportUrl(`/api/admin/users/${encodeURIComponent(u.value.id)}/wallet-transactions/export`, { account: txAccount.value }),
      exportFileName(`资金流水_${u.value.id}`),
    )
  } finally {
    exportingTx.value = false
  }
}

const u = ref<AdminUserDetail | null>(null)
const loading = ref(false)
async function load() {
  if (!props.userId) return
  loading.value = true
  try {
    u.value = await getAdminUser(props.userId)
  } catch {
    u.value = null
  } finally {
    loading.value = false
  }
}
watch(
  () => [props.visible, props.userId],
  () => {
    if (props.visible) load()
  },
  { immediate: true },
)

type Act = 'disable' | 'enable' | 'freeze' | 'unfreeze'
const actVisible = ref(false)
const act = ref<Act>('disable')
const ACT_META: Record<Act, { title: string; tip: string; ok: string; danger: boolean }> = {
  disable: {
    title: '禁用账号',
    tip: '禁用后该用户立即下线，全部 API Key 停用、挂牌暂停，余额与收入保留。',
    ok: '禁用',
    danger: true,
  },
  enable: { title: '启用账号', tip: '启用后用户可重新登录；因禁用而暂停的挂牌会自动恢复，卖家自己暂停的不动。', ok: '启用', danger: false },
  freeze: {
    title: '冻结卖出能力',
    tip: '冻结后该用户全部挂牌暂停，不能上架、转入余额或申请结算，买入不受影响；已出对账单的金额按结算规则处理。',
    ok: '冻结',
    danger: true,
  },
  unfreeze: { title: '解冻卖出能力', tip: '解冻后挂牌不自动恢复，需卖家自行恢复。', ok: '解冻', danger: false },
}
function openAct(a: Act) {
  act.value = a
  actVisible.value = true
}
async function doAct(reason: string) {
  if (!u.value) return
  const fn = { disable: disableUser, enable: enableUser, freeze: sellFreeze, unfreeze: sellUnfreeze }[act.value]
  try {
    const r: UserActionResult = await fn(u.value.id, { reason }, { silent: true })
    u.value = r.user
    const extra =
      r.effects.listings_paused !== null && r.effects.listings_paused > 0
        ? `，已暂停 ${r.effects.listings_paused} 个挂牌`
        : r.effects.listing_pause_pending
          ? '，挂牌暂停处理中'
          : ''
    Message.success(`${ACT_META[act.value].title}成功${extra}${r.effects.sessions_revoked ? '，已强制下线' : ''}`)
    emit('changed')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

/* 超管协助更换手机号（用户自助更换要登录密码，旧号停用又忘了密码的由客服在这里处理） */
const phoneVisible = ref(false)
const phoneForm = ref({ phone: '', reason: '' })
const phoneErr = ref('')
function openPhone() {
  phoneForm.value = { phone: '', reason: '' }
  phoneErr.value = ''
  phoneVisible.value = true
}
async function doPhone(): Promise<boolean> {
  if (!u.value) return true
  const phone = phoneForm.value.phone.replace(/\s|-/g, '')
  if (!/^1[3-9]\d{9}$/.test(phone)) {
    phoneErr.value = '请输入 11 位手机号'
    return false
  }
  if (!phoneForm.value.reason.trim()) {
    phoneErr.value = '请填写原因（如核对本人身份的方式）'
    return false
  }
  try {
    const r = await changeUserPhone(u.value.id, { phone, reason: phoneForm.value.reason.trim() }, { silent: true })
    u.value = r.user
    Message.success(`手机号已更换${r.effects.sessions_revoked ? '，用户已强制下线，需用新手机号收验证码登录' : ''}`)
    emit('changed')
    return true
  } catch (e) {
    toastErr(e)
    return false
  }
}

const adjustVisible = ref(false)
const profileVisible = ref(false)
const pcReviewVisible = ref(false)
const pcApprove = ref(true)
function openPcReview(approve: boolean) {
  pcApprove.value = approve
  pcReviewVisible.value = true
}
async function doPcReview(opinion: string) {
  if (!u.value) return
  try {
    await reviewSellerProfile(u.value.id, { approve: pcApprove.value, opinion: opinion || undefined }, { silent: true })
    Message.success(pcApprove.value ? '已复核通过，卖家档案已更新' : '已驳回修改')
    await load()
    emit('changed')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

const sellerStatus = computed(() => u.value?.sell_status ?? 'none')
const pc = computed(() => u.value?.pending_seller_profile_change ?? null)
const autoText = autoApproveText
const listingLabel = (k: string) => (LISTING_STATUS as Record<string, { label: string }>)[k.toUpperCase()]?.label ?? k
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <div class="ud-title">
        <span>{{ drawerTitle(u) }}</span> <span v-if="u" class="st-num ud-id">{{ u.id }}</span>
        <LabelTag v-if="u" :map="USER_STATUS" :value="u.status" />
      </div>
    </template>
    <a-spin :loading="loading" class="ud-spin">
      <template v-if="u">
        <div class="ud-actions">
          <template v-if="canOperate">
            <a-button v-if="u.status === 'active'" status="danger" @click="openAct('disable')">禁用账号</a-button>
            <a-button v-else-if="u.status === 'disabled'" @click="openAct('enable')">启用账号</a-button>
            <a-button v-if="sellerStatus === 'approved'" status="warning" @click="openAct('freeze')">冻结卖出</a-button>
            <a-button v-else-if="sellerStatus === 'frozen'" @click="openAct('unfreeze')">解冻卖出</a-button>
            <a-button v-if="u.seller_profile" :disabled="!!pc" @click="profileVisible = true">修改卖家档案</a-button>
          </template>
          <a-tooltip v-if="canAdjust" content="调账记入余额或卖出收入，不会原路退回；原路退款须由用户在钱包中对充值申请退款">
            <a-button type="primary" @click="adjustVisible = true">发起调账</a-button>
          </a-tooltip>
        </div>
        <div v-if="related.length" class="ud-related">
          <span class="ud-related__label">相关记录</span>
          <a-link v-for="l in related" :key="l.key" :href="l.to" @click.prevent="openRelated(l.to)">{{ l.label }}</a-link>
        </div>

        <div class="st-section-title">基本信息</div>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="用户 ID"><CopyText :text="u.id" /></a-descriptions-item>
          <a-descriptions-item label="手机号">{{ u.phone_masked }}<a-link v-if="isSuper && u.status !== 'closed'" class="ud-phone" @click="openPhone">更换</a-link></a-descriptions-item>
          <a-descriptions-item label="邮箱">{{ u.email_masked || '—' }}</a-descriptions-item>
          <a-descriptions-item label="注册时间">{{ formatTime(u.created_at) }}</a-descriptions-item>
          <a-descriptions-item label="调用开通">{{ u.engine_synced_at ? `已开通（${formatTime(u.engine_synced_at)}）` : '未开通' }}</a-descriptions-item>
          <a-descriptions-item label="API Key">启用 {{ u.api_key_counts.active }} / 共 {{ u.api_key_counts.total }}</a-descriptions-item>
        </a-descriptions>

        <div class="st-section-title">实名与卖出</div>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="实名类型">{{ KYC_TYPE[u.kyc_type] ?? u.kyc_type }}</a-descriptions-item>
          <a-descriptions-item label="最近实名">
            <template v-if="u.kyc">
              <StatusTag kind="kyc" :value="up(u.kyc.status)" :kyc-type="u.kyc.kind === 'enterprise' ? 2 : 1" />
              {{ u.kyc.real_name_masked }}
            </template>
            <template v-else>未提交</template>
          </a-descriptions-item>
          <a-descriptions-item label="卖出能力"><StatusTag kind="sellAbility" :value="up(u.sell_status)" /></a-descriptions-item>
          <a-descriptions-item label="在售挂牌">{{ u.listed_count }}</a-descriptions-item>
          <a-descriptions-item v-if="u.sell_frozen_reason" label="冻结原因" :span="2">{{ u.sell_frozen_reason }}</a-descriptions-item>
          <template v-if="u.seller_profile">
            <a-descriptions-item label="观察期">{{ u.seller_profile.hold_days }} 天</a-descriptions-item>
            <a-descriptions-item label="挂牌上限">{{ u.seller_profile.listing_limit }}</a-descriptions-item>
            <a-descriptions-item label="上架审核方式">{{ autoText(u.seller_profile.auto_approve) }}</a-descriptions-item>
            <a-descriptions-item label="自营">{{ u.seller_profile.is_self_operated ? '是' : '否' }}</a-descriptions-item>
          </template>
          <a-descriptions-item label="挂牌分布" :span="2">
            <span v-for="(n, k) in u.listing_counts" :key="k" class="ud-count">{{ listingLabel(String(k)) }} {{ n }}</span>
            <span v-if="!Object.keys(u.listing_counts).length">无</span>
          </a-descriptions-item>
        </a-descriptions>

        <a-alert v-if="pc" type="warning" class="ud-pc">
          <div>卖家档案修改{{ fourEyesText('待超管复核', '待复核') }}（<template v-if="!session.singleAdmin">{{ pc.requested_by_name || '—' }} · </template>{{ formatTime(pc.requested_at, 'MM-DD HH:mm') }} 提交）：</div>
          <div class="ud-pc__line">
            <span v-if="pc.changes?.hold_days !== undefined">观察期 {{ pc.before?.hold_days }} → {{ pc.changes.hold_days }} 天；</span>
            <span v-if="pc.changes?.listing_limit !== undefined">挂牌上限 {{ pc.before?.listing_limit }} → {{ pc.changes.listing_limit }}；</span>
            <span v-if="pc.changes && 'auto_approve' in pc.changes">上架审核方式 {{ autoText(pc.before?.auto_approve) }} → {{ autoText(pc.changes.auto_approve) }}；</span>
            原因：{{ pc.reason }}
          </div>
          <div v-if="isSuper" class="ud-pc__btns">
            <a-button size="small" status="danger" @click="openPcReview(false)">驳回</a-button>
            <a-button size="small" type="primary" @click="openPcReview(true)">复核通过</a-button>
          </div>
        </a-alert>

        <div class="st-section-title ud-wallet-title">
          <span>钱包<span v-if="u.amount_detail.masked" class="ud-mask">金额按区间显示</span></span>
          <span v-if="canAdjust" class="ud-export">
            <a-select v-model="txAccount" size="small" style="width: 150px">
              <a-option value="">全部科目</a-option>
              <a-option value="wallet">钱包（不含卖出收入）</a-option>
              <a-option value="cash">充值余额</a-option>
              <a-option value="gift">赠送余额</a-option>
              <a-option value="frozen">退款处理中</a-option>
              <a-option value="income">卖出收入</a-option>
            </a-select>
            <a-tooltip content="导出该用户的资金流水 CSV，单次上限 10 万行">
              <a-button size="small" :loading="exportingTx" @click="exportTx">导出流水 CSV</a-button>
            </a-tooltip>
          </span>
        </div>
        <a-descriptions :column="3" size="small" bordered>
          <a-descriptions-item label="充值余额·可退"><AmountCell :amounts="u.amount_detail" k="cash_refundable_micros" /></a-descriptions-item>
          <a-descriptions-item label="充值余额·收入转入"><AmountCell :amounts="u.amount_detail" k="cash_transferred_micros" /></a-descriptions-item>
          <a-descriptions-item label="赠送余额"><AmountCell :amounts="u.amount_detail" k="gift_micros" /></a-descriptions-item>
          <a-descriptions-item label="退款处理中"><AmountCell :amounts="u.amount_detail" k="frozen_micros" /></a-descriptions-item>
          <a-descriptions-item label="累计入账"><AmountCell :amounts="u.amount_detail" k="total_credited_micros" /></a-descriptions-item>
          <a-descriptions-item label="累计消费"><AmountCell :amounts="u.amount_detail" k="total_consumed_micros" /></a-descriptions-item>
        </a-descriptions>

        <div class="st-section-title">卖出收入</div>
        <a-descriptions :column="3" size="small" bordered>
          <a-descriptions-item label="待结算"><AmountCell :amounts="u.amount_detail" k="income_pending_micros" /></a-descriptions-item>
          <a-descriptions-item label="可用"><AmountCell :amounts="u.amount_detail" k="income_payable_micros" /></a-descriptions-item>
          <a-descriptions-item label="结算中"><AmountCell :amounts="u.amount_detail" k="income_requested_micros" /></a-descriptions-item>
          <a-descriptions-item label="已结算"><AmountCell :amounts="u.amount_detail" k="income_settled_micros" /></a-descriptions-item>
          <a-descriptions-item label="已转入余额"><AmountCell :amounts="u.amount_detail" k="income_transferred_micros" /></a-descriptions-item>
          <a-descriptions-item label="欠款"><AmountCell :amounts="u.amount_detail" k="debt_micros" /></a-descriptions-item>
          <a-descriptions-item label="保证金"><AmountCell :amounts="u.amount_detail" k="deposit_micros" /></a-descriptions-item>
          <a-descriptions-item label="应缴保证金"><AmountCell :amounts="u.amount_detail" k="deposit_required_micros" /></a-descriptions-item>
        </a-descriptions>
      </template>
      <div v-else-if="!loading" class="ud-empty">用户不存在或加载失败</div>
    </a-spin>

    <ReasonModal v-model:visible="actVisible" :title="ACT_META[act].title" :tip="ACT_META[act].tip" :ok-text="ACT_META[act].ok" :danger="ACT_META[act].danger" :submit="doAct" />
    <a-modal v-model:visible="phoneVisible" title="更换手机号" :on-before-ok="doPhone" ok-text="确认更换" unmount-on-close>
      <p class="ud-phone-tip">
        用于用户旧手机号停用、又忘记登录密码的情况（能登录的用户请让其在「账号 › 基本资料」自助更换）。请先核对本人身份，例如核对实名姓名与证件号后四位。
        更换后用户全部登录失效，需用新手机号收验证码登录。
      </p>
      <a-alert v-if="phoneErr" type="error" style="margin-bottom: 12px">{{ phoneErr }}</a-alert>
      <a-form :model="phoneForm" layout="vertical">
        <a-form-item label="新手机号"><a-input v-model="phoneForm.phone" :max-length="13" placeholder="11 位手机号" /></a-form-item>
        <a-form-item label="原因"><a-textarea v-model="phoneForm.reason" :max-length="500" placeholder="如：旧号已停用，已核对实名姓名与证件号后四位" :auto-size="{ minRows: 2, maxRows: 4 }" /></a-form-item>
      </a-form>
    </a-modal>
    <AdjustModal v-model:visible="adjustVisible" :user-id="u?.id ?? null" :user="u" :can-sell="!!u?.seller_profile" @done="load(); emit('changed')" />
    <ProfileModal v-model:visible="profileVisible" :user="u" @done="load(); emit('changed')" />
    <ReasonModal
      v-model:visible="pcReviewVisible"
      :title="pcApprove ? '复核通过卖家档案修改' : '驳回卖家档案修改'"
      label="复核意见"
      :required="!pcApprove"
      :tip="fourEyesText('复核人不能是发起人。', '复核通过后卖家档案按修改生效。')"
      :submit="doPcReview"
      :danger="!pcApprove"
      :ok-text="pcApprove ? '通过' : '驳回'"
    />
  </a-drawer>
</template>

<style scoped>
.ud-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.ud-id { font-size: 12px; color: var(--st-text-3); font-weight: normal; }
.ud-related { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; margin-top: 12px; }
.ud-related__label { font-size: 12px; color: var(--st-text-3); }
.ud-spin { display: block; min-height: 200px; }
.ud-actions { display: flex; gap: 8px; flex-wrap: wrap; justify-content: flex-end; }
.ud-count { margin-right: 12px; }
.ud-pc { margin-top: 12px; }
.ud-pc__line { margin-top: 4px; }
.ud-pc__btns { display: flex; gap: 8px; justify-content: flex-end; margin-top: 8px; }
.ud-wallet-title { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; justify-content: space-between; }
.ud-export { display: inline-flex; gap: 8px; align-items: center; font-weight: normal; }
.ud-mask { font-size: 12px; font-weight: normal; color: var(--st-text-3); margin-left: 8px; }
.ud-empty { color: var(--st-text-3); text-align: center; padding: 40px 0; }
.st-section-title { margin-top: 16px; }
.ud-phone { margin-left: 8px; font-size: 12px; }
.ud-phone-tip { margin: 0 0 12px; font-size: 13px; color: var(--st-text-2); line-height: 1.6; }
</style>
