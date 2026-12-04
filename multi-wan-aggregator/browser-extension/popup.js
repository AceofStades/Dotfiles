const API = "http://127.0.0.1:17420";

function fmtBytes(b) {
  b = Number(b || 0);
  if (b >= 1024 ** 3) return (b / 1024 ** 3).toFixed(2) + " GB";
  if (b >= 1024 ** 2) return (b / 1024 ** 2).toFixed(1) + " MB";
  if (b >= 1024) return (b / 1024).toFixed(1) + " KB";
  return Math.round(b) + " B";
}

function fmtRate(bps) {
  return fmtBytes(bps) + "/s";
}

async function api(path, method = "GET", body = null) {
  const opts = { method, headers: {} };
  if (body !== null) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(API + path, opts);
  return await resp.json();
}

async function renderPrefs() {
  const prefs = await browser.storage.local.get({ autoIntercept: true, interceptSingleLink: false });
  const interceptBtn = document.getElementById("interceptBtn");
  const singleBtn = document.getElementById("singleBtn");
  interceptBtn.textContent = `Auto-Intercept: ${prefs.autoIntercept ? "ON" : "OFF"}`;
  interceptBtn.className = prefs.autoIntercept ? "active" : "";
  singleBtn.textContent = `Single-Link: ${prefs.interceptSingleLink ? "ON" : "OFF"}`;
  singleBtn.className = prefs.interceptSingleLink ? "active" : "";
}

async function refresh() {
  await renderPrefs();
  try {
    await api("/api/ui-heartbeat", "POST", {});
    const st = await api("/api/status");
    const masterBtn = document.getElementById("masterBtn");
    masterBtn.textContent = st.enabled ? "ON" : "OFF";
    masterBtn.className = st.enabled ? "active" : "";

    const wifiBtn = document.getElementById("wifiBtn");
    const incWifi = st.includeWifi !== false;
    wifiBtn.textContent = `Wi-Fi Mix: ${incWifi ? "ON" : "OFF"}`;
    wifiBtn.className = incWifi ? "active" : "";

    const sub = document.getElementById("subtitle");
    sub.textContent = st.aggregating
      ? `Aggregating ${st.activeUplinkCount} links · ↓ ${fmtRate(st.combinedRxRate)}`
      : `${st.activeUplinkCount}/${st.totalUplinkCount} active links · ↓ ${fmtRate(st.combinedRxRate)}`;

    const upBox = document.getElementById("uplinks");
    upBox.innerHTML = "";
    for (const u of (st.uplinks || [])) {
      const card = document.createElement("div");
      card.className = "card clickable";
      const fam = u.v4Healthy && u.v6Healthy ? "v4+v6" : (u.v6Healthy ? "v6" : (u.v4Healthy ? "v4" : "down"));
      const detail = u.active
        ? (u.rxBytesPerSec >= 1024 ? fmtRate(u.rxBytesPerSec) : `${fmtBytes(u.dailyBytes)} today`)
        : (u.statusReason || "Inactive");
      card.innerHTML = `
        <div class="row">
          <div class="row" style="min-width:0;">
            <span class="dot ${u.active ? "active" : ""}"></span>
            <span style="white-space:nowrap;overflow:hidden;text-overflow:ellipsis;">${u.label || u.interface}</span>
          </div>
          <div class="row">
            <span class="pill">${fam}</span>
            <span class="${u.active ? "speed" : "pill"}">${detail}</span>
          </div>
        </div>`;
      card.onclick = async () => {
        await api("/api/uplink", "POST", { interface: u.interface, toggle: true });
        refresh();
      };
      upBox.appendChild(card);
    }

    const activeDls = (st.downloads || []).filter(d => ["probing", "running", "paused"].includes(d.state));
    const dlSection = document.getElementById("dlSection");
    const dlBox = document.getElementById("downloads");
    if (activeDls.length > 0) {
      dlSection.style.display = "block";
      dlBox.innerHTML = "";
      for (const d of activeDls) {
        const pct = Math.round((d.progress || 0) * 100);
        const card = document.createElement("div");
        card.className = "card";
        card.innerHTML = `
          <div class="row">
            <span style="white-space:nowrap;overflow:hidden;text-overflow:ellipsis;">${d.filename || d.url}</span>
            <span class="speed">${fmtRate(d.bytesPerSec)}</span>
          </div>
          <div class="sub">${pct}% · ${fmtBytes(d.downloadedBytes)} / ${fmtBytes(d.totalBytes)}</div>
          <div class="bar-track"><div class="bar-fill" style="width:${pct}%"></div></div>`;
        dlBox.appendChild(card);
      }
    } else {
      dlSection.style.display = "none";
    }
  } catch (e) {
    document.getElementById("subtitle").innerHTML = `<span class="err">Daemon offline (start neko-aggregate.service)</span>`;
  }
}

document.getElementById("masterBtn").onclick = async () => {
  await api("/api/toggle", "POST", {});
  refresh();
};

document.getElementById("wifiBtn").onclick = async () => {
  await api("/api/wifi", "POST", {});
  refresh();
};

document.getElementById("interceptBtn").onclick = async () => {
  const p = await browser.storage.local.get({ autoIntercept: true });
  await browser.storage.local.set({ autoIntercept: !p.autoIntercept });
  refresh();
};

document.getElementById("singleBtn").onclick = async () => {
  const p = await browser.storage.local.get({ interceptSingleLink: false });
  await browser.storage.local.set({ interceptSingleLink: !p.interceptSingleLink });
  refresh();
};

refresh();
setInterval(refresh, 1200);
