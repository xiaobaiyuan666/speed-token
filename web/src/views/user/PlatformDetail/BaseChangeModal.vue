<script setup lang="ts">
/**
 * 上游平台详情 · 修改地址或代理（PUT /console/sell/platforms/{id}/base）：改平台接口地址和 / 或出站代理，
 * 平台下全部分组一起改、一起重新验真（与资产「换地址视同换接口」同一口径）。代理明文当场提交，按每个分组资产各封一份，不回显。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { changePlatformBase, type PlatformDTO, type PlatformOpResp } from '@/api/console/sell-platforms'
import { checkProxyForm, emptyProxyForm, proxyText, toProxyInput, type ProxyForm } from '@/utils/proxy'
import ProxyFields from '../AssetDetail/ProxyFields.vue'
import { errText } from '../AssetDetail/sell-utils'

const props = defineProps<{ platform: PlatformDTO }>()
const visible = defineModel<boolean>('visible', { required: true })
const emit = defineEmits<{ done: [resp: PlatformOpResp] }>()

const form = reactive({ base_url: '', proxyMode: 'keep' as 'keep' | 'set' | 'clear' })
const proxy = ref<ProxyForm>(emptyProxyForm())
const saving = ref(false)
watch(visible, (v) => {
  if (!v) return
  form.base_url = ''
  form.proxyMode = 'keep'
  proxy.value = emptyProxyForm()
})

const urlErr = computed(() => (form.base_url.trim() && !/^https:\/\/[^\s/]+/i.test(form.base_url.trim()) ? '只支持 https 地址' : ''))
const proxyErr = computed(() => (form.proxyMode === 'set' ? (proxy.value.scheme === 'none' ? '请选择代理类型' : checkProxyForm(proxy.value)) : ''))
const changed = computed(() => !!form.base_url.trim() || form.proxyMode !== 'keep')

async function submit() {
  const err = urlErr.value || proxyErr.value || (!changed.value ? '没有修改' : '')
  if (err) {
    Message.warning(err)
    return false
  }
  saving.value = true
  try {
    const r = await changePlatformBase(
      props.platform.id,
      {
        ...(form.base_url.trim() ? { base_url: form.base_url.trim() } : {}),
        ...(form.proxyMode === 'set' ? { proxy: toProxyInput(proxy.value) } : form.proxyMode === 'clear' ? { proxy: null } : {}),
      },
      { silent: true },
    )
    const bad = r.groups.filter((g) => !g.ok)
    if (bad.length) Message.warning(`${r.groups.length - bad.length} 个分组已提交重新验真，${bad.length} 个分组未提交`)
    else Message.success(`已提交，${r.groups.length} 个分组重新验真`)
    emit('done', r)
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
  <a-modal v-model:visible="visible" title="修改地址或代理" width="640px" ok-text="保存并重新验真" :ok-loading="saving" :on-before-ok="submit" unmount-on-close>
    <a-form :model="form" layout="horizontal" :label-col-props="{ span: 5 }" :wrapper-col-props="{ span: 19 }">
      <a-form-item label="接口地址" :validate-status="urlErr ? 'error' : undefined" :help="urlErr || undefined">
        <a-input v-model="form.base_url" :placeholder="`当前：${platform.base_host}（不改则留空）`" allow-clear />
      </a-form-item>
      <a-form-item label="出站代理">
        <a-radio-group v-model="form.proxyMode">
          <a-radio value="keep">保持不变</a-radio>
          <a-radio value="set">{{ platform.proxy ? '更换代理' : '配置代理' }}</a-radio>
          <a-radio v-if="platform.proxy" value="clear">去掉代理</a-radio>
        </a-radio-group>
        <template #extra>当前：{{ proxyText(platform.proxy) }}</template>
      </a-form-item>
      <ProxyFields v-if="form.proxyMode === 'set'" v-model="proxy" label="新代理" none-label="未选择" />
    </a-form>
    <p class="bm__tip">保存后平台下全部分组按新的地址或代理重新验真，规则与单个资产「修改接口地址」「更换出站代理」相同，各分组的验真进度在资产详情查看。配了出站代理后，「读取分组」不再可用。</p>
  </a-modal>
</template>

<style scoped>
.bm__tip { font-size: 12px; color: var(--st-text-3); margin: 8px 0 0; line-height: 1.6; }
</style>
