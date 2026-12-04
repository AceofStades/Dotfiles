const API = "http://127.0.0.1:17420";
const MIN_INTERCEPT_DEFAULT = 2 * 1024 * 1024; // 2 MiB

async function getPrefs() {
  return await browser.storage.local.get({
    autoIntercept: true,
    interceptSingleLink: false,
    minBytes: MIN_INTERCEPT_DEFAULT
  });
}

async function fetchStatus(timeoutMs = 700) {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const resp = await fetch(`${API}/api/status`, { signal: ctrl.signal });
    if (!resp.ok) return null;
    return await resp.json();
  } catch {
    return null;
  } finally {
    clearTimeout(timer);
  }
}

async function buildHeadersForUrl(url, referrer) {
  const headers = {
    "User-Agent": navigator.userAgent
  };
  if (referrer) {
    headers["Referer"] = referrer;
  }
  try {
    const cookies = await browser.cookies.getAll({ url });
    if (cookies && cookies.length > 0) {
      headers["Cookie"] = cookies.map(c => `${c.name}=${c.value}`).join("; ");
    }
  } catch {
    // Ignore cookie read errors on restricted origins
  }
  return headers;
}

async function handoffToDaemon(url, filepath, referrer) {
  const headers = await buildHeadersForUrl(url, referrer);
  const payload = { url, headers };
  if (filepath) {
    if (filepath.startsWith("/")) {
      payload.output = filepath;
    } else {
      const base = filepath.split(/[\\/]/).pop();
      if (base) payload.filename = base;
    }
  }
  const resp = await fetch(`${API}/api/downloads`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload)
  });
  if (!resp.ok) {
    throw new Error(`HTTP ${resp.status}`);
  }
  return await resp.json();
}

browser.downloads.onCreated.addListener(async (item) => {
  if (!item || !item.url) return;
  if (!item.url.startsWith("http://") && !item.url.startsWith("https://")) return;

  const prefs = await getPrefs();
  if (!prefs.autoIntercept) return;

  const total = typeof item.totalBytes === "number" ? item.totalBytes : -1;
  if (total > 0 && total < prefs.minBytes) return;

  const status = await fetchStatus();
  if (!status || !status.enabled) return;
  if (!prefs.interceptSingleLink && (status.activeUplinkCount || 0) < 2) return;

  try {
    // Pause Zen's single-stream download immediately so it doesn't compete with multi-link
    try { await browser.downloads.pause(item.id); } catch {}
    await handoffToDaemon(item.url, item.filename || "", item.referrer || "");
    try {
      await browser.downloads.cancel(item.id);
      await browser.downloads.erase({ id: item.id });
    } catch {
      // Ignore if already finished
    }
  } catch (err) {
    console.warn("[neko-multilink] handoff failed, resuming browser download:", err);
    try { await browser.downloads.resume(item.id); } catch {}
  }
});

browser.contextMenus.create({
  id: "neko-multilink-download",
  title: "Download with Neko Multi-Link",
  contexts: ["link"]
});

browser.contextMenus.onClicked.addListener(async (info) => {
  if (info.menuItemId !== "neko-multilink-download" || !info.linkUrl) return;
  try {
    await handoffToDaemon(info.linkUrl, "", info.pageUrl || "");
  } catch (err) {
    console.error("[neko-multilink] context download failed:", err);
  }
});

async function updateBadge() {
  const st = await fetchStatus(800);
  if (!st || !st.enabled) {
    browser.browserAction.setBadgeText({ text: "" });
    return;
  }
  const n = st.activeUplinkCount || 0;
  if (n >= 2) {
    browser.browserAction.setBadgeText({ text: `${n}x` });
    browser.browserAction.setBadgeBackgroundColor({ color: "#7aa2f7" });
  } else {
    browser.browserAction.setBadgeText({ text: "" });
  }
}

updateBadge();
setInterval(updateBadge, 15000);
