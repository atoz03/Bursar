// 只注册 src 里实际用到的 Element Plus 组件、指令与服务，样式也只引入对应的部分（整包约 990 KB JS + 360 KB CSS）。
//
// 模板里用到新组件时在这里登记并引入它的样式。漏登记的组件在生产构建里只会原样输出成未知标签，不会报错；
// 文件末尾的类型声明配合 tsconfig 的 checkUnknownComponents / checkUnknownDirectives，让 vue-tsc 直接报错。
import type { App, Component } from "vue";
import {
  ElAlert, ElAside, ElAutocomplete, ElBadge, ElButton, ElCard, ElCheckbox, ElCheckboxGroup, ElCol, ElConfigProvider,
  ElContainer, ElDatePicker, ElDescriptions, ElDescriptionsItem, ElDialog, ElDivider, ElDrawer, ElDropdown,
  ElDropdownItem, ElDropdownMenu, ElEmpty, ElForm, ElFormItem, ElHeader, ElIcon, ElInput, ElInputNumber, ElLink,
  ElLoading, ElMain, ElMenu, ElMenuItem, ElMessage, ElMessageBox, ElOption, ElPagination, ElPopconfirm, ElPopover,
  ElProgress, ElRadio, ElRadioButton, ElRadioGroup, ElRow, ElSelect, ElSkeleton, ElSpace, ElStep, ElSteps, ElSubMenu,
  ElSwitch, ElTable, ElTableColumn, ElTabPane, ElTabs, ElTag, ElText, ElTooltip, ElUpload,
} from "element-plus";

// 样式：各组件在 element-plus/es/components/*/style/css.mjs 中声明的全部依赖，次序与 theme-chalk/src/index.scss 一致，
// 层叠结果因此与整包 index.css 相同。el-option、el-option-group 的规则已包含在 el-select.css 里，不重复引入。
import "element-plus/theme-chalk/base.css";
import "element-plus/theme-chalk/el-alert.css";
import "element-plus/theme-chalk/el-aside.css";
import "element-plus/theme-chalk/el-autocomplete.css";
import "element-plus/theme-chalk/el-badge.css";
import "element-plus/theme-chalk/el-button-group.css";
import "element-plus/theme-chalk/el-button.css";
import "element-plus/theme-chalk/el-card.css";
import "element-plus/theme-chalk/el-checkbox-group.css";
import "element-plus/theme-chalk/el-checkbox.css";
import "element-plus/theme-chalk/el-col.css";
import "element-plus/theme-chalk/el-container.css";
import "element-plus/theme-chalk/el-date-picker-panel.css";
import "element-plus/theme-chalk/el-descriptions.css";
import "element-plus/theme-chalk/el-descriptions-item.css";
import "element-plus/theme-chalk/el-dialog.css";
import "element-plus/theme-chalk/el-divider.css";
import "element-plus/theme-chalk/el-drawer.css";
import "element-plus/theme-chalk/el-dropdown.css";
import "element-plus/theme-chalk/el-empty.css";
import "element-plus/theme-chalk/el-footer.css";
import "element-plus/theme-chalk/el-form-item.css";
import "element-plus/theme-chalk/el-form.css";
import "element-plus/theme-chalk/el-header.css";
import "element-plus/theme-chalk/el-input.css";
import "element-plus/theme-chalk/el-input-number.css";
import "element-plus/theme-chalk/el-link.css";
import "element-plus/theme-chalk/el-loading.css";
import "element-plus/theme-chalk/el-main.css";
import "element-plus/theme-chalk/el-menu.css";
import "element-plus/theme-chalk/el-message-box.css";
import "element-plus/theme-chalk/el-message.css";
import "element-plus/theme-chalk/el-overlay.css";
import "element-plus/theme-chalk/el-pagination.css";
import "element-plus/theme-chalk/el-popconfirm.css";
import "element-plus/theme-chalk/el-popover.css";
import "element-plus/theme-chalk/el-progress.css";
import "element-plus/theme-chalk/el-radio-button.css";
import "element-plus/theme-chalk/el-radio-group.css";
import "element-plus/theme-chalk/el-radio.css";
import "element-plus/theme-chalk/el-row.css";
import "element-plus/theme-chalk/el-scrollbar.css";
import "element-plus/theme-chalk/el-select.css";
import "element-plus/theme-chalk/el-skeleton-item.css";
import "element-plus/theme-chalk/el-skeleton.css";
import "element-plus/theme-chalk/el-space.css";
import "element-plus/theme-chalk/el-step.css";
import "element-plus/theme-chalk/el-steps.css";
import "element-plus/theme-chalk/el-switch.css";
import "element-plus/theme-chalk/el-table-column.css";
import "element-plus/theme-chalk/el-table.css";
import "element-plus/theme-chalk/el-tabs.css";
import "element-plus/theme-chalk/el-tag.css";
import "element-plus/theme-chalk/el-text.css";
import "element-plus/theme-chalk/el-upload.css";
import "element-plus/theme-chalk/el-popper.css";

type RegisteredComponent =
  | "ElAlert" | "ElAside" | "ElAutocomplete" | "ElBadge" | "ElButton" | "ElCard" | "ElCheckbox" | "ElCheckboxGroup"
  | "ElCol" | "ElConfigProvider" | "ElContainer" | "ElDatePicker" | "ElDescriptions" | "ElDescriptionsItem"
  | "ElDialog" | "ElDivider" | "ElDrawer" | "ElDropdown" | "ElDropdownItem" | "ElDropdownMenu" | "ElEmpty"
  | "ElForm" | "ElFormItem" | "ElHeader" | "ElIcon" | "ElInput" | "ElInputNumber" | "ElLink" | "ElMain" | "ElMenu"
  | "ElMenuItem" | "ElOption" | "ElPagination" | "ElPopconfirm" | "ElPopover" | "ElProgress" | "ElRadio"
  | "ElRadioButton" | "ElRadioGroup" | "ElRow" | "ElSelect" | "ElSkeleton" | "ElSpace" | "ElStep" | "ElSteps"
  | "ElSubMenu" | "ElSwitch"
  | "ElTabPane" | "ElTable" | "ElTableColumn" | "ElTabs" | "ElTag" | "ElText" | "ElTooltip" | "ElUpload";

// 键与 RegisteredComponent 必须一一对应，多写或漏写都会类型报错。
const components: Record<RegisteredComponent, Component> = {
  ElAlert, ElAside, ElAutocomplete, ElBadge, ElButton, ElCard, ElCheckbox, ElCheckboxGroup, ElCol, ElConfigProvider,
  ElContainer, ElDatePicker, ElDescriptions, ElDescriptionsItem, ElDialog, ElDivider, ElDrawer, ElDropdown,
  ElDropdownItem, ElDropdownMenu, ElEmpty, ElForm, ElFormItem, ElHeader, ElIcon, ElInput, ElInputNumber, ElLink,
  ElMain, ElMenu, ElMenuItem, ElOption, ElPagination, ElPopconfirm, ElPopover, ElProgress, ElRadio, ElRadioButton,
  ElRadioGroup, ElRow, ElSelect, ElSkeleton, ElSpace, ElStep, ElSteps, ElSubMenu, ElSwitch, ElTabPane, ElTable,
  ElTableColumn, ElTabs, ElTag, ElText, ElTooltip, ElUpload,
};

export function installElementPlus(app: App): void {
  for (const [name, component] of Object.entries(components)) app.component(name, component);
  // v-loading 指令；消息与弹窗服务安装后继承应用上下文，与整包安装一致。
  app.use(ElLoading).use(ElMessage).use(ElMessageBox);
}

declare module "vue" {
  // 只声明“有哪些组件”，属性类型仍按 any 处理。
  interface GlobalComponents extends Record<RegisteredComponent, any> {}
  interface GlobalDirectives {
    vLoading: any;
  }
}
