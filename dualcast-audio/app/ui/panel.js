"use strict";
const $ = (id) => document.getElementById(id);
const slider = $("volume");
const playbackButtons = document.querySelectorAll("[data-playback]");
let sendingPlayback = false;
let snapshot = null;
let reading = false;
let writing = false;
let adjusting = false;
let revision = 0;
let receiverKey = "";
let sendingLanSync = false;
let lanSyncState = null;
const lanSyncLabels = {
  connecting: "正在连接",
  syncing: "正在同步时钟",
  buffering: "正在缓冲",
  waiting_audio: "已连接，等待电脑播放",
  waiting_device: "等待声卡空闲",
  playing: "正在同步收听",
  reconnecting: "正在重连",
};

function text(id, value) {
  const node = $(id);
  const content = value || "";
  if (node.textContent !== content) node.textContent = content;
  node.hidden = !value;
}

function setArt(uri) {
  const image = $("art");
  let source = "";
  if (typeof uri === "string") {
    if (/^\.\/cover\?v=\d+$/.test(uri) || /^data:image\/(?:png|jpeg|gif|webp);base64,[a-z0-9+/=]+$/i.test(uri)) {
      source = uri;
    } else {
      try {
        const url = new URL(uri);
        if (["http:", "https:"].includes(url.protocol) && url.origin !== location.origin && !url.username && !url.password) {
          source = url.href;
        }
      } catch {}
    }
  }
  image.referrerPolicy = "no-referrer";
  if (source && image.getAttribute("src") === source) return;
  image.hidden = true;
  if (source) image.setAttribute("src", source);
  else image.removeAttribute("src");
}

$("art").addEventListener("load", () => { $("art").hidden = false; });
$("art").addEventListener("error", () => { $("art").hidden = true; });

function setReceivers(items) {
  const key = JSON.stringify(items);
  if (key === receiverKey) return;
  receiverKey = key;
  $("receivers").replaceChildren(...items.map((item) => {
    const listItem = document.createElement("li");
    const left = document.createElement("div");
    const proto = document.createElement("strong");
    proto.textContent = item.protocol;
    const target = document.createElement("small");
    target.textContent = item.name;
    left.append(proto, target);

    const right = document.createElement("div");
    right.className = "receiver-state";
    const state = document.createElement("span");
    state.className = item.connected ? "connected" : "";
    state.textContent = item.sender || (item.connected ? "已连接" : item.running ? "待连接" : "未运行");
    right.append(state);
    if (item.ip && item.ip !== item.sender) {
      const ip = document.createElement("small");
      ip.textContent = item.ip;
      right.append(ip);
    }
    listItem.append(left, right);
    return listItem;
  }));
}

async function api(url, value) {
  const options = { cache: "no-store", signal: AbortSignal.timeout(url === "settings" ? 42000 : 6500) };
  if (value !== undefined) {
    options.method = "POST";
    options.headers = { "Content-Type": "application/json", "X-Dualcast-Action": url };
    options.body = JSON.stringify(value);
  }
  const reply = await fetch("./" + url, options);
  const data = await reply.json().catch(() => null);
  if (!data) throw new Error("无法读取声桥响应，请刷新页面。");
  if (!reply.ok) throw new Error(data.error || "服务暂不可用");
  return data;
}

function showVolume(volume) {
  const enabled = Number.isInteger(volume);
  slider.disabled = !enabled;
  $("volume-value").textContent = enabled ? volume + "%" : "—";
  if (enabled) slider.value = volume;
}

function showLanSyncButtons() {
  const ip = $("lansync-ip").value.trim();
  $("lansync-start").textContent = lanSyncState?.ip && ip !== lanSyncState.ip ? "切换发送端" : "开始收听";
  $("lansync-start").disabled = sendingLanSync || !lanSyncState || !ip || ip === lanSyncState.ip;
  $("lansync-stop").hidden = !lanSyncState?.ip;
  $("lansync-stop").disabled = sendingLanSync;
  $("lansync-calibration").disabled = sendingLanSync;
}

function showLanSync(state) {
  const address = $("lansync-ip");
  if (state?.ip && state.ip !== lanSyncState?.ip && (!address.value || address.value === lanSyncState?.ip)) {
    address.value = state.ip;
  }
  lanSyncState = state;
  const label = lanSyncLabels[state?.state];
  text("lansync-state", label ? [label, state.error].filter(Boolean).join(" · ") : state ? "未连接" : "服务暂不可用");
  showLanSyncButtons();
  $("lansync-diagnostics").hidden = !state?.connected;
  if (!state?.connected) return;
  const ms = (value) => Number(value || 0).toFixed(1) + " ms";
  text("lansync-metrics", [
    "发送端缓冲 " + ms(state.buffer_ms),
    "网络往返 " + ms(state.rtt_ms),
    "抖动 " + ms(state.jitter_ms),
    "ALSA 排队 " + ms(state.alsa_ms),
    "迟到 " + state.late_packets,
    "输出欠载 " + state.underruns,
  ].join(" · "));
  const calibration = $("lansync-calibration");
  if (document.activeElement !== calibration) {
    calibration.value = state.calibration_ms || 0;
    text("lansync-calibration-value", calibration.value + " ms");
  }
}

function render(state) {
  if (snapshot?.playback_controls?.source !== state.playback_controls?.source) {
    text("playback-notice", "");
  }
  snapshot = state;
  showPlaybackControls();
  text("name", state.speaker);
  text("host-ip", state.host_ip);
  text("protocol", [state.playing.protocol, state.playing.status].filter(Boolean).join(" · ") || "待机");
  text("track", state.playing.title || (state.playing.protocol ? "暂无曲目信息" : "等待投放"));
  text("track-detail", [state.playing.artist, state.playing.album,
    state.playing.sender_ip && "发送端 " + state.playing.sender_ip].filter(Boolean).join(" · "));
  text("format", [state.playing.format && "输入 " + state.playing.format,
    state.playing.stream].filter(Boolean).join(" · "));
  text("bitrate", state.playing.bitrate);
  text("transport-rate", state.playing.transport_rate);
  text("output-format", state.playing.protocol ? "声卡输出 " + (state.playing.output || "未打开") : "");
  setArt(state.playing.art);
  const audio = state.audio;
  text("audio", audio.name + " · " + audio.card + "/" + audio.device + (audio.control === "software" ? "" : " · " + audio.control));
  if (!adjusting) showVolume(audio.volume);
  setReceivers(state.receivers);
  showLanSync(state.lansync);
}

function showPlaybackControls() {
  const controls = snapshot?.playback_controls;
  $("playback-controls").hidden = !controls?.source;
  for (const button of playbackButtons) {
    button.disabled = sendingPlayback || !controls?.actions?.includes(button.dataset.playback);
  }
}

for (const button of playbackButtons) {
  button.addEventListener("click", async () => {
    const source = snapshot?.playback_controls?.source;
    if (!source || button.disabled || sendingPlayback) return;
    sendingPlayback = true;
    showPlaybackControls();
    text("playback-notice", "");
    try {
      await api("playback", { source, action: button.dataset.playback });
      if (source === snapshot?.playback_controls?.source) text("playback-notice", "已发送播放指令");
    } catch (error) {
      if (source === snapshot?.playback_controls?.source) text("playback-notice", error.message);
    } finally {
      sendingPlayback = false;
      showPlaybackControls();
      refresh();
    }
  });
}

async function refresh() {
  if (reading || writing || sendingLanSync || document.hidden) return;
  const before = revision;
  reading = true;
  try {
    const state = await api("state");
    if (before === revision) {
      render(state);
      text("notice", "");
    }
  } catch {
    if (before === revision) text("notice", "无法读取接收服务。");
  } finally {
    reading = false;
    if (before !== revision) refresh();
  }
}

slider.addEventListener("input", () => {
  adjusting = true;
  $("volume-value").textContent = slider.value + "%";
});
for (const event of ["blur", "pointercancel"]) {
  slider.addEventListener(event, () => { adjusting = false; refresh(); });
}
slider.addEventListener("change", async () => {
  adjusting = false;
  writing = true;
  revision++;
  slider.disabled = true;
  try {
    const updated = await api("volume", {volume: Number(slider.value)});
    if (snapshot?.audio && Number.isInteger(updated.volume)) snapshot.audio.volume = updated.volume;
    showVolume(updated.volume);
  } catch (error) {
    showVolume(snapshot?.audio?.volume);
    text("notice", error.message);
  } finally {
    writing = false;
  }
});

async function sendLanSync(request) {
  if (sendingLanSync) return;
  sendingLanSync = true;
  revision++;
  showLanSyncButtons();
  text("lansync-error", "");
  try {
    showLanSync(await api("lansync", request));
  } catch (error) {
    text("lansync-error", error.message);
  } finally {
    sendingLanSync = false;
    showLanSyncButtons();
    refresh();
  }
}

$("lansync-ip").addEventListener("input", showLanSyncButtons);
$("lansync-form").addEventListener("submit", (event) => {
  event.preventDefault();
  if ($("lansync-start").disabled) return;
  sendLanSync({action: "connect", ip: $("lansync-ip").value.trim()});
});
$("lansync-stop").addEventListener("click", () => sendLanSync({action: "disconnect"}));
$("lansync-calibration").addEventListener("input", (event) => {
  text("lansync-calibration-value", event.target.value + " ms");
});
$("lansync-calibration").addEventListener("change", (event) => {
  sendLanSync({action: "calibrate", calibration_ms: Number(event.target.value)});
});

$("settings-open").addEventListener("click", () => {
  $("speaker-name").value = snapshot?.speaker || $("name").textContent;
  $("air-mode").value = snapshot?.air_mode || "airplay2";
  text("settings-error", "");
  $("settings").showModal();
});

$("settings-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = $("save");
  button.disabled = true;
  text("settings-error", "");
  try {
    await api("settings", {name: $("speaker-name").value, air_mode: $("air-mode").value});
    $("settings").close();
    revision++;
    refresh();
  } catch (error) {
    text("settings-error", error.message);
  } finally {
    button.disabled = false;
  }
});

async function refreshLogs() {
  try {
    const data = await api("logs");
    $("air-log").textContent = data["dualcast-airplay"] || "暂无日志";
    $("bridge-log").textContent = data["dualcast-miplay"] || "暂无日志";
  } catch {
    $("air-log").textContent = "无法读取日志";
  }
}

$("logs-open").addEventListener("click", () => { $("logs").showModal(); refreshLogs(); });
$("logs-refresh").addEventListener("click", refreshLogs);
$("help-open").addEventListener("click", () => $("help").showModal());
for (const control of document.querySelectorAll("[data-close]")) {
  control.addEventListener("click", () => $(control.dataset.close).close());
}

document.addEventListener("visibilitychange", refresh);
setInterval(refresh, 1600);
refresh();
