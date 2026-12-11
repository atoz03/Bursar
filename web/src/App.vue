<template>
  <el-config-provider :locale="elementPlusLocale">
    <router-view />
  </el-config-provider>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, watch } from "vue";
import { createDomTranslator } from "./lib/domTranslator";
import { elementPlusLocale, uiLocaleState } from "./lib/uiLocale";

const chineseTitle = document.title;
// The dictionary is loaded the first time English is chosen. Markdown written by users
// (.md-body) is never translated.
const translator = createDomTranslator({
  root: document.body,
  skip: '[translate="no"], .md-body',
  load: () => import("./lib/zhToEn").then((module) => module.translateChineseText),
});

function applyLanguage() {
  const english = uiLocaleState.language === "en";
  const title = english ? "GPU/CPU Cluster Management" : chineseTitle;
  if (document.title !== title) document.title = title;
  translator.setEnglish(english);
}

onMounted(applyLanguage);
watch(() => uiLocaleState.language, applyLanguage, { flush: "post" });
onBeforeUnmount(() => translator.stop());
</script>
