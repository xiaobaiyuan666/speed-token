<script setup lang="ts">
/**
 * 转化漏斗（运营总览「大盘」）：窗口内注册的新用户 → 首次成功调用 → 首次充值 → 7 日留存。
 * 每步写人数、占注册的比例、较上一步的转化率；留存的分母只算注册满 7 天的人。接口 GET /api/admin/funnel?days=7|30|90。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { getAdminFunnel, type Funnel } from '@/api/admin/overview'
import { formatNumber } from '@/utils/format'
import { funnelRows, minutesText } from './funnel'

const days = ref<7 | 30 | 90>(30)
const data = ref<Funnel | null>(null)
const loading = ref(false)
const error = ref(false)

async function load() {
  loading.value = true
  error.value = false
  try {
    data.value = await getAdminFunnel(days.value, { silent: true })
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
}
onMounted(load)
watch(days, load)

const rows = computed(() => (data.value ? funnelRows(data.value.steps) : []))
</script>

<template>
  <div class="st-card fn">
    <div class="fn__head">
      <div class="st-section-title">转化漏斗<span class="fn__muted">（近 {{ days }} 天注册的新用户，不含平台托管账号）</span></div>
      <a-radio-group v-model="days" type="button" size="small">
        <a-radio :value="7">7 天</a-radio>
        <a-radio :value="30">30 天</a-radio>
        <a-radio :value="90">90 天</a-radio>
      </a-radio-group>
    </div>
    <a-spin :loading="loading" style="width: 100%">
      <div v-if="error" class="fn__muted">加载失败，<a-link @click="load">重试</a-link></div>
      <template v-else-if="data">
        <div class="fn__steps">
          <div v-for="r in rows" :key="r.key" class="fn__step">
            <div class="fn__label">{{ r.label }}</div>
            <div class="fn__value st-num">{{ formatNumber(r.count) }}</div>
            <div class="fn__bar"><i :style="{ width: r.barPct + '%' }" /></div>
            <div class="fn__sub">{{ r.sub }}</div>
          </div>
        </div>
        <div class="fn__muted">
          注册到首次成功调用的中位时长：{{ minutesText(data.median_first_call_minutes) }}。未注册访客暂不统计。
        </div>
      </template>
    </a-spin>
  </div>
</template>

<style scoped>
.fn { padding: 16px; display: flex; flex-direction: column; gap: 12px; }
.fn__head { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 8px; }
.fn__muted { font-size: 12px; color: var(--st-text-3); font-weight: normal; }
.fn__steps { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 16px; }
.fn__label { font-size: 13px; color: var(--st-text-2); }
.fn__value { font-size: 22px; font-weight: 600; margin: 4px 0; }
.fn__bar { height: 6px; border-radius: 3px; background: var(--st-table-line); overflow: hidden; }
.fn__bar i { display: block; height: 100%; background: var(--st-primary-fill, rgb(var(--primary-6))); }
.fn__sub { font-size: 12px; color: var(--st-text-3); margin-top: 6px; }
@media (max-width: 767px) {
  .fn__steps { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
</style>
