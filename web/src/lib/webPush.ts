import type { ApiClient } from "./api";
import { base64UrlToBuffer, bufferToBase64Url } from "./webauthn";

// Browser notifications (Web Push) on this device. The page registers public/sw.js and
// hands the browser's subscription to the controller, which sends the notifications.

const WORKER_URL = "/sw.js";

// Why this browser cannot subscribe, or "ok".
export type WebPushSupport = "ok" | "insecure" | "ios-tab" | "unsupported";

export function webPushSupport(): WebPushSupport {
  // Checked first: over plain HTTP (localhost excepted) browsers hide the APIs below.
  if (!window.isSecureContext) return "insecure";
  if ("serviceWorker" in navigator && "PushManager" in window && "Notification" in window) return "ok";
  // iPhone and iPad offer push only to web apps on the Home Screen, not to browser tabs.
  // iPadOS identifies itself as a Mac.
  const ios = /iPhone|iPad|iPod/.test(navigator.userAgent) || (/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);
  return ios ? "ios-tab" : "unsupported";
}

async function currentSubscription(): Promise<PushSubscription | null> {
  const registration = await navigator.serviceWorker.getRegistration("/");
  return (await registration?.pushManager.getSubscription()) ?? null;
}

// SHA-256 of this browser's push endpoint, the form in which the controller lists it.
// Empty when this browser has no subscription.
export async function currentEndpointHash(): Promise<string> {
  const subscription = await currentSubscription();
  if (!subscription) return "";
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(subscription.endpoint));
  return Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

// Call from a click handler, with nothing awaited before it: Safari and Firefox show the
// permission prompt only in direct response to a click. renew replaces the subscription this
// browser already has, for when the push service no longer accepts it.
export async function enableWebPush(client: ApiClient, renew = false): Promise<void> {
  const permission = await Notification.requestPermission();
  if (permission === "denied") throw new Error("浏览器已禁止本站发送通知，请在网站设置中改为允许后重试");
  if (permission !== "granted") throw new Error("没有获得通知权限，浏览器通知未开启");

  await navigator.serviceWorker.register(WORKER_URL, { scope: "/" });
  const [{ public_key: publicKey }, registration] = await Promise.all([client.userWebPushKey(), navigator.serviceWorker.ready]);

  // A subscription is tied to the key it was created with; one for an older key is useless
  // and also blocks a new one.
  let subscription = await registration.pushManager.getSubscription();
  const subscribedKey = subscription?.options.applicationServerKey;
  if (subscription && (renew || (subscribedKey && bufferToBase64Url(subscribedKey) !== publicKey))) {
    await subscription.unsubscribe();
    subscription = null;
  }
  const created = !subscription;
  subscription ??= await subscribe(registration, publicKey);
  try {
    await client.userSaveWebPushSubscription(subscription.toJSON());
  } catch (e) {
    if (created) await subscription.unsubscribe().catch(() => false);
    throw e;
  }
}

async function subscribe(registration: ServiceWorkerRegistration, publicKey: string): Promise<PushSubscription> {
  try {
    return await registration.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: base64UrlToBuffer(publicKey) });
  } catch (e: any) {
    // The browser could not register with its vendor's push service.
    if (e?.name === "AbortError") {
      throw new Error("浏览器连不上推送服务。Chrome 的推送依赖 Google，国内网络通常无法使用；可换一个浏览器，或绑定其他通道");
    }
    throw e;
  }
}

// id is the controller's record of this browser.
export async function disableWebPush(client: ApiClient, id: number): Promise<void> {
  await client.userDeleteWebPushSubscription(id);
  await (await currentSubscription())?.unsubscribe();
}

const BROWSERS = [["Edg", "Edge"], ["OPR/", "Opera"], ["Firefox/", "Firefox"], ["Chrome/", "Chrome"], ["Safari/", "Safari"]];
const SYSTEMS = [["iPhone", "iPhone"], ["iPad", "iPad"], ["Android", "Android"], ["Windows", "Windows"], ["Mac OS X", "macOS"], ["Linux", "Linux"]];

// "Edge · Windows" for a user agent string.
export function describeUserAgent(userAgent: string): string {
  const name = (table: string[][]) => table.find(([token]) => userAgent.includes(token))?.[1];
  return [name(BROWSERS), name(SYSTEMS)].filter(Boolean).join(" · ") || "未知浏览器";
}
