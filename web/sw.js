// Exists so Android can show notifications; there is no offline cache.
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));
self.addEventListener('notificationclick', e => {
  e.notification.close();
  const url = '/#' + e.notification.data;
  e.waitUntil(self.clients.matchAll({ type: 'window' }).then(async list => {
    if (!list.length) return self.clients.openWindow(url);
    list[0].postMessage({ open: e.notification.data });
    return list[0].focus();
  }));
});
