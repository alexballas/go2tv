import { radioControls } from "./radio.js";
import { torrentControls } from "./torrent.js";

const protocolVersion = 1;
const maxConflictRetries = 2;
// Friendlier text for failures whose code says more than the message.
const codeMessages = {
  pairing_required: "Pair with this AirPlay device first.",
  no_session: "Start playback on this device first.",
  unplayable: "The device could not play this media.",
};
const pairingActiveStates = ["waiting_accept", "enter_pin", "verifying"];
// Commands that may start playback (and wait on an AirPlay receiver).
const airplayStartTypes = new Set([
  "player.play",
  "library.play",
  "library.select_media",
  "queue.select",
  "radio.play",
]);
const radioErrors = {
  "station offline or unreachable":
    "That station is offline or unreachable. Try another one.",
  "station unavailable": "That station is no longer listed.",
};

export function startClient(env) {
  const {
    document,
    window,
    fetch,
    WebSocket,
    location,
    sessionStorage,
    localStorage,
    matchMedia,
    setTimeout,
    clearTimeout,
  } = env;
  const byID = (id) => document.querySelector(`#${id}`);
  // Discovery policy is read-only here: a standalone server shows its startup
  // relaxed mode; a GUI-managed session defers to the desktop app, whose
  // setting can change while this page is open.
  const showDiscoveryNotice = (bootstrap) => {
    const notice = byID("relaxed-discovery");
    notice.textContent = bootstrap.managed_by_gui
      ? "Discovery policy is set in the desktop app."
      : "Relaxed DLNA discovery is on (set at startup).";
    notice.hidden = !(
      bootstrap.managed_by_gui || bootstrap.features?.relaxed_discovery
    );
  };
  const status = byID("status"),
    connectionDot = byID("connection-dot"),
    devicePicker = byID("device-picker"),
    deviceTrigger = byID("device-trigger"),
    devices = byID("devices"),
    roots = byID("roots"),
    library = byID("library"),
    queue = byID("queue"),
    toast = byID("toast"),
    pendingNode = byID("pending"),
    breadcrumbs = byID("breadcrumbs"),
    folderUp = byID("folder-up"),
    addVisible = byID("add-visible"),
    addVisibleCount = byID("add-visible-count"),
    backToTop = byID("back-to-top");
  const state = {
    revision: 0,
    devices: [],
    queue: [],
    policy: {
      LoopSelected: false,
      AutoPlayNext: false,
      AutoPlaySameType: false,
      GaplessEnabled: false,
      ImageDurationSeconds: 10,
      DisableTorrentSubtitles: false,
      BurnChromecastSubtitles: false,
    },
    selected_device_id: "",
    selected_media: false,
    selected_media_name: "",
    active_media_name: "",
    selected_subtitle: false,
    selected_subtitle_name: "",
    transcode: false,
    has_session: false,
    playback_state: "",
    position: 0,
    duration: 0,
    volume: 0,
    muted: false,
    media_type: "",
    artwork_id: "",
    selected_live: false,
    active_live: false,
    stream_title: "",
    selected_station: "",
    active_station: "",
    audio_tracks: [],
    audio_track: 0,
  };
  // Seek steps for the skip buttons and ←/→ keys. Rapid presses accumulate
  // into one seek, so transcoded streams restart only once.
  const skipBackSeconds = 10,
    skipForwardSeconds = 30,
    skipSettleMs = 450;
  let ws,
    serial = 0,
    reconnectTimer,
    shuttingDown = false,
    connected = false,
    deviceMenuOpen = false,
    selectedRoot = "",
    parents = [],
    libraryEntries = [],
    libraryParent = "",
    libraryCursor = "",
    libraryRequest = 0,
    libraryLoading = false,
    libraryRetry = null,
    queueLimit = 1000,
    queueRenderKey = "",
    queueFocus = null,
    queueDrag = null,
    seekPreview = null,
    skipTarget = null,
    skipTimer,
    assetsHash = "",
    instanceID = "",
    transcodeAvailable = false,
    airplayEnabled = false,
    // Shared AirPlay pairing state from the server.
    pairing = { status: "idle" },
    // pairDialog: this page shows the pairing dialog. pairTarget names the
    // device before the server state arrives. pairRetry is a play to repeat
    // once after pairing succeeds.
    pairDialog = false,
    pairTarget = "",
    pairRetry = null,
    pairInputError = "",
    volumeUnsupportedDevice = "",
    reloaded = sessionStorage.getItem("go2tv-protocol-reload") === "1";
  const pending = new Map();
  const queuePendingTypes = new Set([
      "library.play",
      "player.play",
      "player.pause",
      "player.resume",
      "player.stop",
      "torrent.select",
      "torrent.cancel",
      "radio.play",
    ]),
    playbackPendingTypes = new Set([
      ...queuePendingTypes,
      "library.clear_subtitle",
      "library.select_audio",
      "player.seek",
      "player.volume",
      "player.mute",
      "player.transcode",
    ]),
    devicePendingTypes = new Set(["devices.select", "devices.refresh"]);
  const torrents = torrentControls(
    env,
    (...args) => send(...args),
    () => connected && !shuttingDown && !queueLocked(),
    () => hasPending("torrent.select") || hasPending("torrent.cancel"),
    (...args) => showToast(...args),
  );
  const svgNS = "http://www.w3.org/2000/svg";
  const option = (value, label) => {
    const node = document.createElement("option");
    node.value = value;
    node.textContent = label;
    return node;
  };
  const icon = (name, spin = false) => {
    const node = document.createElementNS(svgNS, "svg"),
      use = document.createElementNS(svgNS, "use");
    node.setAttribute("class", `action-icon${spin ? " is-spinning" : ""}`);
    node.setAttribute("viewBox", "0 0 24 24");
    node.setAttribute("aria-hidden", "true");
    node.setAttribute("focusable", "false");
    use.setAttribute("href", `#icon-${name}`);
    node.append(use);
    return node;
  };
  const setButtonIcon = (node, name, label, spin = false) => {
    if (
      node.dataset.icon !== name ||
      node.dataset.iconSpinning !== String(spin)
    ) {
      node.replaceChildren(icon(name, spin));
      node.dataset.icon = name;
      node.dataset.iconSpinning = String(spin);
    }
    node.title = label;
    node.ariaLabel = label;
  };
  const button = (label, action, options = {}) => {
    const node = document.createElement("button");
    node.type = "button";
    node.disabled = !!options.disabled;
    node.className = options.className || "";
    if (options.icon)
      setButtonIcon(
        node,
        options.icon,
        options.ariaLabel || label,
        options.spin,
      );
    else node.textContent = label;
    node.title = options.title ?? (options.icon ? label : "");
    node.ariaLabel = options.ariaLabel || node.ariaLabel || "";
    node.addEventListener("click", action);
    return node;
  };
  const actionGroup = (...nodes) => {
    const node = document.createElement("div");
    node.className = "row-actions";
    node.append(...nodes);
    return node;
  };
  const text = (id, value) => {
    byID(id).textContent = value;
  };
  const playbackState = () =>
    String(state.playback_state || "STOPPED").toUpperCase();
  const deviceByID = (id) =>
    (state.devices || []).find((device) => device.id === id);
  // The device commands act on: the playing one, else the selection.
  const currentDeviceID = () =>
    (state.has_session && state.active_device_id) ||
    state.selected_device_id ||
    "";
  const needsPairing = (device) =>
    airplayEnabled && (device?.capabilities || []).includes("pairing_required");
  const pairingActive = () => pairingActiveStates.includes(pairing.status);
  const hasPending = (type, itemID = "") =>
    [...pending.values()].some(
      (request) =>
        request?.type === type &&
        (!itemID || request.payload?.item_id === itemID),
    );
  const affectsQueue = (request) =>
      request?.type?.startsWith("queue.") ||
      queuePendingTypes.has(request?.type),
    affectsPlayback = (request) => playbackPendingTypes.has(request?.type),
    affectsDevices = (request) => devicePendingTypes.has(request?.type);
  const queueLocked = () =>
    ["LOADING", "STOPPING"].includes(playbackState()) ||
    [...pending.values()].some(affectsQueue);
  const connection = (label, value = "") => {
    status.textContent = label;
    connectionDot.dataset.state = value;
  };
  const format = (seconds) => {
    seconds = Math.max(0, Number(seconds) || 0);
    const h = Math.floor(seconds / 3600),
      m = Math.floor((seconds % 3600) / 60),
      s = Math.floor(seconds % 60);
    return h
      ? `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`
      : `${m}:${String(s).padStart(2, "0")}`;
  };
  const normalizeImageDuration = (value) => {
    const seconds = Number(value);
    if (!Number.isFinite(seconds) || seconds <= 0) return 0;
    return Math.min(300, Math.max(5, Math.trunc(seconds)));
  };
  const kindLabel = (kind) =>
    ({ audio: "Audio", video: "Video", image: "Image" })[kind] || "Media";
  const entryMeta = (item) => {
    if (item.kind === "directory") return "Folder";
    const subtitle = isSubtitle(item.name),
      label = subtitle ? "Subtitle" : kindLabel(item.media_kind),
      dot = item.name.lastIndexOf("."),
      format = dot > 0 ? item.name.slice(dot + 1).toUpperCase() : "";
    return format ? `${label} · ${format}` : label;
  };
  const mediaGlyph = (kind) =>
    ({ audio: "♪", video: "▶", image: "▧" })[kind] || "•";
  const byName = (a, b) =>
    a.name.localeCompare(b.name, undefined, {
      numeric: true,
      sensitivity: "base",
    });
  const isSubtitle = (name) => /\.(srt|vtt|ass|ssa)$/i.test(name);
  const filteredEntries = () => {
    const filter = byID("library-filter").value.trim().toLowerCase();
    return filter
      ? libraryEntries.filter((item) =>
          item.name.toLowerCase().includes(filter),
        )
      : libraryEntries;
  };
  const playableEntries = (entries) =>
    entries.filter(
      (item) => item.kind !== "directory" && !isSubtitle(item.name),
    );
  const themeOrder = ["auto", "light", "dark"],
    themeLabels = { auto: "Auto", light: "Light", dark: "Dark" },
    prefersDark = matchMedia("(prefers-color-scheme: dark)");
  let themeChoice = localStorage.getItem("go2tv-theme");
  if (!themeOrder.includes(themeChoice)) themeChoice = "auto";
  setButtonIcon(byID("stop-button"), "square", "Stop");
  setButtonIcon(byID("volume-down"), "volume-1", "Volume down");
  setButtonIcon(byID("volume-up"), "volume-2", "Volume up");
  setButtonIcon(byID("queue-clear"), "list-x", "Clear playlist");
  setButtonIcon(folderUp, "arrow-left", "Up one folder");
  const radio = radioControls(env, {
    send: (...args) => send(...args),
    state: () => state,
    playbackState,
    pendingRequests: () => [...pending.values()],
    canMutate: () => connected && !shuttingDown,
    icon,
    setButtonIcon,
  });
  // The player shows the incoming selection while it loads, then the session.
  const shownLive = () =>
      playbackState() === "LOADING" || !state.has_session
        ? !!state.selected_live
        : !!state.active_live,
    shownStation = () =>
      playbackState() === "LOADING" || !state.has_session
        ? state.selected_station
        : state.active_station;
  function applyTheme() {
    const resolved =
      themeChoice === "auto"
        ? prefersDark.matches
          ? "dark"
          : "light"
        : themeChoice;
    document.documentElement.dataset.theme = resolved;
    for (const meta of document.querySelectorAll('meta[name="theme-color"]'))
      meta.content = resolved === "dark" ? "#0b0a0f" : "#e9e5f1";
    const toggle = byID("theme-toggle"),
      label = `Theme: ${themeLabels[themeChoice]}`;
    toggle.dataset.mode = themeChoice;
    toggle.title = label;
    toggle.ariaLabel = label;
  }
  function bulkAddToast(p, truncated = 0) {
    const added = p.added || 0,
      duplicates = p.duplicates || 0,
      dropped = (p.dropped || 0) + truncated,
      failed = p.failed || 0,
      parts = [];
    if (added)
      parts.push(
        `Added ${added} ${added === 1 ? "file" : "files"} to playlist`,
      );
    if (duplicates) parts.push(`${duplicates} already in playlist`);
    if (dropped) parts.push(`${dropped} skipped (playlist full)`);
    if (failed) parts.push(`${failed} unavailable`);
    if (parts.length) showToast(parts.join("; "), added ? "info" : "error");
  }
  function showToast(message, level = "info") {
    const node = document.createElement("p");
    node.textContent = message || "Request failed";
    node.dataset.level = level;
    toast.append(node);
    setTimeout(() => node.remove(), 5000);
  }
  function closeArtwork() {
    const modal = byID("artwork-modal");
    byID("artwork-modal-image").removeAttribute("src");
    if (modal.open) modal.close();
  }
  function openArtwork(item) {
    const modal = byID("artwork-modal"),
      image = byID("artwork-modal-image");
    text("artwork-modal-title", item.name);
    image.alt = `Artwork for ${item.name}`;
    image.hidden = false;
    image.src = item.artwork_url;
    modal.showModal();
  }
  function mediaThumbnail(item) {
    const thumbnail = document.createElement("button"),
      image = document.createElement("img"),
      fallback = document.createElement("span");
    thumbnail.type = "button";
    thumbnail.className = "media-thumbnail";
    thumbnail.ariaLabel = `View artwork for ${item.name}`;
    thumbnail.title = "View artwork";
    image.alt = "";
    image.loading = "lazy";
    image.decoding = "async";
    image.src = item.thumbnail_url;
    fallback.className = "thumbnail-fallback";
    fallback.textContent = mediaGlyph(item.media_kind);
    fallback.ariaHidden = "true";
    image.addEventListener("load", () => {
      image.hidden = false;
      fallback.hidden = true;
      thumbnail.disabled = false;
    });
    image.addEventListener("error", () => {
      image.hidden = true;
      fallback.hidden = false;
      thumbnail.disabled = true;
    });
    thumbnail.addEventListener("click", () => openArtwork(item));
    thumbnail.append(image, fallback);
    return thumbnail;
  }
  function renderPending(request) {
    byID("burn-subtitles").disabled =
      !connected || !transcodeAvailable || hasPending("playback.policy");
    byID("burn-subtitles").title = transcodeAvailable
      ? ""
      : "FFmpeg unavailable";
    if (!transcodeAvailable) byID("burn-subtitles").checked = false;
    byID("torrent-subtitles").disabled =
      !connected || hasPending("playback.policy");
    torrents.render();
    radio.render();
    if (!request?.type || request.type.startsWith("airplay.")) renderPairing();
    pendingNode.textContent = pending.size ? `${pending.size} working` : "";
    const type = request?.type;
    if (!type) {
      renderPlayback();
      renderQueue();
      renderDevices();
      return;
    }
    if (affectsDevices(request)) renderDevices();
    if (affectsQueue(request)) renderQueue();
    if (affectsPlayback(request)) renderPlayback();
  }
  function renderDevices() {
    const selected = state.selected_device_id || "",
      items = state.devices || [],
      selectedDevice = items.find((device) => device.id === selected),
      disabled = !connected || shuttingDown || hasPending("devices.select");
    deviceTrigger.replaceChildren();
    deviceTrigger.dataset.selected = String(!!selectedDevice);
    deviceTrigger.ariaExpanded = String(deviceMenuOpen);
    deviceTrigger.disabled = disabled || !items.length;
    if (selectedDevice) appendDeviceContent(deviceTrigger, selectedDevice);
    else {
      const label = document.createElement("span");
      label.className = "device-name";
      label.textContent = items.length
        ? "Choose a renderer"
        : "No renderers found";
      deviceTrigger.append(label);
    }
    devices.replaceChildren();
    devices.hidden = !deviceMenuOpen;
    for (const device of items) {
      const row = document.createElement("button");
      row.type = "button";
      row.className = "device-option";
      row.dataset.selected = String(device.id === selected);
      row.role = "option";
      row.ariaSelected = String(device.id === selected);
      row.disabled = disabled;
      row.addEventListener("click", () => {
        deviceMenuOpen = false;
        send("devices.select", { device_id: device.id });
      });
      appendDeviceContent(row, device);
      devices.append(row);
    }
    byID("refresh").disabled =
      !connected || shuttingDown || hasPending("devices.refresh");
    const pair = byID("pair-device");
    pair.hidden = !needsPairing(selectedDevice);
    pair.disabled =
      !connected ||
      shuttingDown ||
      pairingActive() ||
      hasPending("airplay.pair_start");
    if (selectedDevice) pair.title = `Pair with ${selectedDevice.label}`;
  }
  function startPairing(deviceID, retry = null) {
    pairDialog = true;
    pairInputError = "";
    if (pairingActive()) {
      // One pairing at a time: show the running one.
      renderPairing();
      return;
    }
    pairTarget = deviceID;
    pairRetry = retry;
    pairing = { status: "idle", device_id: deviceID };
    if (!send("airplay.pair_start", { device_id: deviceID }))
      pairDialog = false;
    renderPairing();
  }
  function closePairing() {
    if (pairingActive()) send("airplay.pair_cancel");
    pairDialog = false;
    pairRetry = null;
    pairInputError = "";
    byID("pair-pin").value = "";
    renderPairing();
  }
  // setPairInput makes the field a 4-digit PIN or a free-form password.
  function setPairInput(pin, password) {
    const kind = password ? "password" : "pin";
    if (pin.dataset.kind === kind) return;
    pin.dataset.kind = kind;
    pin.value = "";
    text("pair-pin-label", password ? "Password" : "PIN");
    pin.setAttribute("type", password ? "password" : "text");
    pin.setAttribute(
      "autocomplete",
      password ? "current-password" : "one-time-code",
    );
    if (password) {
      for (const name of ["inputmode", "pattern", "maxlength"])
        pin.removeAttribute(name);
      return;
    }
    pin.setAttribute("inputmode", "numeric");
    pin.setAttribute("pattern", "[0-9]{4}");
    pin.setAttribute("maxlength", "4");
  }
  function renderPairing() {
    const modal = byID("pair-modal"),
      pin = byID("pair-pin"),
      submit = byID("pair-submit"),
      problem = byID("pair-error"),
      status = pairing.status || "idle",
      failed = status === "failed",
      password = Boolean(pairing.password),
      name =
        pairing.device_name ||
        deviceByID(pairing.device_id || pairTarget)?.label ||
        "the device";
    text("pair-title", `Pair with ${name}`);
    text(
      "pair-message",
      {
        idle: `Contacting ${name}…`,
        waiting_accept:
          pairing.error && !password
            ? `Getting a new PIN from ${name}…`
            : `Accept the request on ${name}.`,
        enter_pin: password
          ? `Enter the AirPlay password of ${name}.`
          : `Enter the 4-digit PIN shown on ${name}.`,
        verifying: password ? "Checking the password…" : "Checking the PIN…",
        failed: "Pairing failed.",
        paired: `Paired with ${name}.`,
      }[status] || "",
    );
    const message = pairInputError || pairing.error || "";
    problem.textContent = message;
    problem.hidden = !message;
    setPairInput(pin, password);
    byID("pair-pin-field").hidden = status !== "enter_pin";
    pin.disabled = status !== "enter_pin" || !connected;
    submit.hidden = status !== "enter_pin" && !failed;
    submit.textContent = failed ? "Try again" : "Pair";
    submit.disabled =
      !connected ||
      hasPending("airplay.pair_pin") ||
      hasPending("airplay.pair_start");
    byID("pair-cancel").textContent = failed ? "Close" : "Cancel";
    if (pairDialog && !modal.open) modal.showModal();
    else if (!pairDialog && modal.open) modal.close();
    if (pairDialog && status === "enter_pin" && modal.dataset.status !== status)
      pin.focus();
    modal.dataset.status = status;
  }
  function appendDeviceContent(node, device) {
    const name = document.createElement("span"),
      badges = document.createElement("span"),
      protocol = String(device.protocol || "Renderer");
    name.className = "device-name";
    name.textContent = device.label;
    name.title = device.label;
    badges.className = "device-badges";
    badges.append(deviceBadge(protocol, protocol.toLowerCase()));
    if ((device.capabilities || []).includes("audio_only"))
      badges.append(deviceBadge("Audio only", "audio-only"));
    if (needsPairing(device))
      badges.append(deviceBadge("Needs pairing", "pairing"));
    node.append(name, badges);
  }
  function deviceBadge(label, kind) {
    const badge = document.createElement("span");
    badge.className = "device-badge";
    badge.dataset.kind = kind;
    badge.textContent = label;
    return badge;
  }
  function queueAction(item, locked) {
    const current = playbackState(),
      starting =
        (item.selected && current === "LOADING") ||
        hasPending("player.play", item.id);
    if (starting)
      return {
        label: "Starting…",
        icon: "loader-circle",
        spin: true,
        disabled: true,
        run: () => {},
      };
    if (item.active && current === "PLAYING")
      return {
        label: "Pause",
        icon: "pause",
        disabled: locked,
        run: () => send("player.pause"),
      };
    if (item.active && current === "PAUSED")
      return {
        label: "Resume",
        icon: "play",
        disabled: locked,
        run: () => send("player.resume"),
      };
    if (item.active && current === "STOPPING")
      return {
        label: "Stopping…",
        icon: "loader-circle",
        spin: true,
        disabled: true,
        run: () => {},
      };
    return {
      label: "Play",
      icon: "play",
      disabled: !connected || locked,
      run: () => send("player.play", { item_id: item.id }),
    };
  }
  const queueRows = () =>
    [...queue.children].filter((node) => node.className === "queue-row");
  function finishQueueDrag(pointerID, commit) {
    if (
      !queueDrag ||
      (pointerID !== undefined && queueDrag.pointerID !== pointerID)
    )
      return;
    const drag = queueDrag;
    queueDrag = null;
    for (const row of queueRows()) {
      delete row.dataset.dragging;
      delete row.dataset.dropPosition;
    }
    delete queue.dataset.dragging;
    try {
      if (drag.control.hasPointerCapture?.(drag.pointerID))
        drag.control.releasePointerCapture(drag.pointerID);
    } catch {}
    if (commit && drag.toIndex !== drag.fromIndex && !queueLocked())
      send("queue.move", {
        item_id: drag.itemID,
        delta: drag.toIndex - drag.fromIndex,
      });
  }
  function updateQueueDrag(event) {
    if (!queueDrag || queueDrag.pointerID !== event.pointerId) return;
    event.preventDefault();
    const rows = queueRows();
    let target = rows.length - 1;
    for (const [index, row] of rows.entries()) {
      const bounds = row.getBoundingClientRect();
      if (event.clientY < bounds.top + bounds.height / 2) {
        target = index;
        break;
      }
    }
    queueDrag.toIndex = target;
    for (const [index, row] of rows.entries()) {
      delete row.dataset.dropPosition;
      if (index === target && target !== queueDrag.fromIndex)
        row.dataset.dropPosition =
          target < queueDrag.fromIndex ? "before" : "after";
    }
    const bounds = queue.getBoundingClientRect(),
      edge = Math.min(48, bounds.height / 4);
    if (event.clientY < bounds.top + edge)
      queue.scrollBy?.({ top: -16, behavior: "auto" });
    else if (event.clientY > bounds.bottom - edge)
      queue.scrollBy?.({ top: 16, behavior: "auto" });
  }
  function queueDragControl(item, index, locked, row, count) {
    const control = document.createElement("button"),
      label = `Reorder ${item.name || "Untitled media"}`;
    control.type = "button";
    control.className = "queue-drag-handle icon-action";
    control.disabled = !connected || locked || count < 2;
    setButtonIcon(control, "grip-vertical", `${label}. Drag or use arrow keys`);
    control.title = "Drag to reorder";
    control.setAttribute("aria-keyshortcuts", "ArrowUp ArrowDown");
    control.addEventListener("pointerdown", (event) => {
      if (
        control.disabled ||
        queueDrag ||
        (event.pointerType === "mouse" && event.button !== 0)
      )
        return;
      event.preventDefault();
      queueDrag = {
        pointerID: event.pointerId,
        itemID: item.id,
        fromIndex: index,
        toIndex: index,
        control,
      };
      row.dataset.dragging = "true";
      queue.dataset.dragging = "true";
      control.setPointerCapture?.(event.pointerId);
    });
    control.addEventListener("pointermove", updateQueueDrag);
    control.addEventListener("pointerup", (event) => {
      event.preventDefault();
      finishQueueDrag(event.pointerId, true);
    });
    control.addEventListener("pointercancel", (event) =>
      finishQueueDrag(event.pointerId, false),
    );
    control.addEventListener("lostpointercapture", (event) =>
      finishQueueDrag(event.pointerId, false),
    );
    control.addEventListener("keydown", (event) => {
      const delta =
        event.key === "ArrowUp" ? -1 : event.key === "ArrowDown" ? 1 : 0;
      if (
        !delta ||
        control.disabled ||
        index + delta < 0 ||
        index + delta >= count
      )
        return;
      event.preventDefault();
      send("queue.move", { item_id: item.id, delta });
    });
    return control;
  }
  function renderQueue() {
    const items = state.queue || [],
      locked = queueLocked(),
      starting = [...pending.values()]
        .filter((request) => request?.type === "player.play")
        .map((request) => request.payload?.item_id ?? "");
    // Snapshots arrive several times per second during playback; rebuilding identical rows would destroy the button under the cursor and make its hover state flicker.
    const key = JSON.stringify([
      items,
      locked,
      playbackState(),
      connected,
      starting,
    ]);
    if (key === queueRenderKey) return;
    if (queueDrag) finishQueueDrag(undefined, false);
    queueRenderKey = key;
    byID("queue-clear").disabled = !connected || locked || !items.length;
    queue.replaceChildren();
    text("queue-count", String(items.length));
    if (!items.length) {
      const empty = document.createElement("li");
      empty.className = "empty-state";
      empty.textContent = "Playlist is empty. Add something from your library.";
      queue.append(empty);
      return;
    }
    let currentRow = null;
    for (const [index, item] of items.entries()) {
      const row = document.createElement("li");
      row.className = "queue-row";
      if (item.selected) row.dataset.current = "true";
      if (item.selected) currentRow = row;
      const number = document.createElement("span");
      number.className = "queue-index";
      number.textContent = String(index + 1);
      const copy = document.createElement("div");
      copy.className = "entry-copy";
      const label = document.createElement("strong");
      label.className = "entry-name";
      label.textContent = item.name || "Untitled media";
      label.title = label.textContent;
      copy.append(label);
      const meta = document.createElement("span");
      meta.className = "entry-meta";
      meta.textContent = item.active
        ? "Now playing"
        : item.selected
          ? "Current"
          : item.parent || kindLabel(item.kind);
      copy.append(meta);
      row.append(number, copy);
      const primary = queueAction(item, locked),
        removeProtected =
          item.active || (item.selected && playbackState() !== "STOPPED"),
        removeTitle =
          item.selected && playbackState() !== "STOPPED"
            ? "Cannot remove current item"
            : item.active
              ? "Cannot remove active item"
              : "Remove";
      const actions = actionGroup(
        button(primary.label, primary.run, {
          disabled: primary.disabled,
          className: "queue-primary icon-action",
          icon: primary.icon,
          spin: primary.spin,
          title: primary.label,
          ariaLabel: `${primary.label.replace("…", "")} ${item.name}`,
        }),
        queueDragControl(item, index, locked, row, items.length),
        button("Remove", () => send("queue.remove", { item_id: item.id }), {
          disabled: locked || removeProtected,
          className: "remove-action icon-action",
          icon: "trash-2",
          title: removeTitle,
          ariaLabel: `Remove ${item.name}`,
        }),
      );
      row.append(actions);
      queue.append(row);
    }
    const currentItem = items.find((item) => item.selected);
    if (queueFocus && currentItem?.id !== queueFocus.previousCurrentID) {
      queueFocus = null;
      currentRow?.scrollIntoView({ behavior: "smooth", block: "nearest" });
    }
  }
  function renderProgress() {
    const seek = byID("seek"),
      live = shownLive(),
      liveTimeline = byID("live-timeline");
    liveTimeline.hidden = !live;
    liveTimeline.dataset.active = String(
      live && state.has_session && playbackState() === "PLAYING",
    );
    byID("time").hidden = live;
    seek.hidden = live;
    text(
      "live-elapsed",
      live && state.has_session ? format(state.position) : "",
    );
    const sliderPosition = Math.min(
      seekPreview ?? state.position ?? 0,
      state.duration || 0,
    );
    const elapsedPosition = state.duration
      ? sliderPosition
      : (state.position ?? 0);
    text("time", `${format(elapsedPosition)} / ${format(state.duration)}`);
    seek.max = String(Math.max(0, state.duration || 0));
    seek.value = String(sliderPosition);
    seek.disabled = !canSeek();
    // Live streams never seek; keep the controls out of the way.
    for (const id of ["skip-back", "skip-forward"]) {
      byID(id).disabled = seek.disabled;
      byID(id).hidden = live;
    }
  }
  function canSeek() {
    return (
      connected &&
      state.has_session &&
      !!state.duration &&
      playbackState() !== "LOADING" &&
      playbackState() !== "STOPPING" &&
      !hasPending("player.seek")
    );
  }
  function skip(delta) {
    if (!canSeek() || shownLive()) return;
    const base = skipTarget ?? seekPreview ?? state.position ?? 0,
      // Stay short of the end so a forward skip never finishes the media.
      last = Math.max(0, (state.duration || 0) - 1);
    skipTarget = Math.min(Math.max(0, base + delta), last);
    seekPreview = skipTarget;
    renderProgress();
    clearTimeout(skipTimer);
    skipTimer = setTimeout(commitSkip, skipSettleMs);
  }
  function commitSkip() {
    if (skipTarget === null) return;
    const seconds = skipTarget;
    skipTarget = null;
    seekPreview = null;
    if (!canSeek() || !send("player.seek", { seconds })) renderProgress();
  }
  function renderAudioTracks() {
    const tracks = state.audio_tracks || [],
      section = byID("audio-selection"),
      select = byID("audio-track"),
      available =
        tracks.length > 1 && !!state.selected_media && !state.selected_live;
    section.hidden = !available;
    if (!available) return false;
    const defaultTrack = (tracks.find((track) => track.default) || tracks[0])
        .number,
      key = tracks
        .map((track) => `${track.number}:${track.default}:${track.label}`)
        .join("|");
    if (select.dataset.tracks !== key) {
      select.replaceChildren(
        ...tracks.map((track) =>
          option(
            String(track.number),
            track.number === defaultTrack
              ? `${track.label} (default)`
              : track.label,
          ),
        ),
      );
      select.dataset.tracks = key;
    }
    select.value = String(state.audio_track || defaultTrack);
    // The choice applies when casting starts; it cannot switch a live session.
    const locked =
      state.has_session &&
      playbackState() !== "STOPPED" &&
      state.active_media_name === state.selected_media_name;
    select.disabled =
      !connected ||
      shuttingDown ||
      locked ||
      hasPending("library.select_audio");
    select.title = locked
      ? "Stop playback to change the audio track"
      : !transcodeAvailable
        ? "FFmpeg unavailable"
        : "Other tracks are transcoded with FFmpeg";
    return true;
  }
  function renderPlayback() {
    const current = playbackState(),
      displayState = current.charAt(0) + current.slice(1).toLowerCase();
    text("playback-state", displayState);
    renderProgress();
    const title =
      current === "LOADING"
        ? state.selected_media_name
        : state.active_media_name || state.selected_media_name;
    text("now-playing-title", title || "Nothing playing");
    renderLive();
    // A device that refused volume keeps its controls off until it changes.
    if (
      volumeUnsupportedDevice &&
      volumeUnsupportedDevice !== currentDeviceID()
    )
      volumeUnsupportedDevice = "";
    // Idle AirPlay has no control channel: the server refuses volume until
    // playback starts, unlike DLNA and Chromecast.
    const volumePending = hasPending("player.volume"),
      volumeSupported = !volumeUnsupportedDevice,
      canControlVolume =
        connected &&
        volumeSupported &&
        (state.has_session ||
          (!!state.selected_device_id &&
            deviceByID(state.selected_device_id)?.protocol !== "AirPlay")),
      mute = byID("mute"),
      muteLabel = state.muted ? "Unmute" : "Mute";
    byID("volume-down").disabled = !canControlVolume || volumePending;
    byID("volume-up").disabled = !canControlVolume || volumePending;
    setButtonIcon(mute, "volume-x", muteLabel);
    mute.ariaPressed = String(!!state.muted);
    mute.disabled = !canControlVolume || hasPending("player.mute");
    const transcode = byID("transcode");
    transcode.checked = !!state.transcode;
    transcode.disabled =
      !connected || !transcodeAvailable || hasPending("player.transcode");
    transcode.title = transcodeAvailable ? "" : "FFmpeg unavailable";
    const mediaLabel = state.selected_media
        ? state.selected_media_name || "Current media"
        : "No media",
      subtitleLabel = state.selected_subtitle
        ? state.selected_subtitle_name || "Subtitle"
        : "None",
      clearSubtitle = byID("subtitle-clear"),
      subtitleSelection = byID("subtitle-selection"),
      selectionStatus = byID("selection-status"),
      hasSubtitle = !!state.selected_subtitle;
    text("media-selected", mediaLabel);
    text("subtitle-selected", subtitleLabel);
    byID("media-selected").title = mediaLabel;
    byID("subtitle-selected").title = subtitleLabel;
    clearSubtitle.hidden = !state.selected_subtitle;
    clearSubtitle.disabled = !connected || hasPending("library.clear_subtitle");
    subtitleSelection.hidden = !hasSubtitle;
    const hasDetails = renderAudioTracks() || hasSubtitle;
    selectionStatus.dataset.hasDetails = String(hasDetails);
    selectionStatus.open = hasDetails;
    const play = byID("play-toggle"),
      stop = byID("stop-button");
    let command = "player.play",
      label = "Play",
      disabled =
        !state.selected_media && !state.queue?.some((item) => item.selected);
    if (current === "PLAYING") {
      command = "player.pause";
      label = "Pause";
    } else if (current === "PAUSED") {
      command = "player.resume";
      label = "Resume";
    } else if (current === "LOADING") {
      label = "Starting…";
      disabled = true;
    } else if (current === "STOPPING") {
      label = "Stopping…";
      disabled = true;
    }
    const working = current === "LOADING" || current === "STOPPING";
    play.dataset.command = command;
    setButtonIcon(
      play,
      working ? "loader-circle" : current === "PLAYING" ? "pause" : "play",
      label,
      working,
    );
    play.disabled =
      !connected || shuttingDown || disabled || hasPending(command);
    stop.disabled =
      !connected ||
      shuttingDown ||
      (!state.has_session && current !== "LOADING") ||
      current === "STOPPING" ||
      hasPending("player.stop");
    const art = byID("artwork"),
      placeholder = byID("artwork-placeholder"),
      // A station previews its logo until playback supplies renderer artwork.
      artworkURL = state.artwork_id
        ? `/api/artwork/${encodeURIComponent(state.artwork_id)}.jpg`
        : (shownLive() && radio.station(shownStation())?.icon_url) || "";
    if (artworkURL) {
      art.src = artworkURL;
      art.hidden = false;
      placeholder.hidden = true;
    } else {
      art.removeAttribute("src");
      art.hidden = true;
      placeholder.hidden = false;
    }
  }
  function renderLive() {
    const live = shownLive(),
      station = shownStation(),
      streamTitle = live && state.has_session ? state.stream_title || "" : "",
      favorite = byID("player-favorite"),
      placeholder = byID("artwork-placeholder"),
      glyph = live ? "radio" : "note";
    byID("player-card").dataset.live = String(live);
    text("now-playing-label", live ? "Live radio" : "Now playing");
    text("stream-title-text", streamTitle);
    byID("stream-title-text").title = streamTitle;
    byID("stream-title").hidden = !streamTitle;
    if (placeholder.dataset.glyph !== glyph) {
      placeholder.dataset.glyph = glyph;
      if (live) placeholder.replaceChildren(icon("radio"));
      else placeholder.textContent = "♪";
    }
    favorite.hidden = !live || !station;
    if (!favorite.hidden) {
      const saved = radio.isFavorite(station),
        name = state.has_session
          ? state.active_media_name || state.selected_media_name
          : state.selected_media_name;
      setButtonIcon(
        favorite,
        "star",
        saved ? `Remove ${name} from favorites` : `Add ${name} to favorites`,
      );
      favorite.title = saved ? "Remove from favorites" : "Add to favorites";
      favorite.ariaPressed = String(saved);
      favorite.disabled =
        !connected ||
        [...pending.values()].some(
          (request) =>
            request?.type === "radio.favorite" &&
            request.payload?.station_id === station,
        );
    }
    radio.render();
  }
  function renderPolicy() {
    const p = state.policy || {};
    const deviceID = state.active_device_id || state.selected_device_id,
      gaplessSupported =
        state.devices.find((device) => device.id === deviceID)?.protocol ===
        "DLNA";
    byID("loop").checked = !!p.LoopSelected;
    byID("autoplay").checked = !!p.AutoPlayNext;
    byID("same-type").checked = !!p.AutoPlaySameType;
    byID("gapless").checked = !!p.GaplessEnabled;
    byID("torrent-subtitles").checked = !p.DisableTorrentSubtitles;
    byID("burn-subtitles").checked =
      transcodeAvailable && !!p.BurnChromecastSubtitles;
    byID("image-duration").value = String(
      normalizeImageDuration(p.ImageDurationSeconds ?? 10),
    );
    byID("same-type").disabled = !p.AutoPlayNext;
    byID("gapless").disabled = !p.AutoPlayNext || !gaplessSupported;
  }
  function playLibraryMedia(item) {
    const previousCurrentID =
      state.queue.find((queued) => queued.selected)?.id || "";
    const requestID = send("library.play", {
      root_id: selectedRoot,
      entry_id: item.id,
    });
    queueFocus = requestID ? { requestID, previousCurrentID } : null;
  }
  function selectLibrarySubtitle(item) {
    const requestID = send("library.select_subtitle", {
      root_id: selectedRoot,
      entry_id: item.id,
    });
    if (!requestID) return;
    state.selected_subtitle = true;
    state.selected_subtitle_name = item.name;
    renderPlayback();
  }
  function renderAll() {
    renderDevices();
    renderQueue();
    renderPlayback();
    renderPolicy();
    if (libraryEntries.length) renderLibrary();
  }
  function mergeSnapshot(payload) {
    Object.assign(state, payload);
    state.artwork_id = payload.artwork_id ?? "";
    state.selected_media_name = payload.selected_media_name ?? "";
    state.active_media_name = payload.active_media_name ?? "";
    state.stream_title = payload.stream_title ?? "";
    state.selected_station = payload.selected_station ?? "";
    state.active_station = payload.active_station ?? "";
    state.playback_state = payload.playback_state ?? state.playback_state;
    state.policy = payload.policy ?? state.policy;
    state.revision = payload.revision ?? state.revision;
    renderAll();
  }
  function protocolMismatch() {
    if (!reloaded) {
      sessionStorage.setItem("go2tv-protocol-reload", "1");
      location.reload();
    } else connection("Incompatible server", "error");
  }
  function handle(message) {
    if (message.protocol_version !== protocolVersion) {
      protocolMismatch();
      return;
    }
    const p = message.payload || {};
    switch (message.type) {
      case "state.snapshot":
        mergeSnapshot(p);
        break;
      case "state.devices":
        state.revision = p.revision ?? state.revision;
        state.devices = p.devices || [];
        renderDevices();
        renderPolicy();
        break;
      case "state.queue":
        state.revision = p.revision ?? state.revision;
        state.queue = p.queue || [];
        renderQueue();
        break;
      case "state.playback":
        const playback = {
          revision: p.revision ?? state.revision,
          playback_state: p.state ?? state.playback_state,
          position: p.position ?? state.position,
          duration: p.duration ?? state.duration,
          volume: p.volume ?? state.volume,
          muted: p.muted ?? state.muted,
          has_session: p.has_session ?? state.has_session,
          stream_title: p.stream_title ?? state.stream_title,
        };
        const progressChanged =
            state.position !== playback.position ||
            state.duration !== playback.duration,
          controlsChanged = [
            "playback_state",
            "volume",
            "muted",
            "has_session",
            "stream_title",
          ].some((key) => state[key] !== playback[key]),
          playbackStateChanged =
            state.playback_state !== playback.playback_state;
        Object.assign(state, playback);
        if (controlsChanged) renderPlayback();
        else if (progressChanged) renderProgress();
        if (playbackStateChanged) renderQueue();
        break;
      case "state.selection":
        const mediaChanged =
          (p.media !== undefined && p.media !== state.selected_media) ||
          (p.media_name !== undefined &&
            p.media_name !== state.selected_media_name) ||
          (p.media_type !== undefined && p.media_type !== state.media_type);
        Object.assign(state, {
          revision: p.revision ?? state.revision,
          selected_device_id: p.device_id ?? state.selected_device_id,
          selected_media: p.media ?? state.selected_media,
          selected_media_name: p.media_name ?? state.selected_media_name,
          selected_subtitle: p.subtitle ?? state.selected_subtitle,
          selected_subtitle_name:
            p.subtitle_name ?? state.selected_subtitle_name,
          transcode: p.transcode ?? state.transcode,
          media_type: p.media_type ?? state.media_type,
          artwork_id: p.artwork_id ?? state.artwork_id,
          selected_live: p.live ?? state.selected_live,
          selected_station: p.station ?? state.selected_station,
          audio_tracks: p.audio_tracks ?? state.audio_tracks,
          audio_track: p.audio_track ?? state.audio_track,
        });
        renderDevices();
        renderPlayback();
        renderPolicy();
        if (mediaChanged) renderLibrary();
        break;
      case "state.radio":
        radio.setLibrary(p);
        renderLive();
        break;
      case "state.policy":
        state.revision = p.revision ?? state.revision;
        state.policy = p.policy || state.policy;
        renderPolicy();
        break;
      case "state.airplay_pairing": {
        const previous = pairing.status;
        pairing = { status: "idle", ...p };
        if (pairingActive()) pairDialog = true;
        if (pairing.status === "idle") pairDialog = false;
        if (pairing.status === "paired" && previous !== "paired") {
          const retry =
            pairRetry?.device_id === pairing.device_id ? pairRetry : null;
          if (pairDialog)
            showToast(`Paired with ${pairing.device_name || "the device"}.`);
          pairDialog = false;
          pairRetry = null;
          if (retry) {
            const id = send(retry.type, retry.payload);
            if (id) pending.get(id).pairRetried = true;
          }
        }
        renderPairing();
        renderDevices();
        break;
      }
      case "pending":
        if (!pending.has(message.id)) pending.set(message.id, null);
        renderPending(pending.get(message.id));
        break;
      case "ack": {
        const request = pending.get(message.id);
        pending.delete(message.id);
        state.revision = p.revision ?? state.revision;
        if (request?.type === "queue.add_many")
          bulkAddToast(p, request.truncated || 0);
        if (request?.type === "radio.play" && !state.selected_device_id)
          showToast("Station ready. Choose a renderer, then press Play.");
        renderPending(request);
        if (request?.type?.startsWith("torrent.")) torrents.refresh();
        break;
      }
      case "error": {
        const request = pending.get(message.id),
          focusRetry = queueFocus?.requestID === message.id;
        pending.delete(message.id);
        state.revision = p.revision ?? state.revision;
        if (
          p.code === "conflict" &&
          request &&
          request.attempt < maxConflictRetries
        ) {
          const retryID = send(
            request.type,
            request.payload,
            request.attempt + 1,
          );
          if (retryID && request.truncated)
            pending.get(retryID).truncated = request.truncated;
          if (focusRetry)
            queueFocus = retryID ? { ...queueFocus, requestID: retryID } : null;
          break;
        }
        if (focusRetry) queueFocus = null;
        const target = deviceByID(state.selected_device_id);
        if (
          p.code === "pairing_required" &&
          request &&
          !request.pairRetried &&
          airplayEnabled &&
          target?.protocol === "AirPlay"
        ) {
          // Pair, then repeat the play once.
          startPairing(target.id, {
            type: request.type,
            payload: request.payload,
            device_id: target.id,
          });
          renderPending(request);
          break;
        }
        if (
          p.code === "unsupported" &&
          ["player.volume", "player.mute"].includes(request?.type)
        ) {
          volumeUnsupportedDevice = currentDeviceID();
          showToast("This device does not support volume control.", "error");
          renderPending(request);
          renderPlayback();
          break;
        }
        if (p.code === "canceled" && airplayStartTypes.has(request?.type)) {
          // A stop or a newer start replaced this one: nothing failed.
          renderPending(request);
          break;
        }
        if (request?.type === "airplay.pair_start" && !pairingActive()) {
          pairDialog = false;
          pairRetry = null;
        }
        showToast(
          p.code === "conflict"
            ? "The app kept changing. Please try that action again."
            : codeMessages[p.code] ||
                radioErrors[p.message] ||
                p.message ||
                p.code ||
                "Request failed",
          "error",
        );
        renderPending(request);
        break;
      }
      case "toast":
        showToast(p.message, p.level);
        break;
      case "server.shutdown":
        shuttingDown = true;
        connected = false;
        torrents.connection(false);
        pending.clear();
        clearTimeout(skipTimer);
        skipTarget = seekPreview = null;
        Object.assign(state, {
          playback_state: "STOPPED",
          has_session: false,
          position: 0,
          duration: 0,
          active_device_id: "",
          active_media_name: "",
          active_live: false,
          active_station: "",
          stream_title: "",
        });
        connection("Server stopped", "error");
        renderPending();
        break;
    }
  }
  function connect() {
    clearTimeout(reconnectTimer);
    pending.clear();
    queueFocus = null;
    connected = false;
    renderPending();
    connection("Connecting…");
    ws = new WebSocket(
      `${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/api/ws`,
    );
    ws.addEventListener("open", () => {
      connected = true;
      torrents.connection(true);
      connection("Connected", "connected");
      renderPending();
    });
    ws.addEventListener("close", () => {
      connected = false;
      torrents.connection(false);
      pending.clear();
      queueFocus = null;
      renderPending();
      if (!shuttingDown) connection("Reconnecting…", "error");
      reconnectTimer = setTimeout(reconnect, 1000);
    });
    ws.addEventListener("message", (event) => {
      try {
        handle(JSON.parse(event.data));
      } catch {
        showToast("Invalid server message", "error");
      }
    });
  }
  // Probes the server before reopening the socket so a restart with new
  // static assets reloads the page instead of running stale code against it.
  async function reconnect() {
    clearTimeout(reconnectTimer);
    try {
      const response = await fetch("/api/bootstrap", {
          headers: { Accept: "application/json" },
        }),
        bootstrap = await response.json();
      if (!response.ok) throw new Error();
      if (bootstrap.protocol_version !== protocolVersion) {
        protocolMismatch();
        return;
      }
      if (assetsHash && bootstrap.assets_hash !== assetsHash) {
        location.reload();
        return;
      }
      transcodeAvailable = !!bootstrap.features?.transcode;
      airplayEnabled = !!bootstrap.features?.airplay;
      pairing = bootstrap.airplay_pairing || { status: "idle" };
      if (pairingActive()) pairDialog = true;
      showDiscoveryNotice(bootstrap);
      torrents.configure(
        bootstrap.features,
        bootstrap.torrent,
        bootstrap.limits?.torrent_bytes,
      );
      radio.configure(bootstrap.features, bootstrap.radio);
      if (instanceID !== (bootstrap.instance_id || ""))
        await refreshLibrary(bootstrap);
      shuttingDown = false;
      connect();
    } catch {
      reconnectTimer = setTimeout(reconnect, 2000);
    }
  }
  async function findDirectory(parentID, name) {
    let cursor = "";
    do {
      const query = new URLSearchParams({
        root_id: selectedRoot,
        limit: "200",
      });
      if (parentID) query.set("parent_id", parentID);
      if (cursor) query.set("cursor", cursor);
      const response = await fetch(`/api/library?${query}`, {
          headers: { Accept: "application/json" },
        }),
        data = await response.json();
      if (!response.ok) return "";
      const match = (data.entries || []).find(
        (item) => item.kind === "directory" && item.name === name,
      );
      if (match) return match.id;
      cursor = data.cursor || "";
    } while (cursor);
    return "";
  }
  // Root and entry IDs are signed with per-process server secrets, so a
  // restarted server rejects every ID this page cached. Re-resolve the
  // current root and folder path by name to mint fresh IDs.
  async function refreshLibrary(bootstrap) {
    queueLimit = bootstrap.limits?.queue_items || queueLimit;
    const previousRootName = [...roots.children].find(
      (node) => node.value === selectedRoot,
    )?.textContent;
    roots.replaceChildren();
    for (const root of bootstrap.roots || [])
      roots.append(option(root.id, root.name));
    const sameRoot = [...roots.children].find(
      (node) => node.textContent === previousRootName,
    );
    if (sameRoot) roots.value = sameRoot.value;
    selectedRoot = roots.value;
    const path = parents;
    parents = [];
    let parentID = "";
    if (sameRoot)
      for (const crumb of path) {
        const nextID = await findDirectory(parentID, crumb.name);
        if (!nextID) break;
        parents.push({ id: nextID, name: crumb.name });
        parentID = nextID;
      }
    instanceID = bootstrap.instance_id || "";
    await browse(parentID);
  }
  function send(type, payload = {}, attempt = 0) {
    if (ws?.readyState !== WebSocket.OPEN) {
      showToast("Not connected", "error");
      return;
    }
    const id = String(++serial),
      clean = { ...payload };
    delete clean.expected_revision;
    pending.set(id, { type, payload: clean, attempt });
    renderPending(pending.get(id));
    // Starts go to the selected device, as on the server; only resuming a
    // pause stays on the active one.
    const resume =
        type === "player.play" &&
        state.has_session &&
        playbackState() === "PAUSED" &&
        (!clean.item_id ||
          (state.queue || []).some(
            (item) => item.id === clean.item_id && item.active,
          )),
      device = deviceByID(
        resume
          ? state.active_device_id
          : state.selected_device_id || currentDeviceID(),
      );
    if (airplayStartTypes.has(type) && device?.protocol === "AirPlay")
      // macOS holds the start until its user accepts go2tv.
      setTimeout(() => {
        if (pending.has(id))
          showToast(
            `Waiting for ${device.label}. Accept the AirPlay request on it if asked.`,
          );
      }, 4000);
    ws.send(
      JSON.stringify({
        protocol_version: protocolVersion,
        type,
        id,
        payload: { ...clean, expected_revision: state.revision },
      }),
    );
    return id;
  }
  function renderBreadcrumbs() {
    breadcrumbs.replaceChildren();
    const root = button("Library", () => {
      parents = [];
      browse();
    });
    if (!parents.length) root.ariaCurrent = "page";
    breadcrumbs.append(root);
    for (const [index, parent] of parents.entries()) {
      const crumb = button(parent.name, () => {
        parents = parents.slice(0, index + 1);
        browse(parent.id);
      });
      if (index === parents.length - 1) crumb.ariaCurrent = "page";
      breadcrumbs.append(crumb);
    }
    folderUp.hidden = !parents.length;
    if (parents.length) {
      const destination =
        parents.length > 1 ? parents[parents.length - 2].name : "Library";
      setButtonIcon(folderUp, "arrow-left", `Up to ${destination}`);
    }
  }
  function renderLibrary() {
    library.replaceChildren();
    if (libraryLoading || libraryRetry) {
      renderAddVisible(0);
      const status = document.createElement("li");
      status.className = "empty-state";
      if (libraryLoading) {
        status.className += " loading-state";
        status.textContent = "Loading folder…";
      } else {
        const message = document.createElement("p");
        message.textContent = "Could not load this folder.";
        status.append(message, button("Retry", libraryRetry));
      }
      library.append(status);
      return;
    }
    const entries = filteredEntries();
    renderAddVisible(playableEntries(entries).length);
    if (!entries.length) {
      const empty = document.createElement("li");
      empty.className = "empty-state";
      empty.textContent = byID("library-filter").value.trim()
        ? "No matches in this folder."
        : "This folder is empty.";
      library.append(empty);
      renderLoadMore();
      return;
    }
    for (const item of entries) {
      const row = document.createElement("li"),
        main = document.createElement("div"),
        copy = document.createElement("div"),
        label = document.createElement("strong"),
        meta = document.createElement("span");
      row.className = "library-row";
      const selected =
        item.kind !== "directory" &&
        !isSubtitle(item.name) &&
        state.selected_media &&
        item.name === state.selected_media_name;
      row.dataset.selected = String(selected);
      if (selected) row.ariaCurrent = "true";
      main.className = "entry-main";
      copy.className = "entry-copy";
      label.className = "entry-name";
      label.textContent = item.name;
      label.title = item.name;
      meta.className = "entry-meta";
      meta.textContent = entryMeta(item);
      copy.append(label, meta);
      if (item.thumbnail_url) main.append(mediaThumbnail(item));
      else {
        const icon = document.createElement("span");
        icon.className =
          item.kind === "directory" ? "entry-icon folder-icon" : "entry-icon";
        icon.ariaHidden = "true";
        if (item.kind !== "directory") icon.textContent = "CC";
        main.append(icon);
      }
      main.append(copy);
      row.append(main);
      if (item.kind === "directory")
        row.append(
          actionGroup(
            button(
              "Open",
              () => {
                parents.push({ id: item.id, name: item.name });
                browse(item.id);
              },
              { className: "primary-action" },
            ),
          ),
        );
      else if (isSubtitle(item.name))
        row.append(
          actionGroup(
            button("Use subtitle", () => selectLibrarySubtitle(item), {
              className: "primary-action",
            }),
          ),
        );
      else
        row.append(
          actionGroup(
            button("Play", () => playLibraryMedia(item), {
              className: "primary-action icon-action",
              icon: "play",
              title: "Play",
              ariaLabel: `Play ${item.name}`,
            }),
            button(
              "Add to playlist",
              () =>
                send("queue.add", { root_id: selectedRoot, entry_id: item.id }),
              {
                className: "icon-action",
                icon: "list-plus",
                title: "Add to playlist",
                ariaLabel: `Add ${item.name} to playlist`,
              },
            ),
          ),
        );
      library.append(row);
    }
    renderLoadMore();
  }
  function renderAddVisible(count) {
    const label = count
      ? `Add ${count} listed ${count === 1 ? "file" : "files"} to playlist`
      : "Add listed files to playlist";
    addVisible.disabled = !count;
    addVisible.title = label;
    addVisible.ariaLabel = label;
    addVisibleCount.hidden = !count;
    addVisibleCount.textContent = !count
      ? ""
      : count > 999
        ? "999+"
        : String(count);
  }
  function renderLoadMore() {
    if (!libraryCursor) return;
    const nav = document.createElement("li");
    nav.className = "browser-nav";
    const more = button("Load more", () => {
      more.disabled = true;
      browse(libraryParent, libraryCursor, true);
    });
    nav.append(more);
    library.append(nav);
  }
  async function browse(parentID = "", cursor = "", append = false) {
    const request = ++libraryRequest;
    const query = new URLSearchParams({ root_id: selectedRoot, limit: "200" });
    if (parentID) query.set("parent_id", parentID);
    if (cursor) query.set("cursor", cursor);
    if (!append) {
      libraryLoading = true;
      libraryRetry = null;
      renderLibrary();
    }
    try {
      const response = await fetch(`/api/library?${query}`, {
          headers: { Accept: "application/json" },
        }),
        data = await response.json();
      if (request !== libraryRequest) return;
      if (!response.ok) throw new Error(data.error || "Browse failed");
      libraryEntries = (
        append
          ? [...libraryEntries, ...(data.entries || [])]
          : data.entries || []
      ).sort(byName);
      libraryParent = parentID;
      libraryCursor = data.cursor || "";
      libraryLoading = false;
      renderBreadcrumbs();
      renderLibrary();
    } catch (error) {
      if (request !== libraryRequest) return;
      showToast(error.message, "error");
      libraryLoading = false;
      if (!append) libraryRetry = () => browse(parentID);
      renderLibrary();
    }
  }
  function sendPolicy(changed = "") {
    if (changed === "loop" && byID("loop").checked) {
      byID("autoplay").checked = false;
      byID("same-type").checked = false;
      byID("gapless").checked = false;
    } else if (changed === "autoplay" && byID("autoplay").checked)
      byID("loop").checked = false;
    const auto = byID("autoplay").checked,
      duration = normalizeImageDuration(byID("image-duration").value);
    byID("image-duration").value = String(duration);
    send("playback.policy", {
      policy: {
        LoopSelected: byID("loop").checked,
        AutoPlayNext: auto,
        AutoPlaySameType: auto && byID("same-type").checked,
        GaplessEnabled: auto && byID("gapless").checked,
        ImageDurationSeconds: duration,
        DisableTorrentSubtitles: !byID("torrent-subtitles").checked,
        BurnChromecastSubtitles: byID("burn-subtitles").checked,
      },
    });
  }
  async function boot() {
    const response = await fetch("/api/bootstrap", {
        headers: { Accept: "application/json" },
      }),
      bootstrap = await response.json();
    if (!response.ok) throw new Error(bootstrap.error || "Bootstrap failed");
    if (bootstrap.protocol_version !== protocolVersion) {
      protocolMismatch();
      return;
    }
    sessionStorage.removeItem("go2tv-protocol-reload");
    assetsHash = bootstrap.assets_hash || "";
    instanceID = bootstrap.instance_id || "";
    transcodeAvailable = !!bootstrap.features?.transcode;
    airplayEnabled = !!bootstrap.features?.airplay;
    pairing = bootstrap.airplay_pairing || { status: "idle" };
    if (pairingActive()) pairDialog = true;
    showDiscoveryNotice(bootstrap);
    torrents.configure(
      bootstrap.features,
      bootstrap.torrent,
      bootstrap.limits?.torrent_bytes,
    );
    queueLimit = bootstrap.limits?.queue_items || queueLimit;
    radio.configure(bootstrap.features, bootstrap.radio);
    mergeSnapshot(bootstrap.snapshot);
    roots.replaceChildren();
    for (const root of bootstrap.roots || [])
      roots.append(option(root.id, root.name));
    selectedRoot = roots.value;
    await browse();
    connect();
  }
  roots.addEventListener("change", () => {
    selectedRoot = roots.value;
    parents = [];
    browse();
  });
  folderUp.addEventListener("click", () => {
    if (!parents.length) return;
    parents.pop();
    browse(parents.at(-1)?.id || "");
  });
  addVisible.addEventListener("click", () => {
    const playable = playableEntries(filteredEntries());
    if (!playable.length || hasPending("queue.add_many")) return;
    const batch = playable.slice(0, queueLimit),
      id = send("queue.add_many", {
        root_id: selectedRoot,
        entry_ids: batch.map((item) => item.id),
      }),
      request = id && pending.get(id);
    if (request) request.truncated = playable.length - batch.length;
  });
  byID("refresh").addEventListener("click", () => send("devices.refresh"));
  byID("pair-device").addEventListener("click", () => {
    if (state.selected_device_id) startPairing(state.selected_device_id);
  });
  byID("pair-form").addEventListener("submit", (event) => {
    event.preventDefault?.();
    if (pairing.status === "failed") {
      const deviceID = pairing.device_id || pairTarget;
      if (deviceID) startPairing(deviceID, pairRetry);
      return;
    }
    if (pairing.status !== "enter_pin") return;
    const pin = byID("pair-pin");
    if (pairing.password) {
      // Passwords are sent as typed: spaces may be part of them.
      const value = String(pin.value || "");
      if (!value) {
        pairInputError = "Enter the password.";
        renderPairing();
        return;
      }
      pairInputError = "";
      pin.value = "";
      send("airplay.pair_pin", { pin: value });
      return;
    }
    const value = String(pin.value || "").trim();
    if (!/^[0-9]{4}$/.test(value)) {
      pairInputError = "Enter the 4 digits shown on the device.";
      renderPairing();
      return;
    }
    pairInputError = "";
    pin.value = "";
    send("airplay.pair_pin", { pin: value });
  });
  byID("pair-cancel").addEventListener("click", closePairing);
  byID("pair-modal").addEventListener("cancel", (event) => {
    event.preventDefault?.();
    closePairing();
  });
  byID("queue-clear").addEventListener("click", () => send("queue.clear"));
  let backToTopVisible;
  const updateBackToTop = () => {
    const visible = window.scrollY >= 400;
    if (visible === backToTopVisible) return;
    backToTopVisible = visible;
    backToTop.dataset.visible = String(visible);
    backToTop.ariaHidden = String(!visible);
    backToTop.tabIndex = visible ? 0 : -1;
  };
  window.addEventListener("scroll", updateBackToTop, { passive: true });
  backToTop.addEventListener("click", () =>
    window.scrollTo({ top: 0, behavior: "smooth" }),
  );
  updateBackToTop();
  deviceTrigger.addEventListener("click", () => {
    deviceMenuOpen = !deviceMenuOpen;
    renderDevices();
  });
  document.addEventListener("click", (event) => {
    if (deviceMenuOpen && !event.composedPath().includes(devicePicker)) {
      deviceMenuOpen = false;
      renderDevices();
    }
  });
  document.addEventListener("keydown", (event) => {
    if (deviceMenuOpen && event.key === "Escape") {
      deviceMenuOpen = false;
      renderDevices();
      deviceTrigger.focus();
    }
    const tag = String(event.target?.tagName || "").toUpperCase(),
      typing =
        ["INPUT", "SELECT", "TEXTAREA"].includes(tag) ||
        !!event.target?.isContentEditable;
    if (
      typing ||
      deviceMenuOpen ||
      event.altKey ||
      event.ctrlKey ||
      event.metaKey ||
      !["ArrowLeft", "ArrowRight"].includes(event.key) ||
      !canSeek()
    )
      return;
    event.preventDefault?.();
    skip(event.key === "ArrowLeft" ? -skipBackSeconds : skipForwardSeconds);
  });
  byID("skip-back").addEventListener("click", () => skip(-skipBackSeconds));
  byID("skip-forward").addEventListener("click", () =>
    skip(skipForwardSeconds),
  );
  byID("audio-track").addEventListener("change", (event) =>
    send("library.select_audio", { track: Number(event.target.value) || 0 }),
  );
  for (const node of document.querySelectorAll("[data-command]"))
    node.addEventListener("click", () => send(node.dataset.command));
  byID("seek").addEventListener("input", (event) => {
    seekPreview = Math.min(
      Math.max(0, Number(event.target.value) || 0),
      state.duration || 0,
    );
    renderProgress();
  });
  byID("seek").addEventListener("change", (event) => {
    seekPreview = Number(event.target.value);
    const requestID = send("player.seek", { seconds: seekPreview });
    seekPreview = null;
    if (!requestID) renderProgress();
  });
  byID("volume-down").addEventListener("click", () =>
    send("player.volume", { delta: -1 }),
  );
  byID("volume-up").addEventListener("click", () =>
    send("player.volume", { delta: 1 }),
  );
  byID("mute").addEventListener("click", () =>
    send("player.mute", { muted: !state.muted }),
  );
  byID("transcode").addEventListener("change", (event) =>
    send("player.transcode", { enabled: event.target.checked }),
  );
  byID("player-favorite").addEventListener("click", () => {
    const station = shownStation();
    if (station) radio.toggleFavorite(station);
  });
  byID("subtitle-clear").addEventListener("click", () =>
    send("library.clear_subtitle"),
  );
  byID("library-filter").addEventListener("input", renderLibrary);
  byID("artwork").addEventListener("error", () => {
    byID("artwork").hidden = true;
    byID("artwork-placeholder").hidden = false;
  });
  byID("artwork-modal-image").addEventListener("error", () => {
    showToast("Artwork unavailable", "error");
    closeArtwork();
  });
  byID("artwork-modal-close").addEventListener("click", closeArtwork);
  byID("artwork-modal").addEventListener("click", (event) => {
    if (event.target === byID("artwork-modal")) closeArtwork();
  });
  for (const id of [
    "loop",
    "autoplay",
    "same-type",
    "gapless",
    "image-duration",
    "torrent-subtitles",
    "burn-subtitles",
  ])
    byID(id).addEventListener("change", () => sendPolicy(id));
  byID("theme-toggle").addEventListener("click", () => {
    themeChoice =
      themeOrder[(themeOrder.indexOf(themeChoice) + 1) % themeOrder.length];
    localStorage.setItem("go2tv-theme", themeChoice);
    applyTheme();
  });
  prefersDark.addEventListener("change", () => {
    if (themeChoice === "auto") applyTheme();
  });
  applyTheme();
  boot().catch((error) => {
    connection("Unavailable", "error");
    showToast(error.message, "error");
  });
  return { state, pending, handle, send, browse };
}
