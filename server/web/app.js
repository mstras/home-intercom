/* Home Intercom web client.
 * - WebSocket to the server for presence, call signaling and live announcements
 * - Push-to-talk: MediaRecorder -> POST /api/announce -> speakers + devices
 * - Calls: WebRTC audio, peer to peer; the server only relays signaling
 * - Room station mode: wake lock, big controls, auto-answer (drop in)
 */
(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const LS = {
    get(k, d) { try { const v = localStorage.getItem("intercom." + k); return v === null ? d : JSON.parse(v); } catch { return d; } },
    set(k, v) { try { localStorage.setItem("intercom." + k, JSON.stringify(v)); } catch {} },
  };
  const h = (tag, attrs = {}, ...kids) => {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === false || v === null || v === undefined) continue;
      if (k === "class") el.className = v;
      else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
      else if (k === "html") el.innerHTML = v; // only used with static SVG strings
      else el.setAttribute(k, v === true ? "" : v);
    }
    for (const kid of kids.flat()) if (kid !== null && kid !== undefined && kid !== false) el.append(kid.nodeType ? kid : String(kid));
    return el;
  };
  const randId = (n = 16) => {
    const a = new Uint8Array(n); crypto.getRandomValues(a);
    return Array.from(a, (b) => "abcdefghijklmnopqrstuvwxyz0123456789"[b % 36]).join("");
  };

  const ICON = {
    speaker: '<svg viewBox="0 0 24 24" fill="none"><rect x="6" y="2.5" width="12" height="19" rx="3" stroke="currentColor" stroke-width="2"/><circle cx="12" cy="14" r="3.2" stroke="currentColor" stroke-width="2"/><circle cx="12" cy="7" r="1.2" fill="currentColor"/></svg>',
    phone: '<svg viewBox="0 0 24 24" fill="none"><rect x="7" y="2.5" width="10" height="19" rx="2.5" stroke="currentColor" stroke-width="2"/><path d="M11 18.5h2" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>',
    station: '<svg viewBox="0 0 24 24" fill="none"><rect x="3" y="4.5" width="18" height="13" rx="2.5" stroke="currentColor" stroke-width="2"/><path d="M9 21h6" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>',
    group: '<svg viewBox="0 0 24 24" fill="none"><rect x="3" y="3" width="7.5" height="7.5" rx="2" stroke="currentColor" stroke-width="2"/><rect x="13.5" y="3" width="7.5" height="7.5" rx="2" stroke="currentColor" stroke-width="2"/><rect x="3" y="13.5" width="7.5" height="7.5" rx="2" stroke="currentColor" stroke-width="2"/><rect x="13.5" y="13.5" width="7.5" height="7.5" rx="2" stroke="currentColor" stroke-width="2"/></svg>',
    home: '<svg viewBox="0 0 24 24" fill="none"><path d="M4 11 12 4l8 7v9H4z" stroke="currentColor" stroke-width="2" stroke-linejoin="round"/></svg>',
    call: '<svg viewBox="0 0 24 24" fill="none"><path d="M5 4h3l2 5-2.5 1.5a11 11 0 0 0 6 6L15 14l5 2v3a2 2 0 0 1-2 2A16 16 0 0 1 3 6a2 2 0 0 1 2-2" fill="currentColor"/></svg>',
  };

  // ------------------------------------------------------------ state --
  const S = {
    deviceId: LS.get("device", null),
    name: LS.get("name", ""),
    station: LS.get("station", false),
    autoAnswer: LS.get("autoAnswer", false),
    selected: new Set(LS.get("targets", ["all"])),
    config: null,
    targets: { speakers: [], devices: [], groups: [], scan: {} },
    history: [],
    ws: null, wsOK: false, wsRetry: 0,
    call: null,      // { id, peerId, peerName, dir: "out"|"in", state, pc, local, pendingIce, started, timer }
    audioCtx: null, audioUnlocked: false,
    groupsDraft: null,
  };
  if (!S.deviceId) { S.deviceId = randId(16); LS.set("device", S.deviceId); }

  const platform = (() => {
    const ua = navigator.userAgent;
    if (/iPad|Macintosh/.test(ua) && navigator.maxTouchPoints > 1) return "ipad";
    if (/iPhone/.test(ua)) return "iphone";
    if (/Android/.test(ua)) return "android";
    if (/Mac/.test(ua)) return "mac";
    if (/Windows/.test(ua)) return "windows";
    return "web";
  })();

  // ------------------------------------------------------------ toast --
  function toast(msg, bad = false, ms = 4000) {
    const t = h("div", { class: "toast" + (bad ? " bad" : "") }, msg);
    $("toasts").append(t);
    setTimeout(() => t.remove(), ms);
  }

  async function api(path, opts = {}) {
    const res = await fetch(path, { credentials: "same-origin", ...opts });
    if (res.status === 401) { location.href = "/login?next=" + encodeURIComponent(location.pathname); throw new Error("signed out"); }
    const ct = res.headers.get("content-type") || "";
    const body = ct.includes("json") ? await res.json() : null;
    if (!res.ok) throw new Error((body && body.error) || res.statusText);
    return body;
  }
  const jsonOpts = (method, body) => ({ method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });

  // ------------------------------------------------------------ audio --
  function ensureAudio() {
    if (!S.audioCtx) {
      const AC = window.AudioContext || window.webkitAudioContext;
      if (AC) S.audioCtx = new AC();
    }
    if (S.audioCtx && S.audioCtx.state === "suspended") S.audioCtx.resume();
    if (!S.audioUnlocked) {
      // Prime the <audio> elements inside a user gesture (iOS autoplay rules).
      for (const el of [$("clipAudio"), $("remoteAudio")]) { try { el.muted = true; el.play().catch(() => {}); el.pause(); el.muted = false; } catch {} }
      S.audioUnlocked = true;
      $("audioBanner").hidden = true;
    }
  }
  document.addEventListener("pointerdown", ensureAudio, { capture: true });
  document.addEventListener("keydown", ensureAudio, { capture: true });

  function tone(freqs, durs, gain = 0.18) {
    const ctx = S.audioCtx; if (!ctx) return;
    let t = ctx.currentTime + 0.02;
    freqs.forEach((f, i) => {
      const d = durs[i] ?? durs[0];
      if (f > 0) {
        const o = ctx.createOscillator(), g = ctx.createGain();
        o.frequency.value = f; o.type = "sine";
        g.gain.setValueAtTime(0, t); g.gain.linearRampToValueAtTime(gain, t + 0.01); g.gain.exponentialRampToValueAtTime(0.0001, t + d);
        o.connect(g).connect(ctx.destination); o.start(t); o.stop(t + d + 0.02);
      }
      t += d;
    });
  }
  let ringTimer = null;
  function startRingtone() {
    stopRingtone();
    const ring = () => tone([880, 660, 880, 660], [0.18, 0.18, 0.18, 0.5], 0.22);
    ring(); ringTimer = setInterval(ring, 2200);
    if (navigator.vibrate) navigator.vibrate([400, 200, 400]);
  }
  function stopRingtone() { if (ringTimer) clearInterval(ringTimer); ringTimer = null; }

  // ------------------------------------------------------- websocket --
  function connect() {
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${proto}//${location.host}/ws?device=${S.deviceId}`);
    S.ws = ws;
    ws.onopen = () => {
      S.wsOK = true; S.wsRetry = 0; setConn();
      wsSend({ t: "hello", name: S.name, station: S.station, autoAnswer: S.autoAnswer, platform });
    };
    ws.onclose = () => {
      S.wsOK = false; setConn();
      const wait = Math.min(15000, 500 * 2 ** S.wsRetry++);
      setTimeout(connect, wait);
    };
    ws.onerror = () => {};
    ws.onmessage = (ev) => { let m; try { m = JSON.parse(ev.data); } catch { return; } onMessage(m); };
  }
  function wsSend(m) { if (S.ws && S.ws.readyState === 1) S.ws.send(JSON.stringify(m)); }
  setInterval(() => wsSend({ t: "ping" }), 20000);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible" && (!S.ws || S.ws.readyState > 1)) { S.wsRetry = 0; connect(); }
    if (document.visibilityState === "visible" && S.station) wakeLock();
  });

  function setConn() {
    const c = $("conn");
    c.className = "conn " + (S.wsOK ? "ok" : "bad");
    $("connText").textContent = S.wsOK ? "Online" : "Offline";
  }

  function onMessage(m) {
    switch (m.t) {
      case "presence": S.targets.devices = m.devices || []; renderAll(); break;
      case "targets-changed": loadTargets(); break;
      case "history": upsertHistory(m.entry); break;
      case "announce": playAnnouncement(m); break;
      case "ringing": if (S.call && S.call.id === m.callId) setCallStatus(m.online ? "Ringing…" : "Ringing (sent a notification)…"); break;
      case "ring": incomingCall(m); break;
      case "accepted": if (S.call && S.call.id === m.callId) callerStartRTC(); break;
      case "signal": if (S.call && S.call.id === m.callId) onSignal(m.data); break;
      case "call-failed": if (S.call && S.call.id === m.callId) endCall(failText(m.reason)); break;
      case "call-ended": if (S.call && S.call.id === m.callId) endCall(endText(m.reason)); break;
    }
  }
  const failText = (r) => ({ busy: "Busy on another call", offline: "That device is offline", unknown: "Unknown device", invalid: "Couldn't place the call" }[r] || "Call failed");
  const endText = (r) => ({ declined: "Declined", "no-answer": "No answer", hangup: "Call ended", cancelled: "Missed call", disconnected: "Connection lost", gone: "Call no longer available" }[r] || "Call ended");

  // ---------------------------------------------------------- targets --
  async function loadTargets() {
    try {
      const t = await api("/api/targets");
      S.targets = { speakers: t.speakers || [], devices: t.devices || [], groups: t.groups || [], scan: t.scan || {} };
      renderAll();
    } catch (e) { console.warn(e); }
  }
  async function loadHistory() {
    try { S.history = await api("/api/history"); renderHistory(); } catch {}
  }
  function upsertHistory(e) {
    const i = S.history.findIndex((x) => x.id === e.id);
    if (i >= 0) S.history[i] = e; else S.history.unshift(e);
    S.history = S.history.slice(0, 50);
    renderHistory();
    if (e.__mine) return;
  }

  const visibleSpeakers = () => S.targets.speakers.filter((s) => !s.hidden);
  const otherDevices = () => S.targets.devices.filter((d) => d.id !== S.deviceId);

  function validSelection() {
    const ids = new Set(["all", "all-speakers", "all-devices"]);
    S.targets.groups.forEach((g) => ids.add("group:" + g.id));
    visibleSpeakers().forEach((s) => ids.add(s.id));
    otherDevices().forEach((d) => ids.add("device:" + d.id));
    for (const id of [...S.selected]) if (!ids.has(id)) S.selected.delete(id);
    if (!S.selected.size) S.selected.add("all");
  }

  function chip(id, label, icon, extra) {
    const on = S.selected.has(id);
    return h("button", { class: "chip" + (on ? " on" : ""), type: "button", onclick: () => {
      if (id === "all") { S.selected.clear(); S.selected.add("all"); }
      else { S.selected.delete("all"); S.selected.has(id) ? S.selected.delete(id) : S.selected.add(id); }
      if (!S.selected.size) S.selected.add("all");
      LS.set("targets", [...S.selected]); renderTargets();
    } }, extra || null, h("span", { html: ICON[icon] }), label);
  }

  function renderTargets() {
    validSelection();
    const box = $("targets"); box.replaceChildren();
    box.append(h("div", { class: "chips" }, chip("all", "Everywhere", "home"),
      S.targets.groups.map((g) => chip("group:" + g.id, g.name, "group"))));
    const sp = visibleSpeakers();
    if (sp.length) {
      box.append(h("div", { class: "chip-label" }, "Speakers"));
      box.append(h("div", { class: "chips" }, sp.map((s) => chip(s.id, s.label, s.is_group ? "group" : "speaker"))));
    }
    const devs = otherDevices();
    if (devs.length) {
      box.append(h("div", { class: "chip-label" }, "Phones & stations"));
      box.append(h("div", { class: "chips" }, devs.map((d) =>
        chip("device:" + d.id, d.name, d.station ? "station" : "phone", h("span", { class: "st" + (d.online ? " on" : "") })))));
    }
    if (!sp.length && !devs.length) {
      box.append(h("div", { class: "empty" }, S.targets.scan && S.targets.scan.last && !String(S.targets.scan.last).startsWith("0001")
        ? "No speakers found yet. Make sure the server uses host networking."
        : "Looking for speakers…"));
    }
  }

  // ------------------------------------------------------ push to talk --
  const PTT = { stream: null, rec: null, chunks: [], started: 0, timer: null, locked: false, releaseTimer: null, analyser: null, raf: 0, sending: false };
  const MAX_SECONDS = 60;

  async function getMic() {
    if (PTT.stream && PTT.stream.getAudioTracks().some((t) => t.readyState === "live")) return PTT.stream;
    PTT.stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true } });
    return PTT.stream;
  }
  function scheduleMicRelease() {
    clearTimeout(PTT.releaseTimer);
    PTT.releaseTimer = setTimeout(() => {
      if (PTT.rec || S.call) return;
      PTT.stream && PTT.stream.getTracks().forEach((t) => t.stop()); PTT.stream = null;
    }, 30000);
  }
  function pickMime() {
    for (const t of ["audio/webm;codecs=opus", "audio/mp4", "audio/webm", "audio/ogg;codecs=opus"]) {
      if (window.MediaRecorder && MediaRecorder.isTypeSupported && MediaRecorder.isTypeSupported(t)) return t;
    }
    return "";
  }

  async function startRecording() {
    if (PTT.rec || PTT.sending) return;
    if (!window.isSecureContext || !navigator.mediaDevices) { toast("The microphone needs HTTPS. Open the intercom through its HTTPS address.", true); return; }
    const btn = $("ptt");
    btn.classList.add("busy"); $("pttHint").textContent = "Getting the microphone…";
    let stream;
    try { stream = await getMic(); } catch (e) { btn.classList.remove("busy"); $("pttHint").textContent = "Microphone blocked. Allow it in your browser settings."; return; }
    btn.classList.remove("busy");
    if (!PTT.wantRecording) { $("pttHint").textContent = hintIdle(); scheduleMicRelease(); return; } // released before mic was ready
    const mime = pickMime();
    PTT.chunks = [];
    PTT.rec = new MediaRecorder(stream, mime ? { mimeType: mime } : undefined);
    PTT.rec.ondataavailable = (e) => { if (e.data && e.data.size) PTT.chunks.push(e.data); };
    PTT.rec.onstop = sendRecording;
    PTT.rec.start(250);
    PTT.started = Date.now();
    btn.classList.add("rec");
    tone([880], [0.08], 0.12);
    meter(stream);
    PTT.timer = setInterval(() => {
      const s = (Date.now() - PTT.started) / 1000;
      $("pttHint").textContent = `Recording ${s.toFixed(0)}s, ${PTT.locked ? "tap to send" : "release to send"}`;
      if (s >= MAX_SECONDS) stopRecording();
    }, 200);
  }
  function stopRecording(cancel = false) {
    PTT.wantRecording = false;
    clearInterval(PTT.timer); cancelAnimationFrame(PTT.raf);
    $("ptt").classList.remove("rec"); $("ptt").style.boxShadow = "";
    PTT.locked = false;
    if (!PTT.rec) return;
    PTT.cancel = cancel;
    if (PTT.rec.state !== "inactive") PTT.rec.stop();
  }
  function meter(stream) {
    if (!S.audioCtx) return;
    try {
      const src = S.audioCtx.createMediaStreamSource(stream);
      const an = S.audioCtx.createAnalyser(); an.fftSize = 512; src.connect(an);
      const data = new Uint8Array(an.fftSize);
      const loop = () => {
        an.getByteTimeDomainData(data);
        let peak = 0; for (const v of data) peak = Math.max(peak, Math.abs(v - 128));
        $("ptt").style.boxShadow = `0 0 0 ${Math.min(26, peak / 2.5)}px rgba(217,45,32,.25)`;
        PTT.raf = requestAnimationFrame(loop);
      };
      loop();
    } catch {}
  }
  async function sendRecording() {
    const rec = PTT.rec; PTT.rec = null;
    scheduleMicRelease();
    const dur = (Date.now() - PTT.started) / 1000;
    if (PTT.cancel) { $("pttHint").textContent = "Cancelled"; return; }
    if (dur < 0.6 || !PTT.chunks.length) { $("pttHint").textContent = "Too short. Hold the button while you talk."; return; }
    const blob = new Blob(PTT.chunks, { type: rec.mimeType || "audio/webm" });
    const fd = new FormData();
    fd.append("audio", blob, "talk." + (blob.type.includes("mp4") ? "m4a" : "webm"));
    fd.append("targets", [...S.selected].join(","));
    fd.append("from", S.deviceId);
    const ch = $("pttChime").value; if (ch) fd.append("chime", ch);
    PTT.sending = true; $("ptt").classList.add("busy"); $("pttHint").textContent = "Sending…";
    try {
      const entry = await api("/api/announce", { method: "POST", body: fd });
      upsertHistory(entry);
      $("pttHint").textContent = "Sent to " + entry.targets.join(", ");
      tone([660, 990], [0.07, 0.1], 0.1);
    } catch (e) { $("pttHint").textContent = hintIdle(); toast("Couldn't send: " + e.message, true); }
    finally { PTT.sending = false; $("ptt").classList.remove("busy"); }
  }
  const hintIdle = () => "Hold to talk, or tap to start and tap again to send";

  function bindPTT() {
    const btn = $("ptt");
    let downAt = 0;
    btn.addEventListener("contextmenu", (e) => e.preventDefault());
    btn.addEventListener("pointerdown", (e) => {
      e.preventDefault(); ensureAudio();
      if (PTT.locked) { stopRecording(); return; }
      try { btn.setPointerCapture(e.pointerId); } catch {}
      downAt = Date.now(); PTT.wantRecording = true;
      startRecording();
    });
    const up = () => {
      if (!downAt) return;
      const held = Date.now() - downAt; downAt = 0;
      if (held < 350) { // a tap: keep recording until the next tap
        PTT.locked = true;
        if (!PTT.rec) PTT.wantRecording = true;
        return;
      }
      stopRecording();
    };
    btn.addEventListener("pointerup", up);
    btn.addEventListener("pointercancel", () => { if (downAt) { downAt = 0; stopRecording(true); } });
    // Space bar = push to talk on desktops.
    let spaceDown = false;
    document.addEventListener("keydown", (e) => {
      if (e.code !== "Space" || spaceDown || isTyping(e)) return;
      e.preventDefault(); spaceDown = true; PTT.wantRecording = true; startRecording();
    });
    document.addEventListener("keyup", (e) => { if (e.code === "Space" && spaceDown) { spaceDown = false; stopRecording(); } });
  }
  const isTyping = (e) => /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);

  async function sendText() {
    const text = $("ttsText").value.trim();
    if (!text) return;
    $("ttsSend").disabled = true;
    try {
      const entry = await api("/api/announce", jsonOpts("POST", { targets: [...S.selected], text, chime: $("ttsChime").value, from: S.deviceId }));
      upsertHistory(entry); $("ttsText").value = ""; toast("Announcing to " + entry.targets.join(", "));
    } catch (e) { toast("Couldn't announce: " + e.message, true); }
    finally { $("ttsSend").disabled = false; }
  }
  async function sendChime(name) {
    try {
      const entry = await api("/api/announce", jsonOpts("POST", { targets: [...S.selected], chime: name, from: S.deviceId }));
      upsertHistory(entry); toast(`${cap(name)} → ${entry.targets.join(", ")}`);
    } catch (e) { toast("Couldn't play chime: " + e.message, true); }
  }
  const cap = (s) => s.charAt(0).toUpperCase() + s.slice(1);

  // ------------------------------------------------- incoming announce --
  let annTimer = null;
  function playAnnouncement(m) {
    $("annFrom").textContent = m.from ? `${m.from}` : "Announcement";
    $("annText").textContent = m.text || (m.kind === "chime" ? "Chime" : "Voice message");
    $("announceBanner").hidden = false;
    const el = $("clipAudio");
    el.src = m.clip;
    const play = el.play();
    $("annPlay").hidden = true;
    if (play) play.catch(() => { // autoplay blocked: offer a button
      $("annPlay").hidden = false;
      $("annPlay").onclick = () => { ensureAudio(); el.play(); $("annPlay").hidden = true; };
      if (!S.audioUnlocked) $("audioBanner").hidden = false;
    });
    clearTimeout(annTimer);
    el.onended = () => { annTimer = setTimeout(() => ($("announceBanner").hidden = true), 2500); };
    annTimer = setTimeout(() => ($("announceBanner").hidden = true), 60000);
  }
  $("announceBanner").addEventListener("click", (e) => { if (e.target.id !== "annPlay") $("announceBanner").hidden = true; });

  // ------------------------------------------------------------- calls --
  function iceServers() { return (S.config && S.config.iceServers) || []; }

  function showCall() {
    const c = S.call; if (!c) { $("callOverlay").hidden = true; return; }
    $("callOverlay").hidden = false;
    $("callName").textContent = c.peerName || "Unknown";
    $("callAvatar").textContent = (c.peerName || "?").trim().charAt(0).toUpperCase();
    $("callAvatar").classList.toggle("pulse", c.state !== "active");
    $("callIncoming").hidden = !(c.dir === "in" && c.state === "ringing");
    $("callActive").hidden = c.dir === "in" && c.state === "ringing";
  }
  function setCallStatus(s) { $("callStatus").textContent = s; }

  async function placeCall(dev) {
    if (S.call) return;
    if (!window.isSecureContext || !navigator.mediaDevices) { toast("Calls need HTTPS. Open the intercom through its HTTPS address.", true); return; }
    ensureAudio();
    S.call = { id: "c" + randId(15), peerId: dev.id, peerName: dev.name, dir: "out", state: "ringing", pendingIce: [] };
    showCall(); setCallStatus("Getting the microphone…");
    try { S.call.local = await getMic(); }
    catch { endCall("Microphone blocked"); return; }
    if (!S.call) return;
    setCallStatus(dev.auto_answer ? "Dropping in…" : "Calling…");
    wsSend({ t: "call", to: dev.id, callId: S.call.id });
  }

  function incomingCall(m) {
    if (S.call) {
      if (S.call.id !== m.callId) wsSend({ t: "decline", callId: m.callId });
      return;
    }
    S.call = { id: m.callId, peerId: m.from, peerName: m.fromName, dir: "in", state: "ringing", pendingIce: [], dropIn: m.dropIn };
    showCall();
    if (m.dropIn) { setCallStatus("Dropping in…"); acceptCall(true); return; }
    setCallStatus("Incoming call"); startRingtone();
    if (document.visibilityState !== "visible" && "Notification" in window && Notification.permission === "granted") {
      navigator.serviceWorker && navigator.serviceWorker.ready.then((r) => r.showNotification("Intercom call", { body: `${m.fromName} is calling`, tag: "call", requireInteraction: true, data: { url: "/" } })).catch(() => {});
    }
  }

  async function acceptCall(auto = false) {
    const c = S.call; if (!c) return;
    stopRingtone();
    if (auto) tone([523, 784], [0.12, 0.25], 0.15);
    setCallStatus("Connecting…");
    try { c.local = await getMic(); }
    catch { wsSend({ t: "decline", callId: c.id }); endCall("Microphone blocked"); return; }
    if (S.call !== c) return;
    c.state = "connecting";
    newPeer(c);
    showCall();
    wsSend({ t: "accept", callId: c.id });
  }

  function newPeer(c) {
    const pc = new RTCPeerConnection({ iceServers: iceServers() });
    c.pc = pc;
    c.local.getAudioTracks().forEach((t) => { t.enabled = true; pc.addTrack(t, c.local); });
    pc.onicecandidate = (e) => { if (e.candidate) wsSend({ t: "signal", callId: c.id, data: { candidate: e.candidate } }); };
    pc.ontrack = (e) => {
      const el = $("remoteAudio");
      el.srcObject = e.streams[0] || new MediaStream([e.track]);
      el.play().catch(() => { $("audioBanner").hidden = false; });
    };
    pc.onconnectionstatechange = () => {
      if (S.call !== c) return;
      const st = pc.connectionState;
      if (st === "connected") markActive(c);
      else if (st === "failed") { wsSend({ t: "hangup", callId: c.id }); endCall("Couldn't connect audio. Remote calls need a TURN server."); }
      else if (st === "disconnected") setCallStatus("Reconnecting…");
    };
    return pc;
  }

  function markActive(c) {
    if (c.state === "active") return;
    c.state = "active"; c.started = Date.now(); showCall();
    clearInterval(c.timer);
    const tick = () => { const s = Math.floor((Date.now() - c.started) / 1000); setCallStatus(`${c.dropIn ? "Dropped in · " : ""}${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`); };
    tick(); c.timer = setInterval(tick, 1000);
  }

  async function callerStartRTC() {
    const c = S.call; if (!c || c.dir !== "out") return;
    setCallStatus("Connecting…"); c.state = "connecting";
    const pc = newPeer(c);
    const offer = await pc.createOffer();
    await pc.setLocalDescription(offer);
    wsSend({ t: "signal", callId: c.id, data: { sdp: pc.localDescription } });
  }

  async function onSignal(d) {
    const c = S.call; if (!c || !c.pc) { if (c && d.candidate) c.pendingIce.push(d.candidate); return; }
    const pc = c.pc;
    try {
      if (d.sdp) {
        await pc.setRemoteDescription(d.sdp);
        for (const cand of c.pendingIce.splice(0)) await pc.addIceCandidate(cand).catch(() => {});
        if (d.sdp.type === "offer") {
          const ans = await pc.createAnswer();
          await pc.setLocalDescription(ans);
          wsSend({ t: "signal", callId: c.id, data: { sdp: pc.localDescription } });
        }
      } else if (d.candidate) {
        if (pc.remoteDescription) await pc.addIceCandidate(d.candidate).catch(() => {});
        else c.pendingIce.push(d.candidate);
      }
    } catch (e) { console.warn("signal", e); }
  }

  function hangup() {
    const c = S.call; if (!c) return;
    wsSend({ t: c.dir === "in" && c.state === "ringing" ? "decline" : "hangup", callId: c.id });
    endCall("Call ended");
  }

  function endCall(msg) {
    const c = S.call; if (!c) return;
    stopRingtone();
    clearInterval(c.timer);
    try { c.pc && c.pc.close(); } catch {}
    $("remoteAudio").srcObject = null;
    S.call = null;
    setCallStatus(msg || "Call ended");
    $("callIncoming").hidden = true; $("callActive").hidden = true;
    $("callAvatar").classList.remove("pulse");
    tone([660, 440], [0.12, 0.2], 0.12);
    setTimeout(() => { if (!S.call) $("callOverlay").hidden = true; }, 1400);
    $("callMute").classList.remove("on"); $("muteLabel").textContent = "Mute";
    scheduleMicRelease();
  }

  $("callAccept").onclick = () => { ensureAudio(); acceptCall(false); };
  $("callDecline").onclick = hangup;
  $("callHangup").onclick = hangup;
  $("callMute").onclick = () => {
    const c = S.call; if (!c || !c.local) return;
    const tracks = c.local.getAudioTracks();
    const muted = tracks.some((t) => t.enabled);
    tracks.forEach((t) => (t.enabled = !muted));
    $("callMute").classList.toggle("on", muted);
    $("muteLabel").textContent = muted ? "Unmute" : "Mute";
  };

  // ----------------------------------------------------------- render --
  function deviceSub(d) {
    const bits = [];
    bits.push(d.online ? (d.busy ? "On a call" : "Online") : d.push ? "Offline · will get a notification" : "Offline");
    return bits.join(" · ");
  }

  function renderDevices() {
    const list = $("deviceList"); list.replaceChildren();
    const devs = otherDevices();
    if (!devs.length) { list.append(h("div", { class: "empty" }, "No other devices yet. Open the intercom on another phone or tablet and sign in.")); return; }
    for (const d of devs) {
      const canCall = (d.online || d.push) && !d.busy;
      list.append(h("div", { class: "item" },
        h("div", { class: "ic", html: d.station ? ICON.station : ICON.phone }),
        h("div", { class: "main" },
          h("div", { class: "name" }, d.name, d.station ? h("span", { class: "badge accent" }, "Station") : null),
          h("div", { class: "sub" }, deviceSub(d))),
        h("button", { class: "btn sm " + (canCall ? "ok" : ""), disabled: !canCall, onclick: () => placeCall(d) }, d.auto_answer ? "Drop in" : "Call")));
    }
    // station quick-call buttons
    const sc = $("stationCalls"); sc.replaceChildren();
    for (const d of devs.filter((x) => x.online || x.push)) {
      sc.append(h("button", { class: "btn", disabled: d.busy, onclick: () => placeCall(d) }, h("span", { html: ICON.call, style: "width:18px;height:18px;display:inline-flex" }), d.name));
    }
    $("stationCallsCard").hidden = !S.station || !sc.children.length;
  }

  const statusBadge = (r) => {
    const map = { played: ["ok", "played"], delivered: ["ok", "delivered"], pushed: ["accent", "notified"], offline: ["warn", "offline"], error: ["bad", "error"], pending: ["", "…"] };
    const [cls, txt] = map[r.status] || ["", r.status];
    return h("span", { class: "badge " + cls, title: r.error || "" }, `${r.name} ${txt}`);
  };

  function renderHistory() {
    const list = $("historyList"); list.replaceChildren();
    if (!S.history.length) { list.append(h("div", { class: "empty" }, "Nothing yet. Announcements show up here with where they played.")); return; }
    for (const e of S.history) {
      const when = new Date(e.time);
      const what = e.kind === "tts" ? `“${e.text}”` : e.kind === "chime" ? `${cap(e.chime || "chime")} chime` : `Voice message (${Math.round(e.seconds)}s)`;
      list.append(h("div", { class: "item" },
        h("button", { class: "btn sm", title: "Play", onclick: () => { ensureAudio(); const a = $("clipAudio"); a.src = "/clips/" + e.clip_id + ".mp3"; a.play().catch(() => toast("This clip is no longer available", true)); } }, "▶"),
        h("div", { class: "main" },
          h("div", { class: "name" }, what),
          h("div", { class: "sub" }, `${e.from || "Someone"} → ${(e.targets || []).join(", ")} · ${when.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}${sameDay(when) ? "" : " " + when.toLocaleDateString()}`),
          h("div", { class: "results" }, (e.results || []).map(statusBadge)))));
    }
  }
  const sameDay = (d) => d.toDateString() === new Date().toDateString();

  function renderSettings() {
    // speakers
    const sl = $("speakerList"); sl.replaceChildren();
    const sc = S.targets.scan || {};
    $("scanInfo").textContent = sc.scanning ? "Scanning…" : sc.last && !String(sc.last).startsWith("0001") ? "Last scan " + new Date(sc.last).toLocaleTimeString() : "";
    if (!S.targets.speakers.length) sl.append(h("div", { class: "empty" }, "No Chromecast, Nest, Sonos or DLNA speakers found."));
    for (const s of S.targets.speakers) {
      const alias = h("input", { type: "text", value: s.alias || "", placeholder: s.name });
      const vol = h("input", { type: "range", min: 0, max: 100, step: 5, value: s.volume || 0 });
      const volLabel = h("span", { class: "small muted" }, s.volume ? s.volume + "%" : "Default volume");
      vol.oninput = () => (volLabel.textContent = +vol.value ? vol.value + "%" : "Default volume");
      const hidden = h("input", { type: "checkbox", class: "switch", checked: !!s.hidden, title: "Hide from Everywhere" });
      const save = async () => {
        try { await api("/api/speakers/" + encodeURIComponent(s.id), jsonOpts("PUT", { alias: alias.value, volume: +vol.value, hidden: hidden.checked })); toast("Saved " + (alias.value || s.name)); }
        catch (e) { toast(e.message, true); }
      };
      sl.append(h("div", { class: "item", style: "display:block" },
        h("div", { class: "row" },
          h("div", { class: "ic", html: s.is_group ? ICON.group : ICON.speaker }),
          h("div", { class: "main" },
            h("div", { class: "name" }, s.label, h("span", { class: "badge" }, kindLabel(s))),
            h("div", { class: "sub" }, [s.model, s.ip].filter(Boolean).join(" · "))),
          h("button", { class: "btn sm", onclick: () => testSpeaker(s) }, "Test")),
        h("div", { class: "spk-edit" }, alias, h("div", {}, vol, volLabel),
          h("label", { class: "row small muted", style: "gap:6px" }, hidden, "Hide")),
        h("div", { class: "row end", style: "margin-top:6px" }, h("button", { class: "btn sm primary", onclick: save }, "Save"))));
    }

    // groups (draft editing)
    if (!S.groupsDraft) S.groupsDraft = JSON.parse(JSON.stringify(S.targets.groups));
    const gl = $("groupList"); gl.replaceChildren();
    if (!S.groupsDraft.length) gl.append(h("div", { class: "empty" }, "Groups let you announce to a set of rooms at once, like Downstairs or Kids."));
    const memberOptions = [
      ...S.targets.speakers.map((s) => ({ id: s.id, label: s.label })),
      ...S.targets.devices.map((d) => ({ id: "device:" + d.id, label: d.name + (d.station ? " (station)" : "") })),
    ];
    S.groupsDraft.forEach((g, gi) => {
      const name = h("input", { type: "text", value: g.name, placeholder: "Group name", style: "flex:1" });
      name.oninput = () => (g.name = name.value);
      gl.append(h("div", { class: "group-box" },
        h("div", { class: "row" }, name, h("button", { class: "btn sm ghost", onclick: () => { S.groupsDraft.splice(gi, 1); renderSettings(); } }, "Remove")),
        h("div", { class: "members" }, memberOptions.map((o) => {
          const cb = h("input", { type: "checkbox", checked: g.members.includes(o.id) });
          cb.onchange = () => { g.members = cb.checked ? [...g.members, o.id] : g.members.filter((x) => x !== o.id); };
          return h("label", {}, cb, o.label);
        }))));
    });

    // known devices
    const kd = $("knownDevices"); kd.replaceChildren();
    for (const d of S.targets.devices) {
      const me = d.id === S.deviceId;
      kd.append(h("div", { class: "item" },
        h("div", { class: "ic", html: d.station ? ICON.station : ICON.phone }),
        h("div", { class: "main" },
          h("div", { class: "name" }, d.name, me ? h("span", { class: "badge accent" }, "This device") : null, d.push ? h("span", { class: "badge" }, "Notifications") : null),
          h("div", { class: "sub" }, (d.online ? "Online" : "Last seen " + new Date(d.last_seen).toLocaleString()) + (d.platform ? " · " + d.platform : ""))),
        !me && !d.online ? h("button", { class: "btn sm ghost", onclick: async () => {
          if (!confirm(`Remove ${d.name}? It can sign in again any time.`)) return;
          try { await api("/api/devices/" + d.id, { method: "DELETE" }); loadTargets(); } catch (e) { toast(e.message, true); }
        } }, "Remove") : null));
    }
  }
  const kindLabel = (s) => (s.kind === "cast" ? (s.is_group ? "Cast group" : "Cast") : s.kind === "sonos" ? "Sonos" : "DLNA");

  async function testSpeaker(s) {
    try { await api("/api/announce", jsonOpts("POST", { targets: [s.id], chime: "chime", from: S.deviceId })); toast("Playing a chime on " + s.label); }
    catch (e) { toast(e.message, true); }
  }

  function renderAll() {
    renderTargets(); renderDevices(); renderSettings();
    $("meLabel").textContent = S.name ? `${S.name}${S.station ? " · room station" : ""}` : "";
    $("stationRoom").textContent = S.name;
  }

  // ----------------------------------------------------- device settings --
  function fillDeviceForm() {
    $("devName").value = S.name; $("devStation").checked = S.station; $("devAuto").checked = S.autoAnswer;
  }
  function applyDevice(name, station, autoAnswer) {
    S.name = name.trim().slice(0, 40) || S.name; S.station = station; S.autoAnswer = autoAnswer;
    LS.set("name", S.name); LS.set("station", S.station); LS.set("autoAnswer", S.autoAnswer);
    document.body.classList.toggle("station", S.station);
    wsSend({ t: "hello", name: S.name, station: S.station, autoAnswer: S.autoAnswer, platform });
    if (S.station) wakeLock();
    renderAll();
  }
  $("devStation").onchange = () => { if ($("devStation").checked && !$("devAuto").checked) $("devAuto").checked = true; };
  $("devSave").onclick = () => { applyDevice($("devName").value, $("devStation").checked, $("devAuto").checked); toast("Saved"); };

  let wl = null;
  async function wakeLock() {
    if (!("wakeLock" in navigator) || wl) return;
    try { wl = await navigator.wakeLock.request("screen"); wl.addEventListener("release", () => (wl = null)); } catch {}
  }
  setInterval(() => { $("clock").textContent = new Date().toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }); }, 1000);

  // -------------------------------------------------------- web push --
  function b64urlToBytes(s) {
    const pad = "=".repeat((4 - (s.length % 4)) % 4);
    const raw = atob((s + pad).replace(/-/g, "+").replace(/_/g, "/"));
    return Uint8Array.from(raw, (c) => c.charCodeAt(0));
  }
  async function pushStatus() {
    const btn = $("pushBtn");
    if (!("serviceWorker" in navigator) || !("PushManager" in window) || !S.config || !S.config.vapidPublicKey) {
      btn.disabled = true;
      $("pushState").textContent = /iphone|ipad/.test(platform)
        ? "On iPhone and iPad, add the intercom to your Home Screen first (Share → Add to Home Screen), then open it from there."
        : "This browser doesn't support notifications here (they need HTTPS).";
      return;
    }
    const reg = await navigator.serviceWorker.ready;
    const sub = await reg.pushManager.getSubscription();
    const me = S.targets.devices.find((d) => d.id === S.deviceId);
    const on = !!sub && (!me || me.push);
    btn.textContent = on ? "Turn off" : "Turn on";
    btn.disabled = false;
    $("pushTest").hidden = !on;
    $("pushState").textContent = on ? "On. Calls and announcements reach this device even when the app is closed." : "Get a notification for calls and announcements when the app is closed.";
  }
  $("pushBtn").onclick = async () => {
    try {
      const reg = await navigator.serviceWorker.ready;
      const existing = await reg.pushManager.getSubscription();
      if ($("pushBtn").textContent === "Turn off") {
        if (existing) await existing.unsubscribe();
        await api(`/api/devices/${S.deviceId}/push`, { method: "DELETE" });
      } else {
        const perm = await Notification.requestPermission();
        if (perm !== "granted") { toast("Notifications are blocked for this site.", true); return; }
        const sub = existing || await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64urlToBytes(S.config.vapidPublicKey) });
        await api(`/api/devices/${S.deviceId}/push`, jsonOpts("POST", sub.toJSON()));
        toast("Notifications on");
      }
      await loadTargets(); pushStatus();
    } catch (e) { toast("Notifications: " + e.message, true); }
  };
  $("pushTest").onclick = async () => {
    try { await api(`/api/devices/${S.deviceId}/push/test`, { method: "POST" }); toast("Test sent. Lock the screen or close the app to see it."); }
    catch (e) { toast(e.message, true); }
  };

  // ------------------------------------------------------------- misc --
  function bindTabs() {
    const show = (name) => {
      for (const b of document.querySelectorAll("nav.tabs button")) b.classList.toggle("on", b.dataset.tab === name);
      for (const t of ["talk", "call", "activity", "settings"]) $("tab-" + t).hidden = t !== name;
      if (name === "settings") { fillDeviceForm(); S.groupsDraft = null; renderSettings(); pushStatus(); }
      if (name === "activity") loadHistory();
      LS.set("tab", name);
    };
    for (const b of document.querySelectorAll("nav.tabs button")) b.onclick = () => show(b.dataset.tab);
    show(S.station ? "talk" : LS.get("tab", "talk"));
  }

  $("rescan").onclick = async () => { await api("/api/scan", { method: "POST" }).catch(() => {}); toast("Scanning the network…"); setTimeout(loadTargets, 4500); };
  $("addGroup").onclick = () => { S.groupsDraft = S.groupsDraft || []; S.groupsDraft.push({ id: "", name: "", members: [] }); renderSettings(); };
  $("saveGroups").onclick = async () => {
    try { await api("/api/groups", jsonOpts("PUT", S.groupsDraft.filter((g) => g.name.trim()))); S.groupsDraft = null; await loadTargets(); toast("Groups saved"); }
    catch (e) { toast(e.message, true); }
  };
  $("ttsSend").onclick = sendText;
  $("ttsText").addEventListener("keydown", (e) => { if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) sendText(); });

  function fillChimes() {
    const names = (S.config && S.config.chimes) || [];
    for (const sel of [$("pttChime"), $("ttsChime")]) {
      sel.replaceChildren(h("option", { value: "" }, "No chime"), ...names.map((n) => h("option", { value: n }, cap(n))));
    }
    $("ttsChime").value = names.includes("chime") ? "chime" : "";
    $("pttChime").value = LS.get("pttChime", "");
    $("pttChime").onchange = () => LS.set("pttChime", $("pttChime").value);
    $("chimeButtons").replaceChildren(...names.map((n) => h("button", { class: "btn", onclick: () => sendChime(n) }, n)));
  }

  function firstRun() {
    return new Promise((resolve) => {
      if (S.name) return resolve();
      const guess = { iphone: "iPhone", ipad: "iPad", android: "Android phone", mac: "Mac", windows: "PC" }[platform] || "";
      $("setupName").value = guess;
      $("setupOverlay").hidden = false;
      $("setupDone").onclick = () => {
        const n = $("setupName").value.trim();
        if (!n) { $("setupName").focus(); return; }
        const st = $("setupStation").checked;
        S.name = n; S.station = st; S.autoAnswer = st;
        LS.set("name", n); LS.set("station", st); LS.set("autoAnswer", st);
        $("setupOverlay").hidden = true;
        resolve();
      };
    });
  }

  async function init() {
    document.body.classList.toggle("station", S.station);
    if (!window.isSecureContext) $("insecureBanner").hidden = false;
    if (S.station) $("audioBanner").hidden = false;
    try { S.config = await api("/api/config"); } catch (e) { toast("Can't reach the server: " + e.message, true); }
    if (S.config) {
      $("ttsSend").disabled = !S.config.tts; $("ttsNote").hidden = !!S.config.tts;
      $("about").textContent = `Version ${S.config.version} · Speakers fetch audio from ${S.config.mediaBase} · This device: ${S.deviceId}`;
      $("logoutForm").hidden = !S.config.auth;
      fillChimes();
    }
    if ("serviceWorker" in navigator && window.isSecureContext) navigator.serviceWorker.register("/sw.js").catch(() => {});
    bindPTT(); bindTabs();
    await firstRun();
    document.body.classList.toggle("station", S.station);
    if (S.station) $("audioBanner").hidden = S.audioUnlocked;
    renderAll();
    connect();
    loadTargets(); loadHistory();
    setInterval(loadTargets, 60000);
    if (S.station) wakeLock();

    // Opened from a notification.
    const q = new URLSearchParams(location.search);
    if (q.get("play")) playAnnouncement({ clip: "/clips/" + q.get("play").replace(/[^0-9a-f]/g, "") + ".mp3", from: "Announcement", kind: "voice" });
    if (q.toString()) history.replaceState(null, "", "/");
  }
  if (navigator.serviceWorker) navigator.serviceWorker.addEventListener("message", (e) => {
    if (e.data && e.data.play) playAnnouncement({ clip: "/clips/" + e.data.play + ".mp3", from: "Announcement", kind: "voice" });
  });
  init();
})();
