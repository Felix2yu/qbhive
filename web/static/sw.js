// QBHive 的 Service Worker：只预缓存应用壳与静态资源，不缓存任何 /api/ 响应。
//
// 为什么不缓存接口（docs/review-2026-10-26.md N10）：
// 管理台返回的是实时任务/配置/日志，并受 QBHIVE_TOKEN 鉴权保护；写进 Cache Storage
// 既会在离线时把旧状态伪装成实时数据，也可能在登出后仍被同一浏览器的后续使用者读到。
// 离线时打开的是缓存壳，数据区明确提示当前离线或连接失败，恢复联网即可继续操作。
//
// BUILD_VERSION 占位符由 Go 服务按 web/static 全部文件的内容指纹替换（见 internal/web/pwa.go）：
// 任一前端文件变化都会改变 sw.js 字节，浏览器才会安装新 SW 并清掉旧版本缓存。
const BUILD_VERSION = '__BUILD_VERSION__';
const CACHE_PREFIX = 'qbhive';
const CACHE = `${CACHE_PREFIX}-${BUILD_VERSION}`;
const MAX_SHELL_ENTRIES = 64;
const NET_TIMEOUT_MS = 8000;

const SHELL_ASSETS = [
  '/',
  '/index.html',
  '/style.css',
  '/ui.js',
  '/app.js',
  '/manifest.json',
  '/favicon.ico',
  '/favicon.svg',
  '/icon.svg',
  '/icon-192.png',
  '/icon-512.png',
  '/icon-maskable-192.png',
  '/icon-maskable-512.png',
  '/apple-touch-icon.png',
];

// 弱网/服务挂起时不能无限等待：超时后回落到已缓存的壳或静态资源。
function fetchWithTimeout(input, init = {}) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), NET_TIMEOUT_MS);
  return fetch(input, { ...init, signal: controller.signal }).finally(() => clearTimeout(timer));
}

// 写缓存并裁剪到上限，避免运行时静态资源无限增长。
async function putWithLimit(cache, request, response) {
  await cache.put(request, response);
  const keys = await cache.keys();
  if (keys.length > MAX_SHELL_ENTRIES) {
    await Promise.all(
      keys.slice(0, keys.length - MAX_SHELL_ENTRIES).map((key) => cache.delete(key))
    );
  }
}

self.addEventListener('install', (event) => {
  event.waitUntil((async () => {
    const cache = await caches.open(CACHE);
    // 逐项写入：单个资源缺失不应让整个 SW 安装失败，其余壳资源仍可离线使用。
    await Promise.all(SHELL_ASSETS.map((url) => cache.add(url).catch(() => {})));
    await self.skipWaiting();
  })());
});

self.addEventListener('activate', (event) => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(
      keys
        .filter((key) => key.startsWith(`${CACHE_PREFIX}-`) && key !== CACHE)
        .map((key) => caches.delete(key))
    );
    await self.clients.claim();
  })());
});

self.addEventListener('message', (event) => {
  if (event.data === 'SKIP_WAITING') self.skipWaiting();
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;

  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;

  // 接口与探活：不接管也不缓存，离线时由页面接口层给出明确提示。
  if (url.pathname.startsWith('/api/') || url.pathname === '/healthz') return;

  // 导航请求：network-first，8s 超时或断网回落缓存的首页壳。
  if (req.mode === 'navigate') {
    event.respondWith(
      fetchWithTimeout(req).catch(async () => (await caches.match('/')) || Response.error())
    );
    return;
  }

  // 静态资源：cache-first（忽略 ?v= 版本查询），未命中回源并写入有上限的缓存。
  event.respondWith((async () => {
    const cache = await caches.open(CACHE);
    const cached = await cache.match(req, { ignoreSearch: true });
    if (cached) return cached;
    const res = await fetchWithTimeout(req);
    if (res.ok) {
      putWithLimit(cache, req, res.clone()).catch(() => {});
    }
    return res;
  })());
});
