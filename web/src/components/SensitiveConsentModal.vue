<script setup lang="ts">
/**
 * 敏感信息处理需要单独征得同意。
 * 实名页、收款账户页在提交前打开：逐项列出处理者、字段、目的、委托处理的服务商类别、保存期限、不同意的后果。
 * 点「同意」先调 POST /api/console/account/sensitive-consents 记下同意（场景、文本版本、时间、IP），记成功才发 agreed，
 * 由页面接着提交；记不下来不放行。点「不同意」只关闭弹窗，页面其他功能照常。
 * 服务端提交接口强制校验这条记录（当前版本、30 分钟内、未撤回；server/internal/platform/signing/consent.go），
 * 没有就返回 403 sensitive_consent_required，页面据此重新打开本弹窗。
 */
import { computed, ref } from 'vue'
import { createSensitiveConsent } from '@/api/console/account'
import { useOperator } from '@/composables/operator'
import { SENSITIVE_CONSENT, type ConsentScene } from '@/utils/legal'
import { errMsg } from '@/views/public/Login/helpers'

const props = defineProps<{ scene: ConsentScene }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ agreed: [] }>()

const { operator } = useOperator()
const content = computed(() => SENSITIVE_CONSENT[props.scene])
const rows = computed(() => content.value.rows.map((r) => ({ ...r, value: r.value.replace('{operator}', operator.value.name) })))
const saving = ref(false)
const error = ref('')

async function agree() {
  saving.value = true
  error.value = ''
  try {
    await createSensitiveConsent({ scene: props.scene, version: content.value.version }, { silent: true })
    visible.value = false
    emit('agreed')
  } catch (e) {
    error.value = errMsg(e, '同意记录保存失败，请稍后再试')
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-modal v-model:visible="visible" :title="content.title" :width="560" :mask-closable="false" unmount-on-close>
    <a-alert v-if="error" type="error" style="margin-bottom: 12px">{{ error }}</a-alert>
    <p class="sc__lead">以下信息属于敏感个人信息，需要你单独同意后才会处理：</p>
    <a-descriptions :column="1" size="small" bordered :data="rows" />
    <p class="sc__refuse">不同意的后果：{{ content.refuse }}</p>
    <p class="sc__ver">同意文本版本 {{ content.version }}；同意记录（时间、IP）会保存。你可以联系平台撤回同意，撤回不影响撤回前的处理。</p>
    <template #footer>
      <a-button @click="visible = false">不同意</a-button>
      <a-button type="primary" :loading="saving" @click="agree">同意并继续</a-button>
    </template>
  </a-modal>
</template>

<style scoped>
.sc__lead { margin: 0 0 8px; font-size: 13px; }
.sc__refuse { margin: 12px 0 4px; font-size: 13px; font-weight: 600; }
.sc__ver { margin: 0; font-size: 12px; color: var(--st-text-3); }
</style>
