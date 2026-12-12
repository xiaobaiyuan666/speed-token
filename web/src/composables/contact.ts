/**
 * 「联系平台」统一入口：任何页面调 openContact({ topic, objectRef }) 打开同一个弹窗，
 * 留言自动带上当前页面地址和对象编号，发给平台运营（进运营统一待办），回复以站内信发回。弹窗挂在买家端 / 卖家中心布局里（UserLayout）。
 */
import { reactive } from 'vue'
import type { ContactTopic } from '@/api/console/contact'

export const contactState = reactive({ visible: false, topic: 'other' as ContactTopic, objectRef: '', draft: '' })

export function openContact(o: { topic?: ContactTopic; objectRef?: string; draft?: string } = {}) {
  contactState.topic = o.topic ?? 'other'
  contactState.objectRef = o.objectRef ?? ''
  contactState.draft = o.draft ?? ''
  contactState.visible = true
}
