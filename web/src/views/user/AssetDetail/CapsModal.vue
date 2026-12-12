<script setup lang="ts">
/**
 * 挂牌能力声明我的挂牌、资产详情的「能力声明」弹窗。
 * 声明不触发验真、不改在售状态，下一次验真或定期复测时核实；声明了却核实不支持的，验真「功能声明」组不通过。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { putListingCapabilities, type SellerListing } from '@/api/console/sell-listings'
import type { CapsView } from '@/utils/caps'
import { CAP_KEYS, CAP_LABELS, CAPS_HELP, capStateText, capsToForm, checkCapsForm, emptyCapsForm, formToDecl, sameDecl, type CapsForm } from '@/utils/caps'
import { isEmbedLike } from '@/utils/model-kind'
import { formatTime } from '@/utils/format'
import CapsFields from '@/components/CapsFields.vue'
import CapBadges from '@/components/CapBadges.vue'
import { errText } from './sell-utils'

const props = defineProps<{ listing: SellerListing | null }>()
const visible = defineModel<boolean>('visible', { required: true })
const emit = defineEmits<{ saved: [id: string, caps: CapsView] }>()

const form = ref<CapsForm>(emptyCapsForm())
const saving = ref(false)
const embed = computed(() => isEmbedLike(props.listing?.model_kind))
const error = computed(() => checkCapsForm(form.value, { embed: embed.value }))
const unchanged = computed(() => sameDecl(formToDecl(form.value), props.listing?.capabilities?.declared))
const unsupportedDeclared = computed(() => {
  const c = props.listing?.capabilities
  if (!c) return []
  return CAP_KEYS.filter((k) => c[k] === 'unsupported' && form.value[k]).map((k) => CAP_LABELS[k])
})

watch(visible, (v) => {
  if (v) form.value = capsToForm(props.listing?.capabilities)
})

async function save(): Promise<boolean> {
  if (!props.listing || error.value) return false
  saving.value = true
  try {
    const r = await putListingCapabilities(props.listing.id, formToDecl(form.value), { silent: true })
    Message.success('能力声明已保存，将在下一次验真或定期复测时核实')
    emit('saved', props.listing.id, r.capabilities)
    return true
  } catch (e) {
    Message.error(errText(e))
    return false
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-modal
    v-model:visible="visible"
    title="能力声明"
    width="600px"
    unmount-on-close
    :ok-loading="saving"
    :ok-button-props="{ disabled: !!error || unchanged }"
    ok-text="保存"
    :on-before-ok="save"
  >
    <p class="capm__muted">{{ CAPS_HELP }}</p>
    <div v-if="listing?.capabilities" class="capm__now">
      <span>当前：</span>
      <span v-for="k in CAP_KEYS" :key="k" class="capm__now-item">{{ CAP_LABELS[k] }} {{ capStateText(listing.capabilities[k]) }}</span>
      <span v-if="listing.capabilities.verified_at" class="capm__muted">（最近核实 {{ formatTime(listing.capabilities.verified_at, 'MM-DD HH:mm') }}）</span>
    </div>
    <CapBadges v-if="listing?.capabilities" :view="listing.capabilities" with-unsupported />
    <div class="capm__form">
      <CapsFields v-model="form" :embed="embed" />
    </div>
    <a-alert v-if="unsupportedDeclared.length" type="warning" :show-icon="true">
      {{ unsupportedDeclared.join('、') }} 最近一次核实为不支持，请取消勾选或修复后申请重新验真，否则下次验真「功能声明」项将不通过。
    </a-alert>
  </a-modal>
</template>

<style scoped>
.capm__muted { color: var(--st-text-3); font-size: 12px; margin: 0 0 10px; line-height: 1.6; }
.capm__now { font-size: 12px; color: var(--st-text-2); display: flex; flex-wrap: wrap; gap: 4px 12px; margin-bottom: 6px; }
.capm__form { margin: 12px 0; }
</style>
