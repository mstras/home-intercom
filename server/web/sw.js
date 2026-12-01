/* Home Intercom service worker: shows push notifications for calls and
 * announcements, and focuses (or opens) the app when one is tapped.
 * Nothing is cached: the intercom is only useful while the server is up. */
self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (e) => e.waitUntil(self.clients.claim()));

self.addEventListener("push", (event) => {
  let d = {};
  try { d = event.data ? event.data.json() : {}; } catch { d = { title: "Home Intercom", body: event.data && event.data.text() }; }
  const isCall = d.type === "call";
  const url = d.type === "announce" && d.clip ? "/?play=" + String(d.clip).replace(/^.*\/clips\/|\.mp3$/g, "") : "/";
  event.waitUntil(self.registration.showNotification(d.title || "Home Intercom", {
    body: d.body || "",
    tag: isCall ? "call-" + d.callId : d.type === "announce" ? "announce-" + d.id : "intercom",
    renotify: true,
    requireInteraction: isCall,
    icon: "/icon-192.png",
    badge: "/icon-192.png",
    vibrate: isCall ? [500, 250, 500, 250, 500] : [200],
    data: { url, type: d.type },
  }));
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const url = (event.notification.data && event.notification.data.url) || "/";
  event.waitUntil((async () => {
    const all = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
    for (const c of all) {
      if (new URL(c.url).origin === self.location.origin) {
        await c.focus();
        const play = new URL(url, self.location.origin).searchParams.get("play");
        if (play) c.postMessage({ play });
        return;
      }
    }
    await self.clients.openWindow(url);
  })());
});
