/**
 * Arco 组件与图标按需注册。
 * 只注册模板里实际写到的组件（清单见 plugins/arco-registry.ts）和图标，其余组件不再进首屏包。
 * 新增模板用到的组件 / 图标漏注册时，tests/perf-ux2.test.ts 会扫模板报出来。
 * 页面脚本里直接 import 的组件 / 图标（Message、Modal.confirm、IconXxx 等）不受影响。
 * 样式仍整体引入 dist/arco.css：保持现有视觉不变（按组件拆样式收益约 10KB gzip，暂不做）。
 */
import type { App, Plugin } from 'vue'
import {
  Alert, Avatar, Badge, Breadcrumb, Button, Card, Checkbox, Collapse, DatePicker, Descriptions, Divider, Drawer, Dropdown, Empty, Form, Grid,
  Image, Input, InputNumber, InputTag, Link, Menu, Message, Modal, Notification, Pagination, Popconfirm, Popover, Progress, Radio, Result,
  Select, Skeleton, Space, Spin, Steps, Switch, Table, Tabs, Tag, Textarea, Timeline, Tooltip, Trigger,
} from '@arco-design/web-vue'
import {
  IconArrowRight, IconCheckCircle, IconCheckCircleFill, IconClockCircle, IconCloseCircleFill, IconCopy, IconDelete, IconDown, IconDownload,
  IconEdit, IconExclamationCircle, IconExclamationCircleFill, IconFile, IconFilePdf, IconFire, IconInfoCircle, IconLeft, IconLoading, IconLock,
  IconMore, IconNotification, IconPlus, IconQrcode, IconQuestionCircle, IconRefresh, IconRight, IconSafe, IconUpload,
} from '@arco-design/web-vue/es/icon'

/** 组件插件：install 时连同子组件一起注册（如 Table 注册 a-table、a-table-column）。Message / Modal / Notification 注册后带上应用上下文。 */
const COMPONENTS: Plugin[] = [
  Alert, Avatar, Badge, Breadcrumb, Button, Card, Checkbox, Collapse, DatePicker, Descriptions, Divider, Drawer, Dropdown, Empty, Form, Grid,
  Image, Input, InputNumber, InputTag, Link, Menu, Modal, Pagination, Popconfirm, Popover, Progress, Radio, Result,
  Select, Skeleton, Space, Spin, Steps, Switch, Table, Tabs, Tag, Textarea, Timeline, Tooltip, Trigger,
  Message as unknown as Plugin, Notification as unknown as Plugin,
]

/** 模板里以 <icon-xxx> / <IconXxx>（未在本文件 import）形式使用的图标 */
const ICONS: Plugin[] = [
  IconArrowRight, IconCheckCircle, IconCheckCircleFill, IconClockCircle, IconCloseCircleFill, IconCopy, IconDelete, IconDown, IconDownload,
  IconEdit, IconExclamationCircle, IconExclamationCircleFill, IconFile, IconFilePdf, IconFire, IconInfoCircle, IconLeft, IconLoading, IconLock,
  IconMore, IconNotification, IconPlus, IconQrcode, IconQuestionCircle, IconRefresh, IconRight, IconSafe, IconUpload,
]

export function installArco(app: App): void {
  for (const c of COMPONENTS) app.use(c)
  for (const i of ICONS) app.use(i)
}
