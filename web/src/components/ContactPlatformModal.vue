<script setup lang="ts">
/**
 * 「联系平台」弹窗：选主题、写内容，自动带上当前页面和对象编号发给平台运营。
 * 由 composables/contact.ts 的 openContact() 打开；挂在 UserLayout 里，全站一个。
 */
import { ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { CONTACT_TOPICS, createContact, type ContactTopic } from '@/api/console/contact'
import { contactState } from '@/composables/contact'

const route = useRoute()
const body = ref('')
const sending = ref(false)
const topics = Object.entries(CONTACT_TOPICS) as [ContactTopic, string][]

watch(
  () => contactState.visible,
  (v) => {
    if (v) body.value = contactState.draft
  },
)

async function send(): Promise<boolean> {
  const text = body.value.trim()
  if (!text) {
    Message.warning('请写清楚要咨询的事')
    return false
  }
  sending.value = true
  try {
    const r = await createContact({ topic: contactState.topic, page: route.fullPath, object_ref: contactState.objectRef || undefined, body: text })
    Message.success(r.message)
    return true
  } catch {
    return false
  } finally {
    sending.value = false
  }
}
</script>

<template>
  <a-modal v-model:visible="contactState.visible" title="联系平台" ok-text="发送" :ok-loading="sending" :on-before-ok="send" unmount-on-close>
    <a-form layout="vertical" :model="{}">
      <a-form-item label="主题">
        <a-select v-model="contactState.topic">
          <a-option v-for="[k, v] in topics" :key="k" :value="k">{{ v }}</a-option>
        </a-select>
      </a-form-item>
      <a-form-item label="咨询内容">
        <a-textarea v-model="body" :max-length="2000" show-word-limit :auto-size="{ minRows: 4, maxRows: 8 }" placeholder="请描述问题及处理诉求" />
      </a-form-item>
    </a-form>
    <p class="cp-muted">
      将附带当前页面信息，平台通常在 1 个工作日内通过站内信回复。
    </p>
  </a-modal>
</template>

<style scoped>
.cp-muted { margin: 0; font-size: 12px; color: var(--st-text-3); }
</style>
