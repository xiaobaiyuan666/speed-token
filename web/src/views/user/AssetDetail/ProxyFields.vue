<script setup lang="ts">
/**
 * 出站代理表单项（第 1 步「出站代理（可选）」与「修改配置 → 出站代理」共用）。
 * 只渲染 a-form-item，放在调用方的 a-form 里（禁用、布局跟随外层表单；表单不能嵌套）。
 * 类型、主机、端口、账号、密码；凭证只在内存里，不进本地草稿、不回显。
 */
import { computed, watch } from 'vue'
import { checkProxyForm, PROXY_DEFAULT_PORT, type ProxyForm } from '@/utils/proxy'

withDefaults(defineProps<{ label?: string; noneLabel?: string }>(), { label: '出站代理', noneLabel: '不使用' })
const form = defineModel<ProxyForm>({ required: true })

// 主机还没填时不标红（点检测 / 保存时再提示），避免一选类型就满屏报错
const err = computed(() => (form.value.host.trim() ? checkProxyForm(form.value) : ''))
const on = computed(() => form.value.scheme !== 'none')
const credErr = computed(() => /用户名|密码/.test(err.value))

// 选了类型、端口还空着：按类型填常见端口
watch(
  () => form.value.scheme,
  (s) => {
    if (s !== 'none' && !form.value.port) form.value.port = PROXY_DEFAULT_PORT[s]
  },
)
</script>

<template>
  <a-form-item :label="label">
    <a-radio-group v-model="form.scheme" type="button" size="small" class="pf__types">
      <a-radio value="none">{{ noneLabel }}</a-radio>
      <a-radio value="http">HTTP</a-radio>
      <a-radio value="https">HTTPS</a-radio>
      <a-radio value="socks5">SOCKS5</a-radio>
    </a-radio-group>
    <template #extra><slot name="extra" /></template>
  </a-form-item>
  <template v-if="on">
    <a-form-item label="代理地址" required :validate-status="err && !credErr ? 'error' : undefined" :help="err && !credErr ? err : undefined">
      <div class="pf__row">
        <a-input v-model="form.host" placeholder="代理主机（域名或 IP）" allow-clear class="pf__host" />
        <span class="pf__colon">:</span>
        <a-input-number v-model="form.port" placeholder="端口" :min="1" :max="65535" :precision="0" hide-button class="pf__port" />
      </div>
      <template v-if="!err || credErr" #extra>代理必须是公网地址，端口只允许 80、443 或 1024～65535；解析到内网或保留地址的会被拒绝。</template>
    </a-form-item>
    <a-form-item label="代理账号" :validate-status="credErr ? 'error' : undefined" :help="credErr ? err : undefined">
      <div class="pf__row">
        <a-input v-model="form.username" placeholder="用户名（没有可留空）" allow-clear autocomplete="off" class="pf__cred" />
        <a-input-password v-model="form.password" placeholder="密码" allow-clear autocomplete="new-password" class="pf__cred" />
      </div>
      <template v-if="!credErr" #extra>账号密码加密存储，保存后不再显示，更换代理时需重新填写。</template>
    </a-form-item>
  </template>
</template>

<style scoped>
.pf__types { flex-wrap: wrap; }
.pf__row { display: flex; align-items: center; gap: 8px; width: 100%; flex-wrap: wrap; }
.pf__host { flex: 1 1 220px; min-width: 0; }
.pf__colon { color: var(--st-text-3); }
.pf__port { width: 110px; }
.pf__cred { flex: 1 1 160px; min-width: 0; }
</style>
