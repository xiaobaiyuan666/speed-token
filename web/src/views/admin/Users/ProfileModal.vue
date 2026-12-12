<script setup lang="ts">
/**
 * 卖家档案修改：观察期天数、在售挂牌数上限、「是否免审」。
 * 超管发起或单管理员模式下提交即生效；多名员工时运营发起的待超管复核。
 * 「是否免审」只有「跟随全局 / 禁止」两档（seller_profiles.auto_approve 为 NULL / false），不提供放宽选项。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { patchSellerProfile, type AdminUserDetail, type SellerProfilePatch } from '@/api/admin/users'
import { useAdminSessionStore } from '@/stores/admin-session'
import { fourEyesText, toastErr } from '../admin2/helpers'

const props = defineProps<{ visible: boolean; user: AdminUserDetail | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [] }>()

const form = reactive<{ hold_days: number | undefined; listing_limit: number | undefined; auto: 'follow' | 'forbid'; reason: string }>({
  hold_days: undefined,
  listing_limit: undefined,
  auto: 'follow',
  reason: '',
})
const errors = reactive<Record<string, string>>({})
const loading = ref(false)
const session = useAdminSessionStore()
/** 提交即生效：超管发起或单管理员模式 */
const oneStep = computed(() => session.role === 'super' || session.singleAdmin)

watch(
  () => props.visible,
  (v) => {
    const sp = props.user?.seller_profile
    if (!v || !sp) return
    Object.assign(form, { hold_days: sp.hold_days, listing_limit: sp.listing_limit, auto: sp.auto_approve === false ? 'forbid' : 'follow', reason: '' })
    Object.keys(errors).forEach((k) => delete errors[k])
  },
)

async function onOk() {
  const u = props.user
  const sp = u?.seller_profile
  if (!u || !sp) return false
  Object.keys(errors).forEach((k) => delete errors[k])
  if (form.hold_days === undefined || form.hold_days < 8) errors.hold_days = '观察期至少 8 天'
  if (form.listing_limit === undefined || form.listing_limit < 0) errors.listing_limit = '请填写在售挂牌数上限'
  if (!form.reason.trim()) errors.reason = '请填写原因'
  if (Object.keys(errors).length) return false
  const body: SellerProfilePatch = { reason: form.reason.trim() }
  if (form.hold_days !== sp.hold_days) body.hold_days = form.hold_days
  if (form.listing_limit !== sp.listing_limit) body.listing_limit = form.listing_limit
  const auto = form.auto === 'forbid' ? false : null
  if (auto !== (sp.auto_approve === false ? false : null)) body.auto_approve = auto
  if (body.hold_days === undefined && body.listing_limit === undefined && !('auto_approve' in body)) {
    Message.warning('未做任何修改')
    return false
  }
  loading.value = true
  try {
    const c = await patchSellerProfile(u.id, body, { silent: true })
    emit('done')
    Message.success(c.status === 'approved' ? '卖家档案已修改' : fourEyesText('已提交，等待超管复核后生效', '已提交'))
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false" :visible="visible" title="修改卖家档案" :width="520" :ok-text="oneStep ? '确认修改' : fourEyesText('提交复核', '提交')" :ok-loading="loading" :on-before-ok="onOk" unmount-on-close @cancel="emit('update:visible', false)"
    @update:visible="(v: boolean) => emit('update:visible', v)">
    <a-form layout="vertical" :model="form">
      <a-form-item label="观察期天数" required :validate-status="errors.hold_days ? 'error' : undefined" :help="errors.hold_days || '下限 8 天，上限见系统设置「业务规则」'">
        <a-input-number v-model="form.hold_days" :min="8" :precision="0" style="width: 160px" />
      </a-form-item>
      <a-form-item label="在售挂牌数上限" required :validate-status="errors.listing_limit ? 'error' : undefined" :help="errors.listing_limit || undefined">
        <a-input-number v-model="form.listing_limit" :min="0" :max="10000" :precision="0" style="width: 160px" />
      </a-form-item>
      <a-form-item label="上架审核方式">
        <a-radio-group v-model="form.auto">
          <a-radio value="follow">按平台规则</a-radio>
          <a-radio value="forbid">逐条人工审核</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item label="原因" required :validate-status="errors.reason ? 'error' : undefined" :help="errors.reason || undefined">
        <a-textarea v-model="form.reason" :max-length="500" :auto-size="{ minRows: 2 }" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>
