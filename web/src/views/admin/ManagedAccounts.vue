<script setup lang="ts">
/**
 * 托管账号（/admin/managed-accounts，仅超管）。
 * 平台自己充值上架的上游（平台集中采购）挂在平台自营卖家名下，买家看到「SpeedToken 自营」。这个账号没有可登录的手机号，
 * 超管在这里输入两步验证码后进入它的卖家中心，按正常卖家流程导入上游平台、改价、看结算。每次进入都写审计。
 * 进入会顶掉本浏览器的主站登录，弹窗里写明；卖家中心顶部常驻身份提示与「返回管理端」（layouts/UserLayout.vue）。
 * ?enter=<用户 ID>（「上游平台」页的「进入托管账号处理」）：加载后直接打开该账号的两步验证弹窗；两步验证照常，不绕过。
 */
import { onMounted, reactive, ref } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import { createSelfOperated, enterManaged, listManaged, type ManagedAccount } from '@/api/admin/managed'
import { formatTime } from '@/utils/format'
import { toastErr } from './admin2/helpers'

const route = useRoute()
const items = ref<ManagedAccount[]>([])
const loading = ref(false)
const error = ref(false)
const creating = ref(false)
const enter = reactive({ open: false, target: null as ManagedAccount | null, otp: '', loading: false })

async function load() {
  loading.value = true
  error.value = false
  try {
    items.value = (await listManaged()).items ?? []
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
}
async function create() {
  creating.value = true
  try {
    items.value = (await createSelfOperated({ silent: true })).items ?? []
    Message.success('平台自营账号已就绪')
  } catch (e) {
    toastErr(e)
  } finally {
    creating.value = false
  }
}
function openEnter(a: ManagedAccount) {
  Object.assign(enter, { open: true, target: a, otp: '', loading: false })
}
async function doEnter() {
  if (!enter.target || !/^\d{6}$/.test(enter.otp.trim())) {
    Message.warning('请输入 6 位两步验证码')
    return
  }
  enter.loading = true
  try {
    const r = await enterManaged(enter.target.id, enter.otp.trim(), { silent: true })
    enter.open = false
    window.location.assign(r.url) // 在当前标签页进入（不弹新窗口）
  } catch (e) {
    toastErr(e)
  } finally {
    enter.loading = false
  }
}
onMounted(async () => {
  await load()
  const want = typeof route.query.enter === 'string' ? route.query.enter : ''
  const target = want ? items.value.find((x) => x.id === want) : undefined
  if (target) openEnter(target)
})
</script>

<template>
  <div class="st-page">
    <PageHeader title="托管账号" description="平台自营账号：平台自己充值上架的上游挂在这里，买家看到「SpeedToken 自营」。进入后会退出你在主站的登录。">
      <template #extra>
        <a-button v-if="!loading && !items.some((x) => x.self_operated)" type="primary" :loading="creating" @click="create">开通平台自营账号</a-button>
      </template>
    </PageHeader>
    <div class="st-card ma-card">
      <EmptyState v-if="error" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>
      <a-table v-else :data="items" :loading="loading" :pagination="false" row-key="id" size="small" :scroll="{ x: 960 }">
        <template #empty><EmptyState title="还没有托管账号" description="点右上角「开通平台自营账号」，用运营主体的企业信息直接开通，不需要手机号。" /></template>
        <template #columns>
          <a-table-column title="账号" :width="230">
            <template #cell="{ record }">
              <div class="ma-name">{{ record.name }}</div>
              <div class="ma-sub st-num">{{ record.id }}</div>
            </template>
          </a-table-column>
          <a-table-column title="类型" :width="120">
            <template #cell="{ record }">
              <a-tag size="small" :class="record.self_operated ? 'st-tag st-tag--blue' : 'st-tag st-tag--gray'">{{ record.self_operated ? '平台自营' : '托管卖家' }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="上游平台" :width="100"><template #cell="{ record }"><span class="st-num">{{ record.platforms }}</span></template></a-table-column>
          <a-table-column title="在售挂牌" :width="100"><template #cell="{ record }"><span class="st-num">{{ record.listed }}</span></template></a-table-column>
          <a-table-column title="卖出能力" :width="100">
            <template #cell="{ record }">
              <a-tag size="small" :class="record.can_sell ? 'st-tag st-tag--green' : 'st-tag st-tag--red'">{{ record.can_sell ? '已开通' : '未开通' }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="开通时间" :width="170"><template #cell="{ record }"><span class="ma-sub">{{ formatTime(record.created_at) }}</span></template></a-table-column>
          <a-table-column title="" :width="130" align="right" fixed="right">
            <template #cell="{ record }"><a-button size="small" type="primary" @click="openEnter(record)">进入卖家中心</a-button></template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <a-modal :mask-closable="false" :visible="enter.open" :title="`进入「${enter.target?.name ?? ''}」的卖家中心`" :footer="false" :width="440" unmount-on-close @cancel="enter.open = false">
      <p class="ma-sub ma-p">输入后台登录用的两步验证码。验证通过后在当前页面以该账号进入卖家中心（交接码 60 秒内有效、只能用一次），本次进入写入审计日志。</p>
      <p class="ma-sub ma-p">进入后会退出你在主站的登录（同一浏览器只能保留一个主站账号）；管理端登录不受影响，可从卖家中心顶部「返回管理端」回来。</p>
      <a-input v-model="enter.otp" placeholder="6 位两步验证码" :max-length="6" allow-clear @press-enter="doEnter" />
      <div class="ma-actions">
        <a-button @click="enter.open = false">取消</a-button>
        <a-button type="primary" :loading="enter.loading" @click="doEnter">进入</a-button>
      </div>
    </a-modal>
  </div>
</template>

<style scoped>
.ma-card { padding: 16px; contain: inline-size; min-width: 0; }
.ma-name { font-weight: 600; }
.ma-sub { font-size: 12px; color: var(--st-text-3); }
.ma-p { margin: 0 0 12px; line-height: 1.7; }
.ma-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 16px; }
</style>
