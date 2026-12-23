import { reactive } from "vue";
import { ApiClient } from "./api";
import { authState } from "./authStore";
import { settingsState } from "./settingsStore";

// 年度回顾是否开放：侧栏、搜索与积分页入口只在开放时显示。
// 关闭或删除该功能时，删除本文件与 views/pages/fun/AnnualReviewPanel.vue、views/pages/UserAnnualReview.vue 即可。
export const annualReviewState = reactive({
  enabled: false,
  year: 0,
  greeting: "",
  checked: false,
});

export async function refreshAnnualReviewStatus(): Promise<void> {
  const username = authState.authenticated ? authState.username : "";
  if (!username) {
    annualReviewState.enabled = false;
    annualReviewState.year = 0;
    annualReviewState.greeting = "";
    annualReviewState.checked = true;
    return;
  }
  try {
    const settings = await new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken }).getUserAnnualReviewStatus();
    if (username !== authState.username) return;
    annualReviewState.enabled = !!settings.enabled;
    annualReviewState.year = Number(settings.year || 0);
    annualReviewState.greeting = settings.greeting || "";
    annualReviewState.checked = true;
  } catch {
    if (username === authState.username) {
      annualReviewState.enabled = false;
      annualReviewState.checked = true;
    }
  }
}
