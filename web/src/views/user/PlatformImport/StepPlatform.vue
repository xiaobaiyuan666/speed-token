<script setup lang="ts">
/**
 * 导入上游平台 · 第一步：平台信息（POST /console/sell/platforms）。
 * 出站代理明文只留在页面内存里：这一步只告诉后端「要配代理」，代理本身在第二步建分组时随请求提交，按每个分组资产各封一份。
 * 配了代理时平台识别与「读取分组」不可用，需要手动选平台类型、第二步只能粘贴 Key。
 * 加价比例必须由卖家自己填写，平台不预设数值；不勾选成本同步授权时成本同步只能「关闭」。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { createPlatform, type CreatePlatformResp, type PlatformType, type SyncMode } from '@/api/console/sell-platforms'
import { isApiError } from '@/api/errors'
import { checkProxyForm, emptyProxyForm, type ProxyForm } from '@/utils/proxy'
import ProxyFields from '../AssetDetail/ProxyFields.vue'
import { errText } from '../AssetDetail/sell-utils'
import { checkFx, checkMarkup } from './import-utils'
import { SYNC_MODE_HELP } from '../PlatformDetail/platform-utils'

const props = defineProps<{ disabled?: boolean }>()
const emit = defineEmits<{ created: [resp: CreatePlatformResp, proxy: ProxyForm | null] }>()
const router = useRouter()

const form = reactive({
  name: '',
  base_url: '',
  platform_type: 'auto' as PlatformType | 'auto',
  recharge_fx: '1',
  markup_percent: '',
  // 授权读取上游账号数据由卖家自己勾选，默认不勾（同协议勾选不预选）；勾上后成本同步默认「自动跟随」
  sync_consent: false,
  sync_mode: 'off' as SyncMode,
})
const proxy = ref<ProxyForm>(emptyProxyForm())
const useProxy = computed(() => proxy.value.scheme !== 'none')
const saving = ref(false)
const submitErr = ref('')
const conflict = ref(false)
const tried = ref(false)

// 配了代理：不能自动识别，默认「通用 OpenAI 兼容」
watch(useProxy, (on) => {
  if (on && form.platform_type === 'auto') form.platform_type = 'generic'
})
// 取消授权：成本同步只能关闭；重新勾选回到默认「自动跟随」
watch(
  () => form.sync_consent,
  (on) => {
    form.sync_mode = on ? 'auto' : 'off'
  },
)

const errs = computed(() => ({
  name: !form.name.trim() ? '请填写平台名称' : [...form.name.trim()].length > 24 ? '平台名称不超过 24 个字' : '',
  base_url: !form.base_url.trim() ? '请填写接口地址' : !/^https:\/\/[^\s/]+/i.test(form.base_url.trim()) ? '只支持 https 地址' : '',
  fx: checkFx(form.recharge_fx),
  markup: checkMarkup(form.markup_percent),
  proxy: checkProxyForm(proxy.value),
}))
const firstErr = computed(() => Object.values(errs.value).find(Boolean) ?? '')
const show = (k: keyof typeof errs.value) => (tried.value && errs.value[k] ? errs.value[k] : '')

async function submit() {
  tried.value = true
  submitErr.value = ''
  conflict.value = false
  if (firstErr.value) return
  saving.value = true
  try {
    const r = await createPlatform(
      {
        name: form.name.trim(),
        base_url: form.base_url.trim(),
        use_proxy: useProxy.value,
        platform_type: form.platform_type === 'auto' ? null : form.platform_type,
        recharge_fx: form.recharge_fx.trim(),
        markup_percent: form.markup_percent.trim(),
        sync_consent: form.sync_consent,
        sync_mode: form.sync_consent ? form.sync_mode : 'off',
      },
      { silent: true },
    )
    emit('created', r, useProxy.value ? { ...proxy.value } : null)
  } catch (e) {
    submitErr.value = errText(e)
    conflict.value = isApiError(e) && e.status === 409
  } finally {
    saving.value = false
  }
}
defineExpose({ submit, saving })
</script>

<template>
  <div class="sp">
    <a-form :model="form" layout="horizontal" :label-col-props="{ span: 5 }" :wrapper-col-props="{ span: 19 }" :disabled="props.disabled || saving">
      <a-form-item label="接口地址" required :validate-status="show('base_url') ? 'error' : undefined" :help="show('base_url') || undefined">
        <a-input v-model="form.base_url" placeholder="https://api.example.com" allow-clear />
        <template #extra>上游平台对外提供的接口地址，只支持 https。平台下全部分组共用这个地址。</template>
      </a-form-item>
      <a-form-item label="平台名称" required :validate-status="show('name') ? 'error' : undefined" :help="show('name') || undefined">
        <a-input v-model="form.name" placeholder="例如 DemoCloud" :max-length="24" allow-clear />
        <template #extra>只给你自己看，用来区分不同的上游平台。</template>
      </a-form-item>
      <ProxyFields v-model="proxy" label="出站代理">
        <template #extra>可选。配了出站代理时，平台类型需要手动选择，第二步只能粘贴分组 Key。</template>
      </ProxyFields>
      <a-form-item label="平台类型">
        <a-radio-group v-model="form.platform_type" type="button" size="small">
          <a-radio value="auto" :disabled="useProxy">自动识别</a-radio>
          <a-radio value="sub2api">Sub2API</a-radio>
          <a-radio value="newapi">new-api</a-radio>
          <a-radio value="generic">通用 OpenAI 兼容</a-radio>
        </a-radio-group>
        <template #extra>Sub2API 平台的部分站点支持用访问令牌读取分组；不支持时逐个粘贴分组 Key。</template>
      </a-form-item>
      <a-form-item label="充值汇率" required :validate-status="show('fx') ? 'error' : undefined" :help="show('fx') || undefined">
        <a-input v-model="form.recharge_fx" class="sp__num" placeholder="1"><template #suffix>元 / 美元</template></a-input>
        <template #extra>在上游充 1 美元余额需支付的人民币金额，用来把上游的美元计费换算成人民币成本；最多 6 位小数。</template>
      </a-form-item>
      <a-form-item label="加价比例" required :validate-status="show('markup') ? 'error' : undefined" :help="show('markup') || undefined">
        <a-input v-model="form.markup_percent" class="sp__num" placeholder="由你填写"><template #suffix>%</template></a-input>
        <template #extra>建议售价 = 成本 ×（1 + 加价比例）÷（1 − 服务费率）。加价比例由你决定，平台不预设数值；售价仍可逐项修改。</template>
      </a-form-item>
      <a-form-item label="成本同步授权">
        <a-checkbox v-model="form.sync_consent">授权平台用分组 Key 读取上游的倍率、用量与余额</a-checkbox>
        <template #extra>只读取数字（倍率、余额、额度、今日费用），不读取、不保存上游的文字内容和登录凭证。不授权时成本同步为「关闭」，也不读取余额。</template>
      </a-form-item>
      <a-form-item label="成本同步">
        <a-radio-group v-model="form.sync_mode" :disabled="!form.sync_consent">
          <a-radio value="auto">自动跟随</a-radio>
          <a-radio value="notify">仅提醒</a-radio>
          <a-radio value="off">关闭</a-radio>
        </a-radio-group>
        <template #extra>{{ SYNC_MODE_HELP[form.sync_mode] }}</template>
      </a-form-item>
    </a-form>
    <a-alert v-if="submitErr" type="error" class="sp__err">
      {{ submitErr }}
      <a-link v-if="conflict" @click="router.push('/sell/platforms')">查看上游平台</a-link>
    </a-alert>
    <div v-else-if="tried && firstErr" class="sp__hint">{{ firstErr }}</div>
  </div>
</template>

<style scoped>
.sp { max-width: 760px; margin: 0 auto; }
.sp__num { width: 220px; }
.sp__err { margin-top: 8px; }
.sp__hint { color: var(--st-danger); font-size: 12px; text-align: center; }
</style>
