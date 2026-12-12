<script setup lang="ts">
/**
 * 实名审核抽屉（720px）。企业：主体信息 + 营业执照预览 + 三个核对项（全部勾选才能「通过」）；
 * 个人转人工：姓名、证件号（脱敏）、自动核验结果。关联检查有命中不阻止通过，但审核意见里必须写处理结论。
 * 驳回、要求补充的审核意见必填；通过意见选填（空时后端记「通过」），但关联检查有命中时仍须写处理结论。实名材料原件只有运营和超管可看，查看写审计。
 * 「自动核验」一节显示核验渠道的逐项比对（不一致的标红）、企业经办人是否法定代表人本人、服务不可用的说明与抽查情况。
 */
import { computed, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { approveKyc, getKyc, rejectKyc, requestKycInfo, type AdminKycDetail } from '@/api/admin/kyc'
import StatusTag from '@/components/StatusTag.vue'
import Money from '@/components/Money.vue'
import { formatTime } from '@/utils/format'
import { kycTypeLabel, up, kycTypeNum } from '../Reviews/helpers'
import DrawerNav from '../admin2/DrawerNav.vue'
import { AUDIT_REASON_LABEL, EXPIRE_REASON_LABEL, KYC_HIT_LABEL, MANUAL_REASON_LABEL, PROVIDER_RESULT_LABEL, SIGNAL_LABEL, KYC_ACTION_LABEL } from './labels'

const props = defineProps<{ visible: boolean; id: string | null; hasPrev?: boolean; hasNext?: boolean }>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'changed'): void
  /** 通过、驳回、要求补充成功后（列表页据此打开下一条） */
  (e: 'processed'): void
  (e: 'prev'): void
  (e: 'next'): void
}>()

const d = ref<AdminKycDetail | null>(null)
const loading = ref(false)
const error = ref('')
const opinion = ref('')
const checks = ref<string[]>([])
const acting = ref('')

const isEnterprise = computed(() => d.value?.kind === 'enterprise')
const pending = computed(() => d.value?.status === 'pending')
const CHECK_ITEMS = ['名称一致', '代码一致', '在营状态已查']
// 常用驳回理由（点一下写进审核意见），企业、个人分开
const QUICK_ENTERPRISE = ['营业执照不清晰', '名称与执照不一致', '统一社会信用代码与执照不一致', '经办人授权缺失', '执照已过期或企业不在营', '证件照片被遮挡或经过修改']
const QUICK_PERSONAL = ['证件照片不清晰', '姓名与证件不一致', '证件已过期', '证件照片被遮挡或经过修改', '手持照与证件不是同一人']
// 个人实名只填了姓名和证件号、没有上传照片时，照片类理由用不上
const QUICK_PERSONAL_TEXT = ['姓名与证件号不一致', '证件号无效', '证件已过期', '同一证件已被其他账号实名']
const QUICK = computed(() => (isEnterprise.value ? QUICK_ENTERPRISE : d.value?.materials?.length ? QUICK_PERSONAL : QUICK_PERSONAL_TEXT))
const allChecked = computed(() => !isEnterprise.value || CHECK_ITEMS.every((c) => checks.value.includes(c)))
const approveBlock = computed(() => {
  if (!allChecked.value) return '企业实名三个核对项全部勾选后才能通过'
  return ''
})

watch(
  () => [props.visible, props.id] as const,
  ([v, id]) => {
    if (v && id) load(id)
  },
)

async function load(id: string) {
  loading.value = true
  error.value = ''
  opinion.value = ''
  checks.value = []
  try {
    d.value = await getKyc(id, { silent: true })
  } catch (e) {
    d.value = null
    error.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}

function addQuick(q: string) {
  if (!opinion.value.includes(q)) opinion.value = opinion.value.trim() ? `${opinion.value.trim()}；${q}` : q
}

function need(msg: string) {
  if (!opinion.value.trim()) {
    Message.warning(msg)
    return false
  }
  if (opinion.value.trim().length > 500) {
    Message.warning('审核意见最多 500 字')
    return false
  }
  return true
}

async function act(kind: 'approve' | 'reject' | 'info') {
  const cur = d.value
  if (!cur) return
  if (kind === 'approve') {
    if (approveBlock.value) return Message.warning(approveBlock.value)
    // 通过意见选填；关联检查有命中时必须写明处理结论
    if (cur.related_hits.length ? !need('关联检查有命中，请在审核意见里写明处理结论') : opinion.value.trim().length > 500) {
      if (!cur.related_hits.length) Message.warning('审核意见最多 500 字')
      return
    }
  }
  if (kind === 'reject' && !need('驳回必须填写原因')) return
  if (kind === 'info' && !need('要求补充资料必须填写补充说明')) return
  const run = async () => {
    acting.value = kind
    try {
      const body = { opinion: opinion.value.trim() }
      d.value = kind === 'approve' ? await approveKyc(cur.id, body) : kind === 'reject' ? await rejectKyc(cur.id, body) : await requestKycInfo(cur.id, body)
      Message.success(kind === 'approve' ? '已通过实名审核' : kind === 'reject' ? '已驳回，用户可重新提交' : '已要求补充资料，申请移到「待补充」')
      emit('changed')
      emit('processed')
      return true
    } catch {
      return false
    } finally {
      acting.value = ''
    }
  }
  if (kind === 'info') return run()
  Modal.confirm({
    title: kind === 'approve' ? '通过实名审核' : '驳回实名申请',
    content:
      kind === 'approve'
        ? `确认通过「${cur.real_name}」的${kycTypeLabel(cur.kind)}实名认证？挂牌上架需另行审核。`
        : '驳回后用户重新提交会生成新的申请单。确认驳回？',
    okText: kind === 'approve' ? '通过' : '驳回',
    okButtonProps: kind === 'reject' ? { status: 'danger' } : undefined,
    onBeforeOk: run,
  })
}

function isImage(t: string) {
  return t.startsWith('image/')
}
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" :footer="pending || !!hasPrev || !!hasNext" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <div class="kd-title">
        <span>实名审核　<span class="st-num">{{ d?.id ?? '' }}</span></span>
        <StatusTag v-if="d" kind="kyc" :value="up(d.status)" :kyc-type="kycTypeNum(d.kind)" />
        <a-tag v-if="d?.auto_approved" size="small" class="st-tag st-tag--gray">自动</a-tag>
      </div>
    </template>
    <a-spin :loading="loading" class="kd-spin">
      <a-alert v-if="error" type="error">{{ error }}<template #action><a-button size="mini" @click="id && load(id)">重试</a-button></template></a-alert>
      <div v-if="d" class="kd">
        <section>
          <div class="st-section-title">用户</div>
          <div class="kd-line">
            <span class="st-num">{{ d.user.id }}</span>
            <span>· {{ d.user.phone_masked }}</span>
            <span>· 注册 {{ d.user_summary.registered_days }} 天</span>
            <span>· 已有买入消费 <Money :value="d.user_summary.total_consumed_micros" /></span>
            <span>· 在售挂牌 {{ d.user_summary.listed_count }}</span>
            <span>· 卖家协议{{ d.user_summary.agreement_signed ? '已签' : '未签' }}</span>
          </div>
        </section>

        <section>
          <div class="st-section-title">主体信息</div>
          <a-descriptions :column="2" size="small" bordered :label-style="{ width: '120px', color: 'var(--st-text-3)' }">
            <template v-if="isEnterprise">
              <a-descriptions-item label="企业名称" :span="2"><b>{{ d.real_name }}</b></a-descriptions-item>
              <a-descriptions-item label="统一社会信用代码"><span class="st-num">{{ d.id_no_masked }}</span></a-descriptions-item>
              <a-descriptions-item label="法定代表人">{{ d.legal_person_name ?? '—' }}</a-descriptions-item>
              <a-descriptions-item label="经办人">{{ d.operator_name ?? '—' }}</a-descriptions-item>
              <a-descriptions-item label="经办人联系方式">{{ d.operator_phone ?? '—' }}<span v-if="d.operator_email"> · {{ d.operator_email }}</span></a-descriptions-item>
              <a-descriptions-item label="证件有效期">{{ d.valid_until ?? '长期 / 未填' }}</a-descriptions-item>
              <a-descriptions-item label="转人工原因">{{ MANUAL_REASON_LABEL[d.manual_reason ?? ''] ?? d.manual_reason ?? '—' }}</a-descriptions-item>
            </template>
            <template v-else>
              <a-descriptions-item label="姓名"><b>{{ d.real_name }}</b></a-descriptions-item>
              <a-descriptions-item label="证件号">
                <span class="st-num">{{ d.id_no_masked }}</span>
              </a-descriptions-item>
              <a-descriptions-item label="证件有效期">{{ d.valid_until ?? '—' }}</a-descriptions-item>
              <a-descriptions-item label="自动核验">{{ PROVIDER_RESULT_LABEL[d.provider_result] ?? d.provider_result }}</a-descriptions-item>
              <a-descriptions-item label="转人工原因" :span="2">{{ MANUAL_REASON_LABEL[d.manual_reason ?? ''] ?? d.manual_reason ?? '—' }}</a-descriptions-item>
            </template>
            <a-descriptions-item v-if="d.supplement_note" label="补充说明" :span="2">{{ d.supplement_note }}<span class="kd-muted">（{{ formatTime(d.supplemented_at, 'MM-DD HH:mm') }} 补交）</span></a-descriptions-item>
          </a-descriptions>

          <div class="kd-materials">
            <div v-for="m in d.materials" :key="m.key" class="kd-material">
              <a-image v-if="m.preview_url && isImage(m.content_type)" :src="m.preview_url" :width="140" :height="96" fit="contain" :alt="m.name" />
              <a v-else-if="m.preview_url" :href="m.preview_url" target="_blank" rel="noopener" class="kd-file"><icon-file-pdf /> {{ m.name }}</a>
              <div class="kd-material__name">{{ m.name }}</div>
            </div>
            <div v-if="!d.materials.length" class="kd-muted kd-small">未上传材料</div>
          </div>
          <div v-if="isEnterprise && pending" class="kd-checks">
            <span class="kd-muted kd-small">核对项：</span>
            <a-checkbox-group v-model="checks">
              <a-checkbox v-for="c in CHECK_ITEMS" :key="c" :value="c">{{ c }}</a-checkbox>
            </a-checkbox-group>
          </div>
        </section>

        <section v-if="d.verify_detail || d.audit || d.expire_reason">
          <div class="st-section-title">自动核验</div>
          <template v-if="d.verify_detail">
            <div class="kd-line kd-small">
              <span v-if="!d.verify_detail.called" class="kd-muted">未启用自动核验，需人工审核。</span>
              <span v-else-if="d.verify_detail.unavailable" class="kd-hit">核验服务不可用，转人工：{{ d.verify_detail.error || '渠道未接入或超时' }}</span>
              <span v-else>自动核验：{{ PROVIDER_RESULT_LABEL[d.verify_detail.outcome] ?? d.verify_detail.outcome }}<span v-if="d.verify_detail.note" class="kd-muted">（{{ d.verify_detail.note }}）</span></span>
              <span v-if="d.verify_detail.reason" class="kd-muted">· 转人工原因：{{ MANUAL_REASON_LABEL[d.verify_detail.reason] ?? d.verify_detail.reason }}</span>
              <span v-else-if="d.verify_detail.route === 'auto'" class="kd-ok">· 全部一致，系统自动通过</span>
            </div>
            <a-table v-if="d.verify_detail.checks.length || d.verify_detail.operator" :data="[...d.verify_detail.checks, ...(d.verify_detail.operator?.items ?? [])]" :pagination="false" size="small" class="kd-table">
              <template #columns>
                <a-table-column title="比对项" :width="200"><template #cell="{ record }"><span :class="record.match ? '' : 'kd-hit'">{{ record.label }}</span></template></a-table-column>
                <a-table-column title="提交的" data-index="submitted" ellipsis tooltip />
                <a-table-column title="登记的 / 核验到的" data-index="registered" ellipsis tooltip />
                <a-table-column title="结果" :width="80"><template #cell="{ record }"><span :class="record.match ? 'kd-ok' : 'kd-hit'">{{ record.match ? '一致' : '不一致' }}</span></template></a-table-column>
              </template>
            </a-table>
          </template>
          <div v-if="d.audit" class="kd-small kd-line">
            <span class="kd-muted">事后抽查：</span>{{ AUDIT_REASON_LABEL[d.audit.reason] ?? d.audit.reason }}，期限 {{ formatTime(d.audit.due_at, 'MM-DD HH:mm') }}，
            {{ d.audit.result === 'ok' ? '无问题' : d.audit.result === 'revoked' ? '已撤销实名' : d.audit.result === 'nothing_to_revoke' ? '有问题（已失效，无可撤销）' : d.audit.result === 'cancelled' ? '抽查已取消（未检查）' : '待抽查' }}
          </div>
          <div v-if="d.expire_reason" class="kd-small kd-muted">失效原因：{{ EXPIRE_REASON_LABEL[d.expire_reason] ?? d.expire_reason }}</div>
        </section>

        <section>
          <div class="st-section-title">关联检查（系统自动）</div>
          <div class="kd-muted kd-small">比对实名主体、法定代表人、证件号与收付款账户；有命中时须在审核意见中写明处理结论。</div>
          <a-table v-if="d.related_hits.length" :data="d.related_hits" :pagination="false" size="small" class="kd-table">
            <template #columns>
              <a-table-column title="比对项" :width="110"><template #cell="{ record }"><span class="kd-hit">{{ KYC_HIT_LABEL[record.kind] ?? record.kind }}</span></template></a-table-column>
              <a-table-column title="对方账号" :width="170"><template #cell="{ record }"><span class="st-num">{{ record.user_id }}</span></template></a-table-column>
              <a-table-column title="对方实名" :width="90"><template #cell="{ record }">{{ kycTypeLabel(record.user_kyc_type) }}</template></a-table-column>
              <a-table-column title="对方在售挂牌" :width="100"><template #cell="{ record }">{{ record.has_listed ? '有' : '无' }}</template></a-table-column>
              <a-table-column title="说明" data-index="detail" ellipsis tooltip />
            </template>
          </a-table>
          <div v-else class="kd-ok">无命中</div>
          <div v-if="d.reference_signals.length" class="kd-signals">
            <span class="kd-muted kd-small">留存信号（仅供参考）：</span>
            <span v-for="s in d.reference_signals" :key="s.kind" class="kd-small">{{ SIGNAL_LABEL[s.kind] ?? s.kind }}与 {{ s.other_users }} 个其他账号共用</span>
          </div>
        </section>

        <section>
          <div class="st-section-title">审核记录</div>
          <a-timeline>
            <a-timeline-item v-for="(t, i) in d.timeline" :key="i" :label="formatTime(t.at, 'MM-DD HH:mm')">
              {{ KYC_ACTION_LABEL[t.action] ?? t.action }}
              <span class="kd-muted">（{{ t.actor_type === 'user' ? '用户' : t.actor_type === 'staff' ? '审核员' : '系统' }}）</span>
              → <StatusTag kind="kyc" :value="up(t.to_status)" :kyc-type="kycTypeNum(d.kind)" />
              <div v-if="t.opinion" class="kd-muted kd-small">意见：{{ t.opinion }}</div>
            </a-timeline-item>
          </a-timeline>
          <div v-if="d.history.length" class="kd-small kd-muted">
            该用户的其他实名记录：
            <span v-for="h in d.history" :key="h.id" class="kd-hist">{{ kycTypeLabel(h.kind) }} · <StatusTag kind="kyc" :value="up(h.status)" /> · {{ formatTime(h.submitted_at, 'YYYY-MM-DD') }}</span>
          </div>
        </section>
      </div>
    </a-spin>

    <template #footer>
      <DrawerNav :visible="visible" :has-prev="hasPrev" :has-next="hasNext" :show-auto="pending" class="kd-nav" @prev="emit('prev')" @next="emit('next')" />
      <div v-if="pending" class="kd-foot">
        <a-textarea v-model="opinion" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 4 }"
          :placeholder="d?.related_hits.length ? '审核意见（必填；关联检查有命中，请写明处理结论）' : '审核意见（通过时选填，不填记为「通过」；驳回和要求补充时必填，会发给用户）'" />
        <div class="kd-foot__row">
          <span class="kd-quick">
            <span class="kd-muted kd-small">快捷项：</span>
            <a-tag v-for="q in QUICK" :key="q" checkable size="small" @check="addQuick(q)">{{ q }}</a-tag>
          </span>
          <span class="kd-ops">
            <a-button :loading="acting === 'info'" @click="act('info')">要求补充资料</a-button>
            <a-button status="danger" :loading="acting === 'reject'" @click="act('reject')">驳回</a-button>
            <a-tooltip :content="approveBlock" :disabled="!approveBlock">
              <a-button type="primary" :disabled="!!approveBlock" :loading="acting === 'approve'" @click="act('approve')">通过</a-button>
            </a-tooltip>
          </span>
        </div>
      </div>
    </template>
  </a-drawer>
</template>

<style scoped>
.kd-nav { margin-bottom: 8px; }
.kd-title { display: flex; align-items: center; gap: 10px; }
.kd-spin { display: block; min-height: 200px; }
.kd { display: flex; flex-direction: column; gap: 20px; }
.kd-line { display: flex; flex-wrap: wrap; gap: 6px; font-size: 13px; align-items: center; }
.kd-muted { color: var(--st-text-3); }
.kd-small { font-size: 12px; }
.kd-ok { color: var(--st-success); font-size: 13px; margin-top: 6px; }
.kd-hit { color: var(--st-danger); font-weight: 600; }
.kd-table { margin-top: 8px; }
.kd-materials { display: flex; gap: 12px; flex-wrap: wrap; margin-top: 12px; }
.kd-material { display: flex; flex-direction: column; gap: 4px; align-items: center; border: 1px solid var(--st-table-line); border-radius: 4px; padding: 6px; }
.kd-material__name { font-size: 12px; color: var(--st-text-3); max-width: 140px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.kd-file { display: flex; align-items: center; justify-content: center; width: 140px; height: 96px; gap: 4px; color: var(--st-primary-active); }
.kd-checks { margin-top: 12px; display: flex; align-items: center; gap: 8px; }
.kd-signals { margin-top: 8px; display: flex; flex-wrap: wrap; gap: 12px; }
.kd-hist { margin-right: 12px; }
.kd-foot { display: flex; flex-direction: column; gap: 8px; text-align: left; }
.kd-foot__row { display: flex; justify-content: space-between; gap: 12px; align-items: center; }
.kd-quick { display: inline-flex; gap: 4px; flex-wrap: wrap; align-items: center; }
.kd-ops { display: inline-flex; gap: 8px; flex-shrink: 0; }
</style>
