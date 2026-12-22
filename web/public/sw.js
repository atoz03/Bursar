// 浏览器系统通知（Web Push）的 Service Worker：显示通知，点击后打开对应页面。
// 没有 fetch 处理器，不拦截也不缓存任何请求，页面加载与没有它时完全一样。
// 内容由控制器加密发送（controller/web_push.go 的 webPushMessage）：title、body、url、tag、priority、silent、timestamp。

const ICON = "/logo-192.svg";
const DEFAULT_TITLE = "Bursar 平台通知";

// 新版本立即生效，不等旧标签页关闭。
self.addEventListener("install", () => self.skipWaiting());

self.addEventListener("push", (event) => {
  let message = {};
  try {
    message = event.data?.json() ?? {};
  } catch {
    // 内容无法解析时仍要显示一条：浏览器会撤销收到推送却不显示通知的订阅。
  }
  event.waitUntil(
    self.registration.showNotification(message.title || DEFAULT_TITLE, {
      body: message.body || "",
      icon: ICON,
      tag: message.tag || "",
      silent: Boolean(message.silent),
      timestamp: message.timestamp || Date.now(),
      requireInteraction: message.priority === "critical",
      data: { url: message.url || "/" },
    }),
  );
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  event.waitUntil(openPage(event.notification.data?.url));
});

// 已经打开该页面的标签页直接切过去；否则新开一个，不改动其他标签页，以免丢掉没提交的表单。
async function openPage(path) {
  const target = new URL(path || "/", self.location.origin);
  // 只打开本站页面。
  const url = target.origin === self.location.origin ? target.href : `${self.location.origin}/`;
  const pages = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
  const opened = pages.find((page) => page.url === url);
  return opened ? opened.focus() : self.clients.openWindow(url);
}
