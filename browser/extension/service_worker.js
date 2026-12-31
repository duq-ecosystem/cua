// Manifest V3 Service Worker bridging local CDP 1.3 over chrome.debugger with chrome.tabGroups isolation.

const TAB_GROUP_COLORS = new Set([
  "grey",
  "blue",
  "red",
  "yellow",
  "green",
  "pink",
  "purple",
  "cyan",
  "orange",
]);

const ALARM_NAME = "cua-bridge-keepalive";
const STORAGE_AGENT_TABS_KEY = "cuaAgentTabIds";
const TAB_RESERVATION_MS = 10000;
const RESTRICTED_PREFIXES = [
  "chrome://",
  "chrome-untrusted://",
  "chrome-extension://",
  "devtools://",
  "edge://",
  "brave://",
  "view-source:chrome://",
];

const config = {
  nativeHost: "io.cua.browser_bridge",
  groupTitle: "CUA",
  groupColor: "orange",
};

let nativePort = null;
let nativePingTimer = null;
let ws = null;
let activeWsUrl = "";
let reconnectTimer = null;
let backoffMs = 500;
let discoverTargets = false;
let nextSessionSeq = 0;

const agentTabIds = new Set();
const reservedUntilByTab = new Map(); // tabId -> epoch ms
const groupIdByWindow = new Map(); // windowId -> groupId
const debuggerAttachedTabs = new Set(); // tabId
const attachingByTab = new Map(); // tabId -> Promise<void>
const sessionsById = new Map(); // sessionId -> tabId
const sessionsByTab = new Map(); // tabId -> Set<sessionId>

function normalizeGroupColor(raw) {
  if (typeof raw !== "string") return "orange";
  const trimmed = raw.trim().toLowerCase();
  if (TAB_GROUP_COLORS.has(trimmed)) return trimmed;

  let hex = trimmed.startsWith("#") ? trimmed.slice(1) : trimmed;
  if (hex.length === 3) {
    hex = hex[0] + hex[0] + hex[1] + hex[1] + hex[2] + hex[2];
  }
  if (!/^[0-9a-f]{6}$/.test(hex)) return "orange";

  const r = parseInt(hex.slice(0, 2), 16) / 255;
  const g = parseInt(hex.slice(2, 4), 16) / 255;
  const b = parseInt(hex.slice(4, 6), 16) / 255;
  const max = Math.max(r, g, b);
  const min = Math.min(r, g, b);
  const delta = max - min;
  const lum = (max + min) / 2;
  const sat = delta === 0 ? 0 : delta / (1 - Math.abs(2 * lum - 1));
  if (sat < 0.15) return "grey";

  let hue = 0;
  if (max === r) hue = 60 * (((g - b) / delta) % 6);
  else if (max === g) hue = 60 * ((b - r) / delta + 2);
  else hue = 60 * ((r - g) / delta + 4);
  if (hue < 0) hue += 360;

  if (hue >= 18 && hue < 45) return "orange";
  if (hue >= 45 && hue < 70) return "yellow";
  if (hue >= 70 && hue < 165) return "green";
  if (hue >= 165 && hue < 200) return "cyan";
  if (hue >= 200 && hue < 255) return "blue";
  if (hue >= 255 && hue < 305) return "purple";
  if (hue >= 305 && hue < 345) return "pink";
  return "red";
}

function isRestrictedUrl(url) {
  if (!url) return false;
  const lower = url.toLowerCase();
  return RESTRICTED_PREFIXES.some((prefix) => lower.startsWith(prefix));
}

function isNewTabPageUrl(url) {
  if (!url) return false;
  const lower = url.trim().toLowerCase();
  return (
    lower.startsWith("chrome://newtab") ||
    lower.startsWith("edge://newtab") ||
    lower.startsWith("brave://newtab")
  );
}

function reserveTab(tabId) {
  reservedUntilByTab.set(tabId, Date.now() + TAB_RESERVATION_MS);
}

function releaseTabReservation(tabId) {
  reservedUntilByTab.delete(tabId);
}

function isTabReserved(tabId) {
  const until = reservedUntilByTab.get(tabId);
  if (until === undefined) return false;
  if (Date.now() >= until) {
    reservedUntilByTab.delete(tabId);
    return false;
  }
  return true;
}

async function persistAgentTabs() {
  try {
    await chrome.storage.session.set({ [STORAGE_AGENT_TABS_KEY]: Array.from(agentTabIds) });
  } catch (_) {}
}

async function markAgentTab(tabId) {
  agentTabIds.add(tabId);
  await persistAgentTabs();
}

async function unmarkAgentTab(tabId) {
  releaseTabReservation(tabId);
  if (agentTabIds.delete(tabId)) {
    await persistAgentTabs();
  }
}

function hasActiveSession(tabId) {
  const set = sessionsByTab.get(tabId);
  return Boolean(set && set.size > 0);
}

function sendJson(payload) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(JSON.stringify(payload));
  }
}

function sendEvent(ev) {
  sendJson(ev);
}

function tabToTargetInfo(tab, attachedOverride) {
  const tabId = tab.id;
  return {
    targetId: String(tabId),
    type: "page",
    title: tab.title || "",
    url: tab.url || tab.pendingUrl || "about:blank",
    attached: attachedOverride ?? debuggerAttachedTabs.has(tabId),
    canAccessOpener: false,
  };
}

async function findExistingGroupId(windowId) {
  const cached = groupIdByWindow.get(windowId);
  if (cached !== undefined) {
    try {
      const grp = await chrome.tabGroups.get(cached);
      if (grp && grp.windowId === windowId && grp.title === config.groupTitle) return grp.id;
    } catch (_) {}
    groupIdByWindow.delete(windowId);
  }
  try {
    const groups = await chrome.tabGroups.query({ windowId, title: config.groupTitle });
    if (groups.length > 0) {
      groupIdByWindow.set(windowId, groups[0].id);
      return groups[0].id;
    }
  } catch (_) {}
  return undefined;
}

async function collectAgentGroupIds() {
  const groupIds = new Set();
  try {
    const matching = await chrome.tabGroups.query({ title: config.groupTitle });
    for (const g of matching) {
      groupIds.add(g.id);
      if (typeof g.windowId === "number") {
        groupIdByWindow.set(g.windowId, g.id);
      }
    }
  } catch (_) {
    for (const [, gid] of groupIdByWindow) groupIds.add(gid);
  }
  return groupIds;
}

async function ensureTabInAgentGroup(tabId, windowId) {
  const color = normalizeGroupColor(config.groupColor);
  let existingGroupId = await findExistingGroupId(windowId);
  let groupId;
  try {
    if (existingGroupId !== undefined) {
      groupId = await chrome.tabs.group({ tabIds: [tabId], groupId: existingGroupId });
    } else {
      groupId = await chrome.tabs.group({ tabIds: [tabId], createProperties: { windowId } });
    }
  } catch (_) {
    groupIdByWindow.delete(windowId);
    groupId = await chrome.tabs.group({ tabIds: [tabId], createProperties: { windowId } });
  }
  groupIdByWindow.set(windowId, groupId);
  await chrome.tabGroups.update(groupId, {
    title: config.groupTitle,
    color,
    collapsed: false,
  });
  return groupId;
}

async function isAgentManagedTab(tab) {
  if (!tab || typeof tab.id !== "number") return false;
  if (agentTabIds.has(tab.id)) return true;
  if (typeof tab.groupId === "number" && tab.groupId >= 0) {
    const existing = await findExistingGroupId(tab.windowId);
    if (existing !== undefined && tab.groupId === existing) return true;
  }
  return false;
}

async function requireAgentManagedTab(tabId) {
  if (!Number.isInteger(tabId) || tabId <= 0) {
    throw new Error(`Invalid targetId: ${tabId}`);
  }
  const tab = await chrome.tabs.get(tabId);
  if (!(await isAgentManagedTab(tab))) {
    throw new Error(`Target ${tabId} is outside the ${config.groupTitle} tab group`);
  }
  return tab;
}

async function resolveTargetWindow(desiredUrl) {
  try {
    const win = await chrome.windows.getLastFocused({ windowTypes: ["normal"] });
    if (win && typeof win.id === "number") return { windowId: win.id, initialTab: null };
  } catch (_) {}
  const wins = await chrome.windows.getAll({ windowTypes: ["normal"] });
  const chosen = wins.find((w) => w.focused) || wins[0];
  if (chosen && typeof chosen.id === "number") return { windowId: chosen.id, initialTab: null };
  const created = await chrome.windows.create({ url: desiredUrl, focused: true, type: "normal" });
  const initialTab = Array.isArray(created?.tabs) && created.tabs.length > 0 ? created.tabs[0] : null;
  return { windowId: created.id, initialTab };
}

async function waitTabDebuggable(tabId, desiredUrl) {
  for (let i = 0; i < 25; i++) {
    const cur = await chrome.tabs.get(tabId);
    const u = cur.url || "";
    if (!isRestrictedUrl(u) && (u !== "" || cur.pendingUrl === desiredUrl)) {
      return cur;
    }
    await new Promise((r) => setTimeout(r, 25));
  }
  return await chrome.tabs.get(tabId);
}

async function listTargetInfos() {
  const tabs = await chrome.tabs.query({ windowType: "normal" });
  const groupIds = await collectAgentGroupIds();
  const managed = tabs.filter((t) => {
    if (typeof t.id !== "number") return false;
    if (isRestrictedUrl(t.url || t.pendingUrl || "")) return false;
    return agentTabIds.has(t.id) || (typeof t.groupId === "number" && groupIds.has(t.groupId));
  });
  managed.sort((a, b) => Number(Boolean(b.active)) - Number(Boolean(a.active)));
  return managed.map((t) => tabToTargetInfo(t));
}

async function ensureDebuggerAttached(tabId) {
  if (debuggerAttachedTabs.has(tabId)) return;
  if (attachingByTab.has(tabId)) {
    await attachingByTab.get(tabId);
    return;
  }
  const p = (async () => {
    try {
      await chrome.debugger.attach({ tabId }, "1.3");
      debuggerAttachedTabs.add(tabId);
    } catch (err) {
      const msg = String(err?.message || err);
      if (msg.includes("Already attached")) {
        await chrome.debugger.sendCommand({ tabId }, "Runtime.evaluate", { expression: "1" });
        debuggerAttachedTabs.add(tabId);
        return;
      }
      throw err;
    }
  })();
  attachingByTab.set(tabId, p);
  try {
    await p;
  } finally {
    attachingByTab.delete(tabId);
  }
}

async function detachAllSessionsForTab(tabId, detachDebugger) {
  const set = sessionsByTab.get(tabId);
  sessionsByTab.delete(tabId);
  if (set) {
    for (const sessionId of set) {
      sessionsById.delete(sessionId);
      sendEvent({
        method: "Target.detachedFromTarget",
        params: { sessionId, targetId: String(tabId) },
      });
    }
  }
  if (detachDebugger && debuggerAttachedTabs.has(tabId)) {
    debuggerAttachedTabs.delete(tabId);
    try {
      await chrome.debugger.detach({ tabId });
    } catch (_) {}
  }
}

async function handleCreateTarget(params) {
  const rawUrl = typeof params?.url === "string" ? params.url.trim() : "";
  const desiredUrl = rawUrl !== "" && !isRestrictedUrl(rawUrl) ? rawUrl : "about:blank";
  const { windowId, initialTab } = await resolveTargetWindow(desiredUrl);

  let tab = initialTab;
  if (!tab) {
    const existingGroupId = await findExistingGroupId(windowId);
    if (existingGroupId !== undefined) {
      const groupTabs = await chrome.tabs.query({ windowId, groupId: existingGroupId });
      const candidate = groupTabs.find((t) => {
        if (typeof t.id !== "number" || hasActiveSession(t.id) || isTabReserved(t.id)) return false;
        const curUrl = t.pendingUrl || t.url || "";
        if (isNewTabPageUrl(curUrl)) return true;
        return desiredUrl !== "about:blank" && curUrl === desiredUrl;
      });
      if (candidate) {
        reserveTab(candidate.id);
        const wasRestricted = isRestrictedUrl(candidate.url || "");
        const needsUrlUpdate = wasRestricted || (candidate.url || "") !== desiredUrl;
        tab = await chrome.tabs.update(
          candidate.id,
          needsUrlUpdate ? { url: desiredUrl, active: true } : { active: true },
        );
        if (wasRestricted) {
          tab = await waitTabDebuggable(tab.id, desiredUrl);
        }
      }
    }
  }

  if (!tab) {
    tab = await chrome.tabs.create({ windowId, url: desiredUrl, active: true });
  }

  reserveTab(tab.id);
  await markAgentTab(tab.id);
  await ensureTabInAgentGroup(tab.id, tab.windowId);
  if (discoverTargets) {
    sendEvent({ method: "Target.targetCreated", params: { targetInfo: tabToTargetInfo(tab) } });
  }
  return { targetId: String(tab.id) };
}

async function handleAttachToTarget(params) {
  const tabId = Number(params?.targetId);
  const tab = await requireAgentManagedTab(tabId);
  await ensureDebuggerAttached(tabId);
  releaseTabReservation(tabId);
  await markAgentTab(tabId);
  await ensureTabInAgentGroup(tabId, tab.windowId);

  const sessionId = `cua-session-${++nextSessionSeq}`;
  sessionsById.set(sessionId, tabId);
  let set = sessionsByTab.get(tabId);
  if (!set) {
    set = new Set();
    sessionsByTab.set(tabId, set);
  }
  set.add(sessionId);

  sendEvent({
    method: "Target.attachedToTarget",
    params: {
      sessionId,
      targetInfo: tabToTargetInfo(tab, true),
      waitingForDebugger: false,
    },
  });
  return { sessionId };
}

async function handleBrowserCommand(method, params) {
  switch (method) {
    case "Bridge.configure": {
      if (typeof params?.groupTitle === "string" && params.groupTitle.trim() !== "") {
        config.groupTitle = params.groupTitle.trim();
      }
      if (typeof params?.groupColor === "string" && params.groupColor.trim() !== "") {
        config.groupColor = normalizeGroupColor(params.groupColor);
      }
      const color = normalizeGroupColor(config.groupColor);
      for (const [winId, gid] of groupIdByWindow) {
        chrome.tabGroups.update(gid, { title: config.groupTitle, color }).catch(() => groupIdByWindow.delete(winId));
      }
      return {};
    }
    case "Browser.getVersion":
      return {
        protocolVersion: "1.3",
        product: "Chrome/ExtensionBridge",
        revision: "@0",
        userAgent: self.navigator?.userAgent || "Chrome",
        jsVersion: "",
      };
    case "Browser.close":
      for (const tabId of Array.from(sessionsByTab.keys())) {
        await detachAllSessionsForTab(tabId, true);
      }
      return {};
    case "Target.setDiscoverTargets": {
      discoverTargets = Boolean(params?.discover);
      if (discoverTargets) {
        const infos = await listTargetInfos();
        for (const targetInfo of infos) {
          sendEvent({ method: "Target.targetCreated", params: { targetInfo } });
        }
      }
      return {};
    }
    case "Target.getTargets":
      return { targetInfos: await listTargetInfos() };
    case "Target.getTargetInfo": {
      const tabId = Number(params?.targetId);
      const tab = await requireAgentManagedTab(tabId);
      return { targetInfo: tabToTargetInfo(tab) };
    }
    case "Target.createTarget":
      return await handleCreateTarget(params);
    case "Target.activateTarget": {
      const tabId = Number(params?.targetId);
      await requireAgentManagedTab(tabId);
      const tab = await chrome.tabs.update(tabId, { active: true });
      if (tab && typeof tab.windowId === "number") {
        await chrome.windows.update(tab.windowId, { focused: true }).catch(() => {});
      }
      return {};
    }
    case "Target.closeTarget": {
      const tabId = Number(params?.targetId);
      await requireAgentManagedTab(tabId);
      await detachAllSessionsForTab(tabId, true);
      await unmarkAgentTab(tabId);
      await chrome.tabs.remove(tabId);
      return { success: true };
    }
    case "Target.attachToTarget":
      return await handleAttachToTarget(params);
    case "Target.detachFromTarget": {
      const sessionId = params?.sessionId;
      const tabId = sessionsById.get(sessionId);
      if (tabId !== undefined) {
        sessionsById.delete(sessionId);
        const set = sessionsByTab.get(tabId);
        if (set) {
          set.delete(sessionId);
          if (set.size === 0) {
            sessionsByTab.delete(tabId);
            if (debuggerAttachedTabs.has(tabId)) {
              debuggerAttachedTabs.delete(tabId);
              await chrome.debugger.detach({ tabId }).catch(() => {});
            }
          }
        }
        sendEvent({
          method: "Target.detachedFromTarget",
          params: { sessionId, targetId: String(tabId) },
        });
      }
      return {};
    }
    default:
      throw new Error(`Unsupported browser command: ${method}`);
  }
}

async function handleSessionCommand(sessionId, method, params) {
  const tabId = sessionsById.get(sessionId);
  if (tabId === undefined) {
    const err = new Error("Session with given id not found.");
    err.code = -32001;
    throw err;
  }

  if (method === "Target.setDiscoverTargets" || method === "Target.getTargets") {
    return await handleBrowserCommand(method, params);
  }
  if (method === "Target.getTargetInfo") {
    const targetTabId = params?.targetId ? Number(params.targetId) : tabId;
    const tab = await requireAgentManagedTab(targetTabId);
    return { targetInfo: tabToTargetInfo(tab, true) };
  }
  if (method === "Target.setAutoAttach" || method === "Inspector.enable") {
    try {
      return (await chrome.debugger.sendCommand({ tabId }, method, params || {})) || {};
    } catch (_) {
      return {};
    }
  }
  if (method === "Page.enable") {
    const res = (await chrome.debugger.sendCommand({ tabId }, "Page.enable", params || {})) || {};
    const tree = await chrome.debugger.sendCommand({ tabId }, "Page.getFrameTree", {}).catch(() => null);
    if (tree?.frameTree?.frame) {
      sendEvent({
        sessionId,
        method: "Page.frameNavigated",
        params: { frame: tree.frameTree.frame, type: "Navigation" },
      });
    }
    return res;
  }
  return (await chrome.debugger.sendCommand({ tabId }, method, params || {})) || {};
}

async function dispatchCdpMessage(msg) {
  const { id, sessionId, method, params } = msg;
  if (!method) return;
  try {
    const result = sessionId
      ? await handleSessionCommand(sessionId, method, params)
      : await handleBrowserCommand(method, params);
    if (id !== undefined) {
      const reply = { id, result: result ?? {} };
      if (sessionId) reply.sessionId = sessionId;
      sendJson(reply);
    }
  } catch (err) {
    if (id !== undefined) {
      const reply = {
        id,
        error: {
          code: typeof err?.code === "number" ? err.code : -32000,
          message: String(err?.message || err),
        },
      };
      if (sessionId) reply.sessionId = sessionId;
      sendJson(reply);
    }
  }
}

chrome.debugger.onEvent.addListener((source, method, params) => {
  const tabId = source?.tabId;
  if (typeof tabId !== "number") return;
  if (method === "Page.javascriptDialogOpening" && params?.type === "beforeunload") {
    chrome.debugger.sendCommand({ tabId }, "Page.handleJavaScriptDialog", { accept: true }).catch(() => {});
  }
  const set = sessionsByTab.get(tabId);
  if (!set) return;
  for (const sessionId of set) {
    sendEvent({ sessionId, method, params: params || {} });
  }
});

chrome.debugger.onDetach.addListener((source) => {
  const tabId = source?.tabId;
  if (typeof tabId !== "number") return;
  debuggerAttachedTabs.delete(tabId);
  detachAllSessionsForTab(tabId, false);
});

chrome.tabs.onCreated?.addListener((tab) => {
  if (
    tab &&
    typeof tab.id === "number" &&
    typeof tab.openerTabId === "number" &&
    agentTabIds.has(tab.openerTabId)
  ) {
    markAgentTab(tab.id)
      .then(() => ensureTabInAgentGroup(tab.id, tab.windowId))
      .then(() => {
        if (discoverTargets && !isRestrictedUrl(tab.url || tab.pendingUrl || "")) {
          sendEvent({ method: "Target.targetCreated", params: { targetInfo: tabToTargetInfo(tab) } });
        }
      })
      .catch(() => {});
  }
});

chrome.tabs.onRemoved.addListener((tabId) => {
  const wasAgent = agentTabIds.has(tabId) || sessionsByTab.has(tabId);
  debuggerAttachedTabs.delete(tabId);
  unmarkAgentTab(tabId);
  detachAllSessionsForTab(tabId, false);
  if (wasAgent && discoverTargets) {
    sendEvent({ method: "Target.targetDestroyed", params: { targetId: String(tabId) } });
  }
});

chrome.tabs.onUpdated.addListener((tabId, changeInfo, tab) => {
  if (!discoverTargets || (!changeInfo.url && !changeInfo.title && !changeInfo.status)) return;
  if (isRestrictedUrl(tab?.url || "")) return;
  isAgentManagedTab(tab)
    .then((managed) => {
      if (managed) {
        sendEvent({ method: "Target.targetInfoChanged", params: { targetInfo: tabToTargetInfo(tab) } });
      }
    })
    .catch(() => {});
});

function connectWebSocket(wsUrl) {
  if (!wsUrl) return;
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) && activeWsUrl === wsUrl) {
    return;
  }
  if (ws) {
    const prev = ws;
    ws = null;
    try {
      prev.close();
    } catch (_) {}
  }

  activeWsUrl = wsUrl;
  const socket = new WebSocket(wsUrl);
  ws = socket;

  socket.onopen = () => {
    backoffMs = 500;
  };
  socket.onmessage = (ev) => {
    try {
      const msg = JSON.parse(String(ev.data));
      dispatchCdpMessage(msg);
    } catch (_) {}
  };
  socket.onclose = () => {
    if (ws === socket) {
      ws = null;
      activeWsUrl = "";
      for (const tabId of Array.from(sessionsByTab.keys())) {
        detachAllSessionsForTab(tabId, true);
      }
      scheduleReconnect();
    }
  };
  socket.onerror = () => {};
}

function scheduleReconnect() {
  if (reconnectTimer !== null) return;
  const delay = backoffMs;
  backoffMs = Math.min(backoffMs * 2, 4000);
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    requestBridgeEndpoint();
  }, delay);
}

function ensureNativePort() {
  if (nativePort) return nativePort;
  try {
    const port = chrome.runtime.connectNative(config.nativeHost);
    nativePort = port;
    port.onMessage.addListener((msg) => {
      if (msg?.type === "bridge_endpoint" && typeof msg.wsURL === "string" && msg.wsURL !== "") {
        if (typeof msg.groupTitle === "string" && msg.groupTitle.trim() !== "") {
          config.groupTitle = msg.groupTitle.trim();
        }
        if (typeof msg.groupColor === "string" && msg.groupColor.trim() !== "") {
          config.groupColor = normalizeGroupColor(msg.groupColor);
        }
        connectWebSocket(msg.wsURL);
      } else if (msg?.type === "bridge_offline") {
        if (!ws || ws.readyState !== WebSocket.OPEN) {
          scheduleReconnect();
        }
      }
    });
    port.onDisconnect.addListener(() => {
      void chrome.runtime.lastError;
      if (nativePort === port) nativePort = null;
      if (nativePingTimer !== null) {
        clearInterval(nativePingTimer);
        nativePingTimer = null;
      }
      scheduleReconnect();
    });
    nativePingTimer = setInterval(() => {
      if (nativePort) {
        try {
          nativePort.postMessage({ type: ws && ws.readyState === WebSocket.OPEN ? "ping" : "hello" });
        } catch (_) {}
      }
    }, 20000);
    return port;
  } catch (_) {
    nativePort = null;
    scheduleReconnect();
    return null;
  }
}

function requestBridgeEndpoint() {
  const port = ensureNativePort();
  if (port) {
    try {
      port.postMessage({ type: "hello" });
    } catch (_) {
      nativePort = null;
      scheduleReconnect();
    }
  }
}

async function bootstrap() {
  try {
    const resp = await fetch(chrome.runtime.getURL("bridge_config.json"));
    if (resp.ok) {
      const loaded = await resp.json();
      if (typeof loaded?.nativeHost === "string" && loaded.nativeHost.trim() !== "") {
        config.nativeHost = loaded.nativeHost.trim();
      }
      if (typeof loaded?.groupTitle === "string" && loaded.groupTitle.trim() !== "") {
        config.groupTitle = loaded.groupTitle.trim();
      }
      if (typeof loaded?.groupColor === "string" && loaded.groupColor.trim() !== "") {
        config.groupColor = normalizeGroupColor(loaded.groupColor);
      }
    }
  } catch (_) {}

  try {
    const saved = await chrome.storage.session.get(STORAGE_AGENT_TABS_KEY);
    const ids = saved?.[STORAGE_AGENT_TABS_KEY];
    if (Array.isArray(ids)) {
      for (const id of ids) {
        if (Number.isInteger(id) && id > 0) agentTabIds.add(id);
      }
    }
  } catch (_) {}

  chrome.alarms.create(ALARM_NAME, { periodInMinutes: 0.5 });
  requestBridgeEndpoint();
}

chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm?.name === ALARM_NAME && (!ws || ws.readyState !== WebSocket.OPEN)) {
    requestBridgeEndpoint();
  }
});

chrome.runtime.onInstalled.addListener(() => {
  requestBridgeEndpoint();
});

chrome.runtime.onStartup.addListener(() => {
  requestBridgeEndpoint();
});

bootstrap();
