<script setup lang="ts">
/**
 * 后台「修改密码」（POST /api/admin/auth/password）。
 * 要当前密码；新密码至少 10 位、同时有字母和数字、不能与当前相同（与后端 checkPasswordPolicy 一致，前端先挡一遍）。
 * 改好后其他设备上的登录全部下线，本页保持登录（会话换新）；后端写审计。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { changeStaffPassword } from '@/api/admin/auth'
import { useAdminSessionStore } from '@/stores/admin-session'

const visible = defineModel<boolean>('visible', { required: true })
/** 初始密码登录时强制改密，不能关掉弹窗（改好后 must_change_password 清除，弹窗随之可关） */
const props = defineProps<{ forced?: boolean }>()
const admin = useAdminSessionStore()

const MIN_LEN = 10
const form = reactive({ current: '', next: '', confirm: '' })
const error = ref('')
const saving = ref(false)

watch(visible, (v) => {
  if (v) {
    Object.assign(form, { current: '', next: '', confirm: '' })
    error.value = ''
  }
})

/** 新密码强度：逐条列出，没满足的标灰 */
const rules = computed(() => [
  { ok: form.next.length >= MIN_LEN, text: `至少 ${MIN_LEN} 位` },
  { ok: /\p{L}/u.test(form.next) && /\d/.test(form.next), text: '同时包含字母和数字' },
  { ok: !!form.next && form.next !== form.current, text: '不能与当前密码相同' },
])
const canSubmit = computed(() => !!form.current && rules.value.every((r) => r.ok) && form.next === form.confirm && form.next.length <= 128)

async function submit(): Promise<boolean> {
  error.value = ''
  if (!form.current) {
    error.value = '请填写当前密码'
    return false
  }
  if (!rules.value.every((r) => r.ok)) {
    error.value = '新密码不符合要求'
    return false
  }
  if (form.next !== form.confirm) {
    error.value = '两次输入的新密码不一致'
    return false
  }
  saving.value = true
  try {
    const s = await changeStaffPassword({ current_password: form.current, new_password: form.next }, { silent: true })
    if (s) admin.setStaff(s)
    Message.success('密码已修改，其他设备上的登录已全部退出')
    return true
  } catch (e) {
    error.value = (e as Error).message || '修改失败，请稍后再试'
    return false
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-modal
    v-model:visible="visible"
    :title="props.forced ? '请先修改初始密码' : '修改密码'"
    :ok-loading="saving"
    :ok-button-props="{ disabled: !canSubmit }"
    ok-text="确认修改"
    :on-before-ok="submit"
    :closable="!props.forced"
    :mask-closable="!props.forced"
    :esc-to-close="!props.forced"
    :hide-cancel="props.forced"
    unmount-on-close
  >
    <a-alert v-if="props.forced" type="warning" style="margin-bottom: 12px">当前密码是系统签发的初始密码，修改后才能使用管理端。</a-alert>
    <a-form :model="form" layout="vertical">
      <a-form-item label="当前密码" required>
        <a-input-password v-model="form.current" :max-length="128" autocomplete="current-password" placeholder="当前登录用的密码" />
      </a-form-item>
      <a-form-item label="新密码" required>
        <a-input-password v-model="form.next" :max-length="128" autocomplete="new-password" placeholder="新密码" />
        <template #extra>
          <span v-for="r in rules" :key="r.text" class="cp-rule" :class="{ 'is-ok': r.ok }">{{ r.ok ? '✓' : '·' }} {{ r.text }}</span>
        </template>
      </a-form-item>
      <a-form-item label="再次输入新密码" required>
        <a-input-password v-model="form.confirm" :max-length="128" autocomplete="new-password" placeholder="再输一遍" />
      </a-form-item>
    </a-form>
    <div class="cp-tip">修改后，你在其他设备上的登录会全部退出，需要用新密码重新登录；本页保持登录。</div>
    <a-alert v-if="error" type="error" class="cp-err">{{ error }}</a-alert>
  </a-modal>
</template>

<style scoped>
.cp-rule { margin-right: 12px; color: var(--st-text-4); }
.cp-rule.is-ok { color: var(--st-success, #00b42a); }
.cp-tip { font-size: 12px; color: var(--st-text-3); }
.cp-err { margin-top: 8px; }
</style>
