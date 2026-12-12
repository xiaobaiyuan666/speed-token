<script setup lang="ts">
/**
 * 上线准备（/admin/setup；仅超管）。12 项：每项状态（已完成 / 未完成 / 可选）+ 不做会怎样 +「去填写」直达表单。
 * 判定由后端 GET /api/admin/setup-status 统一给出，经 stores/admin-setup 读取（进入本页时强制刷新）；接口不可用时 store 回落到
 * utils/setup-check.ts 的前端判定。
 * 全部完成后侧栏不再显示本页，地址仍可打开。
 */
import { computed, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import { useAdminSetupStore } from '@/stores/admin-setup'
import { SETUP_STATUS_TEXT, type SetupStatus } from '@/utils/setup-check'

const router = useRouter()
const store = useAdminSetupStore()
onMounted(() => void store.load(true))
const p = computed(() => store.progress)
const percent = computed(() => (p.value.total ? p.value.ready / p.value.total : 0))
const TAG: Record<SetupStatus, string> = { done: 'st-tag st-tag--green', todo: 'st-tag st-tag--red', optional: 'st-tag st-tag--gray' }
</script>

<template>
  <div class="st-page">
    <PageHeader title="上线准备" description="对外开放前需要完成的配置。标为「可选」的项可在上线后再开通；全部必做项完成后，本页不再显示在菜单中。">
      <template #extra>
        <a-button :loading="store.loading" @click="store.load(true)"><template #icon><icon-refresh /></template>重新检查</a-button>
      </template>
    </PageHeader>
    <div class="st-card su">
      <div class="su__head">
        <span class="su__count">{{ p.ready }} / {{ p.total }}</span>
        <span class="su__muted">{{ p.complete ? '必做项已全部完成' : `还有 ${p.missing.length} 项必做未完成` }}</span>
      </div>
      <a-progress :percent="percent" :show-text="false" :status="p.complete ? 'success' : 'normal'" class="su__bar" />
      <div v-if="!store.loaded" class="su__loading"><a-spin /></div>
      <div v-for="(it, i) in store.items" :key="it.key" class="su__row" :class="`is-${it.status}`">
        <span class="su__idx">{{ i + 1 }}</span>
        <div class="su__main">
          <div class="su__title">{{ it.title }} <a-tag size="small" :class="TAG[it.status]">{{ SETUP_STATUS_TEXT[it.status] }}</a-tag></div>
          <div class="su__note">{{ it.note }}</div>
        </div>
        <a-button size="small" :type="it.status === 'todo' ? 'primary' : 'secondary'" @click="router.push(it.to)">{{ it.status === 'done' ? '查看' : '去填写' }}</a-button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.su__head { display: flex; align-items: baseline; gap: 12px; margin-bottom: 8px; }
.su__count { font-size: 22px; font-weight: 600; }
.su__muted { font-size: 13px; color: var(--st-text-3); }
.su__bar { margin-bottom: 12px; }
.su__loading { padding: 32px; text-align: center; }
.su__row { display: flex; align-items: center; gap: 12px; padding: 12px 4px; border-bottom: 1px solid var(--st-table-line); }
.su__row:last-child { border-bottom: 0; }
.su__idx { width: 24px; height: 24px; border-radius: 12px; background: var(--st-bg-page); color: var(--st-text-3); font-size: 12px; display: inline-flex; align-items: center; justify-content: center; flex-shrink: 0; }
.su__row.is-done .su__idx { background: var(--st-success); color: #fff; }
.su__row.is-todo .su__idx { background: var(--st-danger); color: #fff; }
.su__main { flex: 1; min-width: 0; }
.su__title { font-weight: 600; display: flex; align-items: center; gap: 8px; }
.su__note { font-size: 13px; color: var(--st-text-2); margin-top: 2px; }
</style>
