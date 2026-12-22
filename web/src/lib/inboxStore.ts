import { computed, reactive } from "vue";
import { ApiClient, type EmailFallbackMinPriority, type UserInboxResp, type UserInboxSelection, type UserNotification } from "./api";
import { authState } from "./authStore";
import { settingsState } from "./settingsStore";

// Personal messages of the signed-in account. The layout polls the summary for the bell
// badge and the banners; the notice drawer loads the list when it opens.

export type NoticeDrawerTab = "inbox" | "announcements" | "guideline";

const PAGE_SIZE = 20;

function emptyInbox() {
  return {
    // False until the first answer: the other fields say nothing yet.
    loaded: false,
    unreadCount: 0,
    // Unread critical messages whose banner is still open, newest first, at most 5.
    critical: [] as UserNotification[],
    hasRealtimeChannel: false,
    // The user bound an email address for notifications, besides the registered one.
    hasNotificationEmail: false,
    // The lowest priority that is mailed when no realtime channel delivers.
    emailFallback: "off" as EmailFallbackMinPriority,
    items: [] as UserNotification[],
    hasMore: false,
  };
}

export const inboxState = reactive(emptyInbox());

// Super admins do not receive personal events (canReceiveNotificationEvent in the controller).
export const hasPersonalInbox = computed(() => authState.authenticated && (authState.role === "user" || authState.role === "power_user"));

// Neither a bound email nor a channel or browser: at best, notifications go to the
// registered campus address. False until that is known.
export const lacksNotificationBinding = computed(
  () => inboxState.loaded && !inboxState.hasRealtimeChannel && !inboxState.hasNotificationEmail,
);

let owner = "";
let nextOffset = 0;
// Raised by every mark. An answer requested before a mark may still count the marked
// messages as unread, so it is dropped and requested again.
let revision = 0;

function client(): ApiClient {
  return new ApiClient(settingsState.baseUrl, { csrfToken: authState.csrfToken });
}

// Returns null when another account signed in while the request was running.
async function fetchInbox(limit: number, offset = 0): Promise<UserInboxResp | null> {
  const username = authState.username;
  for (;;) {
    const started = revision;
    const resp = await client().userNotificationInbox({ limit, offset });
    if (username !== authState.username) return null;
    if (started !== revision) continue;
    inboxState.loaded = true;
    inboxState.unreadCount = resp.unread_count;
    inboxState.critical = resp.unread_critical;
    inboxState.hasRealtimeChannel = resp.has_realtime_channel;
    inboxState.hasNotificationEmail = resp.has_notification_email;
    inboxState.emailFallback = resp.email_fallback;
    return resp;
  }
}

// Updates everything except the list. Clears the state when the account has no inbox.
export async function refreshInbox(): Promise<void> {
  if (owner !== authState.username || !hasPersonalInbox.value) {
    owner = authState.username;
    Object.assign(inboxState, emptyInbox());
  }
  if (hasPersonalInbox.value) await fetchInbox(1);
}

export async function loadInboxItems(): Promise<void> {
  const resp = await fetchInbox(PAGE_SIZE);
  if (resp) showPage(resp, resp.items);
}

export async function loadMoreInboxItems(): Promise<void> {
  const resp = await fetchInbox(PAGE_SIZE, nextOffset);
  if (!resp) return;
  // Messages that arrived since the last page shift the list, so this page can repeat some.
  const shown = new Set(inboxState.items.map((item) => item.id));
  showPage(resp, [...inboxState.items, ...resp.items.filter((item) => !shown.has(item.id))]);
}

function showPage(resp: UserInboxResp, items: UserNotification[]): void {
  inboxState.items = items;
  nextOffset = resp.offset + resp.items.length;
  inboxState.hasMore = nextOffset < resp.total;
}

export async function markInboxRead(selection: UserInboxSelection): Promise<void> {
  const resp = await client().userMarkNotificationsRead(selection);
  revision += 1;
  const now = new Date().toISOString();
  for (const item of inboxState.items) {
    if (!item.read_at && selected(selection, item)) item.read_at = now;
  }
  inboxState.critical = inboxState.critical.filter((item) => !selected(selection, item));
  inboxState.unreadCount = resp.unread_count;
}

// Closes the banner of every critical message up to the newest one shown. They stay unread.
export async function dismissInboxBanner(): Promise<void> {
  if (!inboxState.critical.length) return;
  const selection: UserInboxSelection = { all: true, up_to_id: Math.max(...inboxState.critical.map((item) => item.id)) };
  await client().userDismissNotificationBanner(selection);
  revision += 1;
  inboxState.critical = inboxState.critical.filter((item) => !selected(selection, item));
}

function selected(selection: UserInboxSelection, item: UserNotification): boolean {
  if ("ids" in selection) return selection.ids.includes(item.id);
  return selection.up_to_id === undefined || item.id <= selection.up_to_id;
}
