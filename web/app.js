(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);

  let currentMode = "sequential";
  let currentStrategy = "party";
  let pendingStrategy = null;
  let strategyLockUntil = 0;
  let lastSnapshot = null;
  let ws = null;
  let wsReconnectTimer = null;
  let authPanelAutoOpened = false;
  let monitorActive = false;
  let libraryPlaylists = [];
  let libraryLoaded = false;
  let libraryRequiresUserAuth = false;
  let libraryAuthMethod = "";
  let libraryFilter = "all"; // "all" | "private"
  let librarySearch = "";
  let lastAuthKey = "";
  let authExpiredNotified = false;
  let lastRenderedLibraryURI = "";
  let volumeDragging = false;
  let volumeSendTimer = null;
  let currentMuted = false;
  let clientNoticeUntil = 0;

  const STRATEGY_DESCRIPTIONS = {
    party: "BPM, 4/4 bars & beat/rhythm/vocal-aware party transitions (bass swap, drop slam, vocal overlay, filter/echo)",
    keep_the_beat: "Always start where the beat starts — never cue into a no-beat phase",
    mashup: "Keep outgoing beat, mash incoming voice/melody over it, then phase the beat in",
    conservative: "Classic energy-threshold cue-in/out & bass swap",
  };

  const STYLE_LABELS = {
    bass_swap: "GROOVE BASS SWAP",
    drop_cut: "DROP SLAM",
    vocal_overlay: "VOCAL OVERLAY",
    filter_sweep: "FILTER + ECHO SWEEP",
    smooth_fade: "HARMONIC BLEND",
  };

  const DEFAULT_HTTPS_CALLBACK = "https://avivklas.github.io/rakdan-automati/callback.html";

  // Pre-fill a Spotify-compliant HTTPS Redirect URI:
  // Uses the server's direct https://<host>/callback when accessed over HTTPS (swii.sh or built-in TLS),
  // or the trusted GitHub Pages HTTPS relay on HTTP LAN setups (auto-bounces back to this Pi).
  const redirectInput = $("input-redirect-uri");
  const authPanelHint = $("auth-panel-hint");
  if (redirectInput) {
    if (window.location.protocol === "https:") {
      const directCallback = `${window.location.origin}/callback`;
      redirectInput.value = directCallback;
      if (authPanelHint) {
        authPanelHint.textContent = `HTTPS active — uses this server's direct callback (${directCallback}) for Spotify OAuth PKCE.`;
      }
    } else {
      redirectInput.value = DEFAULT_HTTPS_CALLBACK;
    }
  }

  function formatTime(ns) {
    if (!ns || ns < 0) return "0:00";
    const totalSec = Math.floor(ns / 1e9);
    const m = Math.floor(totalSec / 60);
    const s = totalSec % 60;
    return `${m}:${String(s).padStart(2, "0")}`;
  }

  async function postJSON(url, payload) {
    const res = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: payload ? JSON.stringify(payload) : "{}",
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      throw new Error(data.error || `Request failed (${res.status})`);
    }
    return data;
  }

  function setFeedback(el, msg, kind) {
    el.textContent = msg || "";
    el.className = "feedback-line" + (kind ? ` ${kind}` : "");
  }

  // --- WebSocket Live Telemetry ---
  function setWSState(state, label) {
    const el = $("ws-status");
    el.className = `ws-indicator ${state}`;
    el.querySelector(".ws-text").textContent = label;
  }

  function connectTelemetry() {
    if (ws) {
      try { ws.close(); } catch (_) {}
    }
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const url = `${proto}//${window.location.host}/ws/telemetry`;
    setWSState("", "CONNECTING");

    ws = new WebSocket(url);
    ws.onopen = () => {
      setWSState("connected", "LIVE");
    };
    ws.onmessage = (evt) => {
      try {
        const snap = JSON.parse(evt.data);
        lastSnapshot = snap;
        renderTelemetry(snap);
      } catch (err) {
        console.error("Telemetry parse error:", err);
      }
    };
    ws.onclose = () => {
      setWSState("disconnected", "RECONNECTING");
      clearTimeout(wsReconnectTimer);
      wsReconnectTimer = setTimeout(connectTelemetry, 1500);
    };
    ws.onerror = () => {
      ws.close();
    };
  }

  function activeCuePoints(track, strategy) {
    if (!track) return { cueIn: 0, cueOut: 0, inLabel: "CUE IN", outLabel: "CUE OUT" };
    if (strategy === "party") {
      const hasBeat = Boolean(track.has_beat);
      const useRhythm = hasBeat && track.rhythm_cue_in > 0 && track.rhythm_cue_in < (track.beat_cue_in || 0);
      return {
        cueIn: useRhythm ? track.rhythm_cue_in : (hasBeat ? (track.beat_cue_in || 0) : (track.optimal_cue_in || 0)),
        cueOut: (hasBeat && track.beat_cue_out > 0) ? track.beat_cue_out : (track.optimal_cue_out || 0),
        inLabel: useRhythm ? "GROOVE IN" : (hasBeat ? "BAR IN" : "CUE IN"),
        outLabel: hasBeat ? "BAR OUT" : "CUE OUT",
      };
    }
    if (strategy === "keep_the_beat" || strategy === "mashup") {
      const hasBeat = Boolean(track.has_beat);
      return {
        cueIn: hasBeat ? (track.beat_cue_in || 0) : (track.optimal_cue_in || 0),
        cueOut: (hasBeat && track.beat_cue_out > 0) ? track.beat_cue_out : (track.optimal_cue_out || 0),
        inLabel: hasBeat ? "BEAT IN" : "CUE IN",
        outLabel: hasBeat ? "BEAT OUT" : "CUE OUT",
      };
    }
    return {
      cueIn: track.optimal_cue_in || 0,
      cueOut: track.optimal_cue_out || 0,
      inLabel: "CUE IN",
      outLabel: "CUE OUT",
    };
  }

  // --- Waveform & Structural Energy Curve Renderer ---
  function drawEnergyCanvas(canvas, deck, plan, accentHex, strategy) {
    if (!canvas) return;
    const ctx = canvas.getContext("2d");
    const dpr = window.devicePixelRatio || 1;
    const cssW = canvas.clientWidth || 500;
    const cssH = canvas.clientHeight || 92;
    if (canvas.width !== Math.round(cssW * dpr) || canvas.height !== Math.round(cssH * dpr)) {
      canvas.width = Math.round(cssW * dpr);
      canvas.height = Math.round(cssH * dpr);
    }
    ctx.save();
    ctx.scale(dpr, dpr);
    ctx.clearRect(0, 0, cssW, cssH);

    // Baseline
    ctx.fillStyle = "rgba(255,255,255,0.05)";
    ctx.fillRect(0, cssH - 1, cssW, 1);

    const track = deck && deck.track;
    if (!track || !track.energy_curve || track.energy_curve.length === 0) {
      ctx.fillStyle = "rgba(152,162,179,0.45)";
      ctx.font = "11px monospace";
      ctx.textAlign = "center";
      ctx.fillText(deck && deck.analyzing ? "ANALYZING BPM, 4/4 BARS & ELEMENTS..." : "AWAITING AUDIO BUFFER", cssW / 2, cssH / 2 + 4);
      ctx.restore();
      return;
    }

    const curve = track.energy_curve;
    const durNs = deck.duration || track.duration || (curve.length * 1e9);
    const playFrac = durNs > 0 ? Math.min(1, Math.max(0, deck.position / durNs)) : 0;

    // 70% High-Energy Threshold Reference Line
    const threshY = cssH - 0.7 * (cssH - 16) - 6;
    ctx.strokeStyle = "rgba(255,255,255,0.08)";
    ctx.setLineDash([4, 4]);
    ctx.beginPath();
    ctx.moveTo(0, threshY);
    ctx.lineTo(cssW, threshY);
    ctx.stroke();
    ctx.setLineDash([]);

    // Draw bars colored by structural energy zone
    const n = curve.length;
    const gap = Math.max(1, Math.min(2, cssW / n * 0.2));
    const barW = Math.max(2, cssW / n - gap);

    for (let i = 0; i < n; i++) {
      const val = Math.min(1, Math.max(0.05, curve[i]));
      const x = (i / n) * cssW;
      const h = val * (cssH - 18);
      const y = cssH - h - 6;
      const barFrac = (i + 0.5) / n;

      if (val >= 0.7) {
        ctx.fillStyle = accentHex;
      } else if (val >= 0.4) {
        ctx.fillStyle = "rgba(196, 206, 222, 0.42)";
      } else {
        ctx.fillStyle = "rgba(116, 128, 148, 0.28)";
      }
      if (barFrac < playFrac) {
        ctx.globalAlpha = 0.42;
      } else {
        ctx.globalAlpha = 0.95;
      }
      ctx.fillRect(x, y, barW, h);
    }
    ctx.globalAlpha = 1;

    // Subtle Beat / Rhythm Presence Strip along bottom edge
    const rhythmArr = (Array.isArray(track.rhythm_curve) && track.rhythm_curve.length > 0)
      ? track.rhythm_curve
      : track.beat_curve;
    if (Array.isArray(rhythmArr) && rhythmArr.length > 0) {
      const bn = rhythmArr.length;
      const bw = cssW / bn;
      const beatArr = Array.isArray(track.beat_curve) ? track.beat_curve : rhythmArr;
      for (let i = 0; i < bn; i++) {
        const bVal = beatArr[i] || 0;
        const rVal = rhythmArr[i] || 0;
        if (bVal >= 0.30) {
          ctx.fillStyle = "rgba(56, 178, 114, 0.78)";
          ctx.fillRect((i / bn) * cssW, cssH - 3, Math.max(1, bw), 3);
        } else if (rVal >= 0.34) {
          ctx.fillStyle = "rgba(56, 178, 114, 0.38)";
          ctx.fillRect((i / bn) * cssW, cssH - 3, Math.max(1, bw), 2);
        }
      }
    }

    // Subtle Vocal Presence Strip along top edge when vocal_curve is detected
    if (Array.isArray(track.vocal_curve) && track.vocal_curve.length > 0) {
      const vc = track.vocal_curve;
      const vn = vc.length;
      const vw = cssW / vn;
      for (let i = 0; i < vn; i++) {
        if (vc[i] >= 0.40) {
          ctx.fillStyle = "rgba(184, 125, 247, 0.65)";
          ctx.fillRect((i / vn) * cssW, 0, Math.max(1, vw), 2.5);
        }
      }
    }

    const cues = activeCuePoints(track, strategy);
    const planStyle = (plan && plan.style) || (strategy === "mashup" ? "vocal_overlay" : "");

    // Highlight vocal-overlay or pre-drop lead-in zone on incoming deck when active
    const isIncomingPreDrop =
      (strategy === "mashup" || planStyle === "vocal_overlay" || planStyle === "drop_cut") &&
      plan &&
      plan.incoming_track_id === track.id &&
      typeof plan.incoming_start === "number" &&
      plan.incoming_start < (track.beat_cue_in || cues.cueIn) &&
      durNs > 0;
    if (isIncomingPreDrop) {
      const dropNs = track.beat_cue_in || cues.cueIn;
      const x1 = Math.max(0, (plan.incoming_start / durNs) * cssW);
      const x2 = Math.min(cssW, (dropNs / durNs) * cssW);
      if (x2 > x1 + 1) {
        ctx.fillStyle = "rgba(184, 125, 247, 0.16)";
        ctx.fillRect(x1, 0, x2 - x1, cssH - 4);
      }
    }

    // Marker Helper
    const drawMarker = (timeNs, label, color, yOffset = 10) => {
      if (typeof timeNs !== "number" || timeNs < 0 || durNs <= 0) return;
      if (timeNs === 0 && label !== "MASH IN" && label !== "VOX IN" && label !== "BEAT IN" && label !== "BAR IN") return;
      const mx = Math.min(cssW - 2, Math.max(2, (timeNs / durNs) * cssW));
      ctx.strokeStyle = color;
      ctx.lineWidth = 1.5;
      ctx.beginPath();
      ctx.moveTo(mx, 0);
      ctx.lineTo(mx, cssH);
      ctx.stroke();

      ctx.fillStyle = color;
      ctx.font = "600 9px monospace";
      ctx.textAlign = mx > cssW - 48 ? "right" : "left";
      ctx.fillText(label, mx > cssW - 48 ? mx - 3 : mx + 3, yOffset);
    };

    if (isIncomingPreDrop) {
      const leadLabel = planStyle === "drop_cut" ? "BUILD IN" : (strategy === "mashup" ? "MASH IN" : "VOX IN");
      drawMarker(plan.incoming_start, leadLabel, "#b87df7", 10);
      drawMarker(track.beat_cue_in || cues.cueIn, cues.inLabel, "#38b272", 21);
    } else {
      drawMarker(cues.cueIn, cues.inLabel, "#38b272", 10);
      if (
        plan &&
        plan.incoming_track_id === track.id &&
        typeof plan.incoming_start === "number" &&
        Math.abs(plan.incoming_start - cues.cueIn) > 1.5e9
      ) {
        drawMarker(plan.incoming_start, "MIX IN", "#e2a93b", 21);
      }
    }
    drawMarker(cues.cueOut, cues.outLabel, "#dc5c57", 10);
    if (plan && plan.outgoing_track_id === track.id && plan.trigger_time > 0) {
      const trigLabel = planStyle === "drop_cut" ? "DROP" : (planStyle === "vocal_overlay" ? "VOX" : "MIX");
      drawMarker(plan.trigger_time, trigLabel, "#e2a93b", 21);
    }

    // Live Playhead
    const px = playFrac * cssW;
    ctx.strokeStyle = "#ffffff";
    ctx.lineWidth = 2;
    ctx.beginPath();
    ctx.moveTo(px, 0);
    ctx.lineTo(px, cssH);
    ctx.stroke();

    ctx.restore();
  }

  function renderDeck(prefix, deck, isActive, plan, accentHex, isSpotifyConnect, strategy) {
    const card = $(`deck-${prefix}-card`);
    card.classList.toggle("is-live", Boolean(deck.playing));

    const roleEl = $(`deck-${prefix}-role`);
    if (deck.analyzing) {
      roleEl.textContent = "ANALYZING";
    } else if (isSpotifyConnect) {
      if (prefix === "a") {
        roleEl.textContent = deck.playing ? "ON AIR · SPOTIFY" : deck.track ? "PAUSED" : "STANDBY";
      } else {
        roleEl.textContent = deck.track ? "UP NEXT" : "STANDBY";
      }
    } else if (deck.playing && isActive) {
      roleEl.textContent = "ON AIR";
    } else if (deck.playing) {
      roleEl.textContent = strategy === "mashup" ? "MASHING IN" : "MIXING IN";
    } else if (deck.track) {
      roleEl.textContent = "CUED";
    } else {
      roleEl.textContent = "STANDBY";
    }

    const beatEl = $(`deck-${prefix}-beat`);
    beatEl.classList.toggle("pulse", Boolean(deck.playing && deck.beat_phase < 0.22));

    const track = deck.track;
    $(`deck-${prefix}-title`).textContent = track ? track.title : "No Track Loaded";
    $(`deck-${prefix}-artist`).textContent = track
      ? track.artist
      : prefix === "a" ? "Load a playlist or Demo Party Set" : "Standby deck shows upcoming track";
    $(`deck-${prefix}-key`).textContent = track && track.key ? track.key : "--";
    $(`deck-${prefix}-bpm`).textContent = deck.effective_bpm > 0 ? deck.effective_bpm.toFixed(1) : "---.-";

    const pitchPct = ((deck.tempo_ratio || 1) - 1) * 100;
    const sign = pitchPct > 0.05 ? "+" : "";
    $(`deck-${prefix}-pitch`).textContent = `${sign}${pitchPct.toFixed(1)}%`;

    $(`deck-${prefix}-pos`).textContent = formatTime(deck.position);
    $(`deck-${prefix}-dur`).textContent = formatTime(deck.duration);
    if (isSpotifyConnect) {
      $(`deck-${prefix}-cues`).textContent = track
        ? (prefix === "a" ? "FULL SONG · SPOTIFY CONNECT" : "QUEUED NEXT · FULL SONG")
        : "SPOTIFY CONNECT";
    } else if (track) {
      const cues = activeCuePoints(track, strategy);
      if (
        strategy === "mashup" &&
        plan &&
        plan.incoming_track_id === track.id &&
        typeof plan.incoming_start === "number" &&
        plan.incoming_start < cues.cueIn
      ) {
        $(`deck-${prefix}-cues`).textContent = `MASH ${formatTime(plan.incoming_start)} · BEAT ${formatTime(cues.cueIn)} · OUT ${formatTime(cues.cueOut)}`;
      } else {
        $(`deck-${prefix}-cues`).textContent = `${cues.inLabel} ${formatTime(cues.cueIn)} · OUT ${formatTime(cues.cueOut)}`;
      }
    } else {
      $(`deck-${prefix}-cues`).textContent = "CUE IN -- · OUT --";
    }

    // 3-Band EQ Bars
    const eq = deck.eq || { low: 1, mid: 1, high: 1 };
    $(`deck-${prefix}-eq-low`).style.width = `${Math.min(100, Math.round(eq.low * 100))}%`;
    $(`deck-${prefix}-eq-mid`).style.width = `${Math.min(100, Math.round(eq.mid * 100))}%`;
    $(`deck-${prefix}-eq-high`).style.width = `${Math.min(100, Math.round(eq.high * 100))}%`;

    // Live Deck VU
    const vuPct = Math.min(100, Math.round((deck.live_rms || 0) * 260));
    $(`deck-${prefix}-vu`).style.width = `${vuPct}%`;

    drawEnergyCanvas($(`canvas-deck-${prefix}`), deck, isSpotifyConnect ? null : plan, accentHex, strategy);
  }

  let lastQueueRenderKey = "";
  function renderQueue(snap) {
    const list = $("queue-list");
    const queue = snap.queue || [];
    $("playlist-title").textContent = snap.playlist_name || "Active Queue";
    $("queue-count").textContent = `${queue.length} track${queue.length === 1 ? "" : "s"}`;

    if (queue.length === 0) {
      if (lastQueueRenderKey !== "__empty__") {
        lastQueueRenderKey = "__empty__";
        list.innerHTML = `<div class="queue-empty">No tracks queued yet. Load a Spotify playlist or tap <strong>Demo Party Set</strong> to start the autonomous DJ.</div>`;
      }
      return;
    }

    const deckAID = snap.deck_a && snap.deck_a.track ? snap.deck_a.track.id : "";
    const deckBID = snap.deck_b && snap.deck_b.track ? snap.deck_b.track.id : "";
    const isSpotify = snap.playback_backend === "spotify_connect";
    const activeDeck = snap.active_deck === "B" ? "B" : "A";
    const standbyDeck = activeDeck === "A" ? "B" : "A";
    const key = `${snap.playlist_uri || ""}|${activeDeck}|${queue.length}|${deckAID}:${Boolean(snap.deck_a && snap.deck_a.playing)}:${Boolean(snap.deck_a && snap.deck_a.analyzing)}|${deckBID}:${Boolean(snap.deck_b && snap.deck_b.playing)}:${Boolean(snap.deck_b && snap.deck_b.analyzing)}|${isSpotify}|${queue.map((t) => (t.played ? "1" : "0") + (t.bpm || 0)).join(",")}`;
    if (key === lastQueueRenderKey) return;
    lastQueueRenderKey = key;

    list.innerHTML = queue.map((t, idx) => {
      let cls = "queue-item";
      let badge = t.played ? "PLAYED" : "QUEUED";
      let isActiveTrack = false;
      if (t.id === deckAID) {
        cls += " is-deck-a";
        isActiveTrack = activeDeck === "A";
        badge = isSpotify
          ? (snap.deck_a.playing ? "PLAYING" : "PAUSED")
          : (snap.deck_a.playing ? "LIVE · A" : (snap.deck_a.analyzing ? "LOADING · A" : "CUED · A"));
      } else if (t.id === deckBID) {
        cls += " is-deck-b";
        isActiveTrack = activeDeck === "B";
        badge = isSpotify
          ? "UP NEXT"
          : (snap.deck_b.playing ? "LIVE · B" : (snap.deck_b.analyzing ? "LOADING · B" : "CUED · B"));
      } else if (t.played) {
        cls += " is-played";
      }

      const bpmText = t.bpm > 0 ? `${t.bpm.toFixed(1)} BPM` : (isSpotify ? "FULL" : "-- BPM");
      const keyText = t.key || (isSpotify ? "SPOTIFY" : "--");
      const durText = formatTime(t.duration);
      const rowTitle = isActiveTrack
        ? `${escapeHTML(t.title)} is currently on Deck ${activeDeck}`
        : `Click to queue ${escapeHTML(t.title)} next on Deck ${standbyDeck}`;

      return `
        <div class="${cls}" data-idx="${idx}" title="${rowTitle}">
          <span class="q-idx mono">${String(idx + 1).padStart(2, "0")}</span>
          <div>
            <div class="q-title">${escapeHTML(t.title)}</div>
            <div class="q-artist">${escapeHTML(t.artist)}</div>
          </div>
          <span class="q-chip q-hide-sm">${bpmText} · ${escapeHTML(keyText)}</span>
          <span class="q-chip q-hide-sm">${durText}</span>
          <span class="q-status">${badge}</span>
        </div>
      `;
    }).join("");

    list.querySelectorAll(".queue-item[data-idx]").forEach((row) => {
      row.addEventListener("click", async () => {
        const idx = Number(row.dataset.idx);
        try {
          await postJSON("/api/playlist/queue-next", { index: idx });
        } catch (err) {
          setPlaylistFeedback(err.message, "error");
          showNotice(err.message, 6000);
        }
      });
    });
  }

  function escapeHTML(str) {
    return String(str || "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function renderTelemetry(snap) {
    // Engine state & status (preserve explicit client error notices for a few seconds)
    const stateEl = $("engine-state");
    stateEl.textContent = (snap.state || "idle").toUpperCase();
    stateEl.className = `state-chip ${snap.state || "idle"}`;
    if (Date.now() > clientNoticeUntil) {
      $("status-message").textContent = snap.status_message || "";
    }

    // Master VU
    const masterPct = Math.min(100, Math.round((snap.master_rms || 0) * 260));
    $("master-vu").style.width = `${masterPct}%`;

    // Auth indicators
    const auth = snap.auth || {};
    const isAppOnly = Boolean(auth.authenticated && auth.method === "client_credentials");
    const isFullUser = Boolean(auth.authenticated && !isAppOnly);
    const expiryMs = auth.token_expiry ? Date.parse(auth.token_expiry) : 0;
    const isExpired = Boolean(
      auth.authenticated &&
      (auth.token_expired || (!auth.has_refresh_token && auth.method !== "client_credentials" && expiryMs > 0 && expiryMs <= Date.now()))
    );

    const authDot = $("auth-dot");
    authDot.classList.toggle("err", isExpired);
    authDot.classList.toggle("on", isFullUser && !isExpired);
    authDot.classList.toggle("warn", isAppOnly && !isExpired);

    $("auth-btn-label").textContent = !auth.authenticated
      ? "Spotify Setup"
      : isExpired
        ? "Spotify: Token Expired"
        : isAppOnly
          ? "Spotify: App Key (Public Only)"
          : `Spotify: ${auth.user_display || "Connected"}`;

    const connBar = $("auth-connected-bar");
    connBar.classList.toggle("hidden", !auth.authenticated);
    connBar.classList.toggle("is-expired", isExpired);
    connBar.classList.toggle("is-app-only", isAppOnly && !isExpired);
    $("btn-auth-upgrade").classList.toggle("hidden", !isAppOnly);

    const disconnBar = $("auth-disconnected-bar");
    if (disconnBar) {
      const showDisconnected = Boolean(!auth.authenticated && auth.client_id);
      disconnBar.classList.toggle("hidden", !showDisconnected);
      if (showDisconnected) {
        const detailEl = $("auth-disconnected-detail");
        if (detailEl) {
          detailEl.textContent = `Saved Client ID: ${auth.client_id} · Click Reconnect to sign in again or switch accounts`;
        }
        const reconnectCCBtn = $("btn-auth-reconnect-cc");
        if (reconnectCCBtn) {
          reconnectCCBtn.classList.toggle("hidden", !auth.has_client_credentials);
        }
      }
    }

    const refreshBtn = $("btn-auth-refresh");
    if (refreshBtn) {
      const canRefresh = Boolean(auth.authenticated && (auth.has_refresh_token || auth.method === "client_credentials"));
      refreshBtn.classList.toggle("hidden", !canRefresh);
    }
    const reauthBtn = $("btn-auth-reauth");
    if (reauthBtn) {
      const showReauth = Boolean(auth.authenticated && !isAppOnly);
      const urgentReauth = Boolean(isExpired || (!auth.has_refresh_token && !isAppOnly));
      reauthBtn.classList.toggle("hidden", !showReauth);
      reauthBtn.className = urgentReauth ? "btn btn-primary" : "btn btn-subtle";
      reauthBtn.textContent = urgentReauth ? "Re-authorize" : "Reconnect";
    }

    if (auth.authenticated) {
      let expiryHint = "";
      if (isExpired) {
        expiryHint = auth.auth_error ? `TOKEN EXPIRED (${auth.auth_error})` : "TOKEN EXPIRED";
      } else if (expiryMs > 0) {
        const remSec = Math.round((expiryMs - Date.now()) / 1000);
        if (remSec > 60) {
          expiryHint = `expires in ${Math.round(remSec / 60)}m`;
        } else if (remSec > 0) {
          expiryHint = `expires in ${remSec}s`;
        } else if (auth.has_refresh_token || auth.method === "client_credentials") {
          expiryHint = "auto-refresh ready";
        }
      }

      if (isExpired) {
        $("auth-connected-title").textContent = "Spotify Token Expired";
        $("auth-user-detail").textContent = `${auth.user_display || "Authenticated"} · ${expiryHint}${auth.has_refresh_token ? " · Click Refresh Token" : " · Click Re-authorize or Inject Token"}`;
      } else if (isAppOnly) {
        $("auth-connected-title").textContent = "Connected (App Key — Public Playlists Only)";
        $("auth-user-detail").textContent = `No Spotify user signed in${expiryHint ? ` · ${expiryHint}` : ""} · Upgrade to OAuth PKCE to browse private playlists`;
      } else {
        $("auth-connected-title").textContent = "Connected to Spotify";
        $("auth-user-detail").textContent = `${auth.user_display || "Authenticated"} · Full Library Access (${auth.method || "oauth"})${expiryHint ? ` · ${expiryHint}` : ""}`;
      }

      if (isExpired && !authExpiredNotified) {
        authExpiredNotified = true;
        $("auth-panel").classList.remove("hidden");
        setFeedback(
          $("auth-feedback"),
          auth.has_refresh_token
            ? "Spotify access token expired. Click 'Refresh Token' above to renew it."
            : "Spotify access token expired. Click 'Re-authorize' or paste a fresh token below.",
          "error"
        );
      } else if (!isExpired && authExpiredNotified) {
        authExpiredNotified = false;
      }
    } else {
      authExpiredNotified = false;
      if (!authPanelAutoOpened && (!snap.queue || snap.queue.length === 0)) {
        // Automatically surface Setup Panel on cold boot when unauthenticated & idle.
        authPanelAutoOpened = true;
        $("auth-panel").classList.remove("hidden");
      }
    }

    // Auto-fill OAuth PKCE & Token Client ID from already-configured Client ID for 1-click upgrade/refresh.
    if (auth.client_id) {
      const oauthClientInput = $("input-client-id");
      if (oauthClientInput && !oauthClientInput.value) {
        oauthClientInput.value = auth.client_id;
      }
      const ccClientInput = $("input-cc-client-id");
      if (ccClientInput && !ccClientInput.value) {
        ccClientInput.value = auth.client_id;
      }
      const tokenClientInput = $("input-token-client-id");
      if (tokenClientInput && !tokenClientInput.value) {
        tokenClientInput.value = auth.client_id;
      }
    }

    const authKey = `${Boolean(auth.authenticated)}:${auth.method || ""}:${isExpired}`;
    if (authKey !== lastAuthKey) {
      lastAuthKey = authKey;
      if (auth.authenticated && !isExpired && auth.method !== "client_credentials") {
        $("library-browser").classList.remove("hidden");
        $("btn-toggle-library").setAttribute("aria-expanded", "true");
        loadUserPlaylists();
        loadSpotifyDevices();
      } else {
        loadSpotifyDevices();
        if (!$("library-browser").classList.contains("hidden") && !isExpired) {
          loadUserPlaylists();
        }
      }
    } else if (libraryLoaded && !$("library-browser").classList.contains("hidden") && (snap.playlist_uri || "") !== lastRenderedLibraryURI) {
      lastRenderedLibraryURI = snap.playlist_uri || "";
      renderLibraryGrid();
    }

    const isSpotifyConnect = snap.playback_backend === "spotify_connect";
    const isSpotifyDSP = !isSpotifyConnect && typeof snap.playlist_uri === "string" && snap.playlist_uri.startsWith("spotify:");
    const badgeEl = $("backend-badge");
    if (badgeEl) {
      if (isSpotifyConnect) {
        badgeEl.textContent = "SPOTIFY CONNECT";
      } else if (isSpotifyDSP) {
        badgeEl.textContent = "SPOTIFY · DSP MIXER";
      } else {
        badgeEl.textContent = "LOCAL DSP MIXER";
      }
      badgeEl.classList.toggle("spotify", isSpotifyConnect || isSpotifyDSP);
    }
    if (snap.active_device_id) {
      const sel = $("select-spotify-device");
      if (sel && sel.value !== snap.active_device_id) {
        const hasOpt = Array.from(sel.options).some((o) => o.value === snap.active_device_id);
        if (hasOpt) {
          sel.value = snap.active_device_id;
        }
      }
    }

    let strategy = snap.cue_strategy || currentStrategy || "party";
    if (pendingStrategy) {
      if (snap.cue_strategy === pendingStrategy || Date.now() > strategyLockUntil) {
        pendingStrategy = null;
        strategyLockUntil = 0;
      } else {
        strategy = pendingStrategy;
      }
    }
    currentStrategy = strategy;
    document.querySelectorAll(".strategy-btn").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.strategy === strategy);
    });
    const stratDescEl = $("strategy-desc");
    if (stratDescEl) {
      stratDescEl.textContent = STRATEGY_DESCRIPTIONS[strategy] || STRATEGY_DESCRIPTIONS.party;
    }

    // Decks
    renderDeck("a", snap.deck_a || {}, snap.active_deck === "A", snap.current_plan, "#e89b3c", isSpotifyConnect, strategy);
    renderDeck("b", snap.deck_b || {}, snap.active_deck === "B", snap.current_plan, "#2fb4b8", isSpotifyConnect, strategy);

    // Crossfader thumb (inset 18px on each side of rail)
    const xf = Math.min(1, Math.max(0, snap.crossfader || 0));
    $("xfader-thumb").style.left = `calc(${(xf * 100).toFixed(1)}% - ${(xf * 36).toFixed(1)}px)`;

    // Master Volume & Mute sync (skip slider thumb update while user is actively dragging)
    if (!volumeDragging && typeof snap.master_volume === "number") {
      syncVolumeUI(snap.master_volume, Boolean(snap.muted));
    }
    if (!sysVolumeDragging && snap.system_volume) {
      syncSystemVolumeUI(snap.system_volume);
    }

    // MixPlan summary
    const plan = snap.current_plan;
    const harmonicTag =
      plan && plan.beat_ratio_in > 0 && plan.beat_ratio_out > 0 && plan.beat_ratio_in !== plan.beat_ratio_out
        ? ` · ${plan.beat_ratio_in}:${plan.beat_ratio_out} SYNC`
        : "";
    if (isSpotifyConnect) {
      const devName = snap.active_device_name || "Spotify Connect";
      $("mix-plan-summary").textContent = `FULL-LENGTH AUDIO ON ${devName.toUpperCase()}`;
    } else if (snap.state === "mixing" && plan) {
      const prog = snap.mix_progress || 0;
      const pct = Math.round(prog * 100);
      const planStyle = plan.style || (plan.strategy === "mashup" ? "vocal_overlay" : "bass_swap");
      const styleBadge = STYLE_LABELS[planStyle] || "PARTY MIX";
      if (planStyle === "vocal_overlay" || planStyle === "drop_cut") {
        const swap = plan.beat_swap_progress > 0 ? plan.beat_swap_progress : 0.88;
        const swapPct = Math.round(swap * 100);
        const phase = prog < swap - 0.02
          ? (planStyle === "drop_cut" ? "HPF BUILD" : "VOX OVER BEAT")
          : prog <= swap + 0.02 ? "BEAT 1 DROP" : "LOCKED IN";
        $("mix-plan-summary").textContent = `${styleBadge} ${pct}% · ${phase} · DROP @ ${swapPct}%${harmonicTag}`;
      } else {
        const swapPct = Math.round((plan.beat_swap_progress > 0 ? plan.beat_swap_progress : 0.5) * 100);
        $("mix-plan-summary").textContent = `${styleBadge} ${pct}% · ${plan.transition_bars} BARS${harmonicTag} · SWAP @ ${swapPct}%`;
      }
    } else if (plan) {
      const planStyle = plan.style || (plan.strategy === "mashup" ? "vocal_overlay" : "bass_swap");
      const styleBadge = STYLE_LABELS[planStyle] || "PARTY MIX";
      $("mix-plan-summary").textContent = `ARMED ${styleBadge} @ ${formatTime(plan.trigger_time)} · ${plan.transition_bars} BARS${harmonicTag} · ${plan.target_bpm.toFixed(1)} BPM`;
    } else {
      $("mix-plan-summary").textContent = "No transition armed";
    }

    // Playback mode buttons
    if (snap.playback_mode) {
      currentMode = snap.playback_mode;
      document.querySelectorAll(".mode-btn").forEach((btn) => {
        btn.classList.toggle("active", btn.dataset.mode === currentMode);
      });
    }

    // Queue
    renderQueue(snap);
  }

  // --- UI Event Wiring ---
  $("btn-toggle-auth").addEventListener("click", () => {
    $("auth-panel").classList.toggle("hidden");
  });
  $("btn-close-auth").addEventListener("click", () => {
    $("auth-panel").classList.add("hidden");
  });

  // Auth tabs: Quick Connect (client_credentials) | Full Account (OAuth PKCE) | Inject Token
  const switchAuthTab = (mode) => {
    const isCC = mode === "cc";
    const isOAuth = mode === "oauth";
    const isToken = mode === "token";

    $("tab-cc").classList.toggle("active", isCC);
    $("tab-cc").setAttribute("aria-selected", String(isCC));
    $("tab-oauth").classList.toggle("active", isOAuth);
    $("tab-oauth").setAttribute("aria-selected", String(isOAuth));
    $("tab-token").classList.toggle("active", isToken);
    $("tab-token").setAttribute("aria-selected", String(isToken));

    $("form-cc").classList.toggle("hidden", !isCC);
    $("form-oauth-wrap").classList.toggle("hidden", !isOAuth);
    $("form-token").classList.toggle("hidden", !isToken);
    setFeedback($("auth-feedback"), "", "");
  };
  $("tab-cc").addEventListener("click", () => switchAuthTab("cc"));
  $("tab-oauth").addEventListener("click", () => switchAuthTab("oauth"));
  $("tab-token").addEventListener("click", () => switchAuthTab("token"));

  $("form-cc").addEventListener("submit", async (e) => {
    e.preventDefault();
    const fb = $("auth-feedback");
    setFeedback(fb, "Connecting to Spotify (Client Credentials)...", "");
    try {
      await postJSON("/api/auth/spotify", {
        mode: "client_credentials",
        client_id: $("input-cc-client-id").value.trim(),
        client_secret: $("input-cc-client-secret").value.trim(),
      });
      $("input-cc-client-secret").value = "";
      setFeedback(fb, "Connected! You can now load any public Spotify playlist.", "ok");
    } catch (err) {
      setFeedback(fb, err.message, "error");
    }
  });

  $("form-oauth").addEventListener("submit", async (e) => {
    e.preventDefault();
    const fb = $("auth-feedback");
    const redirectUri = $("input-redirect-uri").value.trim();
    setFeedback(fb, "Generating Spotify PKCE login URL...", "");
    try {
      const data = await postJSON("/api/auth/spotify", {
        mode: "oauth",
        client_id: $("input-client-id").value.trim(),
        client_secret: $("input-client-secret").value.trim(),
        redirect_url: redirectUri,
        return_origin: window.location.origin,
      });
      if (data.auth_url) {
        const autoReturn =
          redirectUri.startsWith(window.location.origin) ||
          redirectUri === DEFAULT_HTTPS_CALLBACK;
        if (autoReturn) {
          setFeedback(fb, "Redirecting to Spotify login...", "ok");
          window.location.href = data.auth_url;
        } else {
          window.open(data.auth_url, "_blank", "noopener");
          setFeedback(
            fb,
            "Spotify login opened in a new tab. After approving, copy the redirected callback URL and paste it below.",
            "ok"
          );
        }
      }
    } catch (err) {
      setFeedback(fb, err.message, "error");
    }
  });

  $("form-callback").addEventListener("submit", async (e) => {
    e.preventDefault();
    const fb = $("auth-feedback");
    const pasted = $("input-callback-url").value.trim();
    if (!pasted) {
      setFeedback(fb, "Paste the redirected callback URL (or code) from Spotify first.", "error");
      return;
    }
    setFeedback(fb, "Exchanging authorization code with Spotify...", "");
    try {
      await postJSON("/api/auth/spotify", {
        mode: "callback",
        callback_url: pasted,
      });
      $("input-callback-url").value = "";
      setFeedback(fb, "Spotify account connected via OAuth PKCE!", "ok");
    } catch (err) {
      setFeedback(fb, err.message, "error");
    }
  });

  $("form-token").addEventListener("submit", async (e) => {
    e.preventDefault();
    const fb = $("auth-feedback");
    const accessTok = $("input-access-token").value.trim();
    const refreshTok = $("input-refresh-token").value.trim();
    const clientID = ($("input-token-client-id") ? $("input-token-client-id").value.trim() : "");
    const expRaw = ($("input-token-expires-in") ? $("input-token-expires-in").value.trim() : "");
    const expiresIn = expRaw ? parseInt(expRaw, 10) : 0;
    if (!accessTok && !refreshTok) {
      setFeedback(fb, "Paste an Access Token or a Refresh Token (+ Client ID).", "error");
      return;
    }
    setFeedback(fb, "Validating and storing Spotify token...", "");
    try {
      await postJSON("/api/auth/spotify", {
        mode: "token",
        access_token: accessTok,
        refresh_token: refreshTok,
        client_id: clientID,
        expires_in: Number.isFinite(expiresIn) && expiresIn > 0 ? expiresIn : 0,
      });
      $("input-access-token").value = "";
      $("input-refresh-token").value = "";
      setFeedback(fb, "Spotify token stored in engine.", "ok");
      loadUserPlaylists();
      loadSpotifyDevices();
    } catch (err) {
      setFeedback(fb, err.message, "error");
    }
  });

  const authRefreshBtn = $("btn-auth-refresh");
  if (authRefreshBtn) {
    authRefreshBtn.addEventListener("click", async () => {
      const fb = $("auth-feedback");
      authRefreshBtn.disabled = true;
      setFeedback(fb, "Refreshing Spotify access token...", "");
      try {
        await postJSON("/api/auth/spotify/refresh");
        authExpiredNotified = false;
        setFeedback(fb, "Spotify token refreshed!", "ok");
        showNotice("Spotify token refreshed", 4000);
        loadUserPlaylists();
        loadSpotifyDevices();
      } catch (err) {
        setFeedback(fb, err.message, "error");
        showNotice(err.message, 6000);
      } finally {
        authRefreshBtn.disabled = false;
      }
    });
  }

  async function startSpotifyReconnect(triggerBtn) {
    const fb = $("auth-feedback");
    const clientID = ($("input-client-id").value || (lastSnapshot && lastSnapshot.auth && lastSnapshot.auth.client_id) || "").trim();
    if (!clientID) {
      switchAuthTab("oauth");
      $("input-client-id").focus();
      setFeedback(fb, "Enter your Spotify Client ID below and click Authorize with Spotify.", "error");
      return;
    }
    const redirectUri = $("input-redirect-uri").value.trim() || DEFAULT_HTTPS_CALLBACK;
    if (triggerBtn) triggerBtn.disabled = true;
    setFeedback(fb, "Starting Spotify OAuth reconnection...", "");
    try {
      const data = await postJSON("/api/auth/spotify/reconnect", {
        mode: "oauth",
        client_id: clientID,
        client_secret: $("input-client-secret").value.trim(),
        redirect_url: redirectUri,
        return_origin: window.location.origin,
        show_dialog: true,
      });
      if (data.auth_url) {
        const autoReturn =
          redirectUri.startsWith(window.location.origin) ||
          redirectUri === DEFAULT_HTTPS_CALLBACK;
        if (autoReturn) {
          setFeedback(fb, "Redirecting to Spotify login...", "ok");
          window.location.href = data.auth_url;
        } else {
          window.open(data.auth_url, "_blank", "noopener");
          switchAuthTab("oauth");
          setFeedback(fb, "Spotify login opened in a new tab. Paste the redirected callback URL below.", "ok");
        }
      }
    } catch (err) {
      setFeedback(fb, err.message, "error");
    } finally {
      if (triggerBtn) triggerBtn.disabled = false;
    }
  }

  async function disconnectSpotify(forgetCredentials, triggerBtn) {
    const fb = $("auth-feedback");
    if (triggerBtn) triggerBtn.disabled = true;
    setFeedback(fb, forgetCredentials ? "Clearing saved Spotify credentials..." : "Disconnecting Spotify...", "");
    try {
      await postJSON("/api/auth/spotify/disconnect", {
        forget_credentials: Boolean(forgetCredentials),
      });
      authExpiredNotified = false;
      libraryPlaylists = [];
      libraryLoaded = false;
      libraryRequiresUserAuth = true;
      libraryAuthMethod = "";
      if (forgetCredentials) {
        if ($("input-client-id")) $("input-client-id").value = "";
        if ($("input-client-secret")) $("input-client-secret").value = "";
        if ($("input-cc-client-id")) $("input-cc-client-id").value = "";
        if ($("input-cc-client-secret")) $("input-cc-client-secret").value = "";
        if ($("input-token-client-id")) $("input-token-client-id").value = "";
        setFeedback(fb, "Disconnected and cleared saved Spotify credentials.", "");
        showNotice("Spotify disconnected & credentials cleared", 4000);
      } else {
        setFeedback(fb, "Disconnected from Spotify. Click 'Reconnect Spotify' to sign in again or switch accounts.", "");
        showNotice("Spotify disconnected", 4000);
      }
      loadSpotifyDevices();
      if (!$("library-browser").classList.contains("hidden")) {
        loadUserPlaylists();
      }
    } catch (err) {
      setFeedback(fb, err.message, "error");
    } finally {
      if (triggerBtn) triggerBtn.disabled = false;
    }
  }

  const authReauthBtn = $("btn-auth-reauth");
  if (authReauthBtn) {
    authReauthBtn.addEventListener("click", () => startSpotifyReconnect(authReauthBtn));
  }

  const authReconnectBtn = $("btn-auth-reconnect");
  if (authReconnectBtn) {
    authReconnectBtn.addEventListener("click", () => startSpotifyReconnect(authReconnectBtn));
  }

  const authReconnectCCBtn = $("btn-auth-reconnect-cc");
  if (authReconnectCCBtn) {
    authReconnectCCBtn.addEventListener("click", async () => {
      const fb = $("auth-feedback");
      authReconnectCCBtn.disabled = true;
      setFeedback(fb, "Reconnecting Spotify App Key (Client Credentials)...", "");
      try {
        await postJSON("/api/auth/spotify/reconnect", { mode: "client_credentials" });
        setFeedback(fb, "Reconnected! You can now load public Spotify playlists.", "ok");
        showNotice("Spotify App Key reconnected", 4000);
      } catch (err) {
        setFeedback(fb, err.message, "error");
      } finally {
        authReconnectCCBtn.disabled = false;
      }
    });
  }

  $("btn-auth-upgrade").addEventListener("click", () => {
    switchAuthTab("oauth");
    $("input-redirect-uri").focus();
  });

  const authLogoutBtn = $("btn-auth-logout");
  if (authLogoutBtn) {
    authLogoutBtn.addEventListener("click", () => disconnectSpotify(false, authLogoutBtn));
  }

  const authForgetBtn = $("btn-auth-forget");
  if (authForgetBtn) {
    authForgetBtn.addEventListener("click", () => disconnectSpotify(true, authForgetBtn));
  }

  // Live Browser Audio Monitor
  $("btn-monitor").addEventListener("click", () => {
    const audioEl = $("monitor-audio");
    const btn = $("btn-monitor");
    const dot = $("monitor-dot");
    monitorActive = !monitorActive;
    btn.setAttribute("aria-pressed", String(monitorActive));
    dot.classList.toggle("on", monitorActive);
    if (monitorActive) {
      audioEl.src = `/api/audio/monitor?t=${Date.now()}`;
      audioEl.play().catch((err) => {
        console.warn("Audio monitor play blocked:", err);
      });
    } else {
      audioEl.pause();
      audioEl.removeAttribute("src");
      audioEl.load();
    }
  });

  // Transport controls
  const bindControl = (btnId, endpoint) => {
    $(btnId).addEventListener("click", async () => {
      try {
        await postJSON(endpoint);
      } catch (err) {
        showNotice(err.message, 6000);
      }
    });
  };
  bindControl("btn-play", "/api/control/play");
  bindControl("btn-pause", "/api/control/pause");
  bindControl("btn-mix-now", "/api/control/mix-now");
  bindControl("btn-skip", "/api/control/skip");

  // Master Volume & Mute controls
  function syncVolumeUI(vol01, muted) {
    const pct = Math.round(Math.min(1, Math.max(0, vol01)) * 100);
    currentMuted = Boolean(muted);
    const slider = $("input-master-volume");
    const fill = $("volume-fill");
    const valEl = $("volume-value");
    const muteBtn = $("btn-mute");

    if (slider) slider.value = String(pct);
    if (fill) {
      fill.style.width = `${pct}%`;
      fill.classList.toggle("is-muted", currentMuted || pct === 0);
    }
    if (valEl) {
      valEl.textContent = currentMuted ? "MUTE" : `${pct}%`;
      valEl.classList.toggle("is-muted", currentMuted);
    }
    if (muteBtn) {
      muteBtn.setAttribute("aria-pressed", String(currentMuted));
      muteBtn.classList.toggle("is-muted", currentMuted);
      $("icon-vol-on").classList.toggle("hidden", currentMuted || pct === 0);
      $("icon-vol-muted").classList.toggle("hidden", !(currentMuted || pct === 0));
    }
  }

  async function sendVolumeUpdate(payload) {
    try {
      await postJSON("/api/control/volume", payload);
    } catch (err) {
      $("status-message").textContent = err.message;
    }
  }

  const volSlider = $("input-master-volume");
  if (volSlider) {
    volSlider.addEventListener("pointerdown", () => { volumeDragging = true; });
    volSlider.addEventListener("pointerup", () => { volumeDragging = false; });
    volSlider.addEventListener("pointercancel", () => { volumeDragging = false; });
    volSlider.addEventListener("input", () => {
      const vol01 = Number(volSlider.value) / 100;
      syncVolumeUI(vol01, vol01 === 0 ? true : false);
      if (!volumeSendTimer) {
        volumeSendTimer = setTimeout(() => {
          volumeSendTimer = null;
          sendVolumeUpdate({ volume: Number(volSlider.value) / 100 });
        }, 65);
      }
    });
    volSlider.addEventListener("change", () => {
      volumeDragging = false;
      clearTimeout(volumeSendTimer);
      volumeSendTimer = null;
      const vol01 = Number(volSlider.value) / 100;
      syncVolumeUI(vol01, vol01 === 0 ? true : false);
      sendVolumeUpdate({ volume: vol01 });
    });
  }

  $("btn-mute").addEventListener("click", () => {
    const nextMuted = !currentMuted;
    const vol01 = Number($("input-master-volume").value) / 100;
    syncVolumeUI(vol01, nextMuted);
    sendVolumeUpdate({ muted: nextMuted });
  });

  // Raspberry Pi Machine (ALSA / PipeWire / PulseAudio) System Volume controls
  let sysVolumeDragging = false;
  let sysVolumeSendTimer = null;
  let currentSysMuted = false;
  let sysVolumeAvailable = false;

  function syncSystemVolumeUI(sv) {
    const row = $("sys-volume-row");
    const slider = $("input-sys-volume");
    const fill = $("sys-volume-fill");
    const valEl = $("sys-volume-value");
    const muteBtn = $("btn-sys-mute");
    const ctrlEl = $("sys-vol-control");
    if (!row || !slider) return;

    const avail = Boolean(sv && sv.available);
    sysVolumeAvailable = avail;
    row.classList.toggle("is-unavailable", !avail);
    slider.disabled = !avail;
    if (muteBtn) muteBtn.disabled = !avail;

    if (!avail) {
      if (ctrlEl) ctrlEl.classList.add("hidden");
      if (fill) fill.style.width = "0%";
      if (valEl) {
        valEl.textContent = "N/A";
        valEl.classList.remove("is-muted");
      }
      row.title = "No ALSA / PipeWire / PulseAudio hardware mixer detected on this host";
      return;
    }

    row.title = `Hardware mixer: ${sv.control || sv.backend || "system"}`;
    if (ctrlEl) {
      if (sv.control) {
        ctrlEl.textContent = sv.control;
        ctrlEl.classList.remove("hidden");
      } else {
        ctrlEl.classList.add("hidden");
      }
    }

    const pct = Math.round(Math.min(100, Math.max(0, Number(sv.volume_percent) || 0)));
    currentSysMuted = Boolean(sv.muted);
    slider.value = String(pct);
    if (fill) {
      fill.style.width = `${pct}%`;
      fill.classList.toggle("is-muted", currentSysMuted || pct === 0);
    }
    if (valEl) {
      valEl.textContent = currentSysMuted ? "MUTE" : `${pct}%`;
      valEl.classList.toggle("is-muted", currentSysMuted);
    }
    if (muteBtn) {
      muteBtn.setAttribute("aria-pressed", String(currentSysMuted));
      muteBtn.classList.toggle("is-muted", currentSysMuted);
      $("icon-sys-vol-on").classList.toggle("hidden", currentSysMuted || pct === 0);
      $("icon-sys-vol-muted").classList.toggle("hidden", !(currentSysMuted || pct === 0));
    }
  }

  async function sendSystemVolumeUpdate(payload) {
    try {
      const updated = await postJSON("/api/system/volume", payload);
      if (updated && typeof updated.available === "boolean" && !sysVolumeDragging) {
        syncSystemVolumeUI(updated);
      }
    } catch (err) {
      showNotice(err.message, 5000);
    }
  }

  const sysSlider = $("input-sys-volume");
  if (sysSlider) {
    sysSlider.addEventListener("pointerdown", () => { sysVolumeDragging = true; });
    sysSlider.addEventListener("pointerup", () => { sysVolumeDragging = false; });
    sysSlider.addEventListener("pointercancel", () => { sysVolumeDragging = false; });
    sysSlider.addEventListener("input", () => {
      if (!sysVolumeAvailable) return;
      const pct = Math.round(Number(sysSlider.value));
      syncSystemVolumeUI({ available: true, volume_percent: pct, muted: pct === 0, control: $("sys-vol-control").textContent });
      if (!sysVolumeSendTimer) {
        sysVolumeSendTimer = setTimeout(() => {
          sysVolumeSendTimer = null;
          sendSystemVolumeUpdate({ volume_percent: Math.round(Number(sysSlider.value)) });
        }, 80);
      }
    });
    sysSlider.addEventListener("change", () => {
      sysVolumeDragging = false;
      clearTimeout(sysVolumeSendTimer);
      sysVolumeSendTimer = null;
      if (!sysVolumeAvailable) return;
      const pct = Math.round(Number(sysSlider.value));
      syncSystemVolumeUI({ available: true, volume_percent: pct, muted: pct === 0, control: $("sys-vol-control").textContent });
      sendSystemVolumeUpdate({ volume_percent: pct });
    });
  }

  const sysMuteBtn = $("btn-sys-mute");
  if (sysMuteBtn) {
    sysMuteBtn.addEventListener("click", () => {
      if (!sysVolumeAvailable) return;
      const nextMuted = !currentSysMuted;
      const pct = Math.round(Number(sysSlider.value));
      syncSystemVolumeUI({ available: true, volume_percent: pct, muted: nextMuted, control: $("sys-vol-control").textContent });
      sendSystemVolumeUpdate({ muted: nextMuted });
    });
  }

  function showNotice(msg, holdMs = 5000) {
    clientNoticeUntil = Date.now() + holdMs;
    $("status-message").textContent = msg;
  }

  function setPlaylistFeedback(msg, kind) {
    const el = $("playlist-feedback");
    if (!el) return;
    if (!msg) {
      el.classList.add("hidden");
      el.textContent = "";
      return;
    }
    el.textContent = msg;
    el.className = "playlist-feedback" + (kind ? ` ${kind}` : "");
  }

  // --- Spotify Connect Speaker Picker ---
  async function loadSpotifyDevices() {
    const sel = $("select-spotify-device");
    if (!sel) return;
    try {
      const res = await fetch("/api/spotify/devices");
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        throw new Error(data.error || `Failed to load speakers (${res.status})`);
      }
      if (data.requires_user_auth) {
        sel.innerHTML = `<option value="">Sign in with Spotify OAuth to choose a speaker</option>`;
        return;
      }
      const devices = Array.isArray(data.devices) ? data.devices : [];
      if (devices.length === 0) {
        sel.innerHTML = `<option value="">No Spotify Connect speakers active — open Spotify on your phone &amp; select Pi</option>`;
        return;
      }
      const activeID = data.active_device_id || (lastSnapshot && lastSnapshot.active_device_id) || "";
      sel.innerHTML = devices
        .map((d) => {
          const activeTag = d.is_active ? " ●" : "";
          const label = `${d.name} (${d.type || "Speaker"})${activeTag}`;
          return `<option value="${escapeHTML(d.id)}" data-name="${escapeHTML(d.name)}">${escapeHTML(label)}</option>`;
        })
        .join("");

      const match =
        devices.find((d) => d.id === activeID) ||
        devices.find((d) => /rakdan|raspotify|librespot|raspberry/i.test(d.name || "")) ||
        devices.find((d) => d.is_active) ||
        devices[0];
      if (match) {
        sel.value = match.id;
      }
    } catch (err) {
      sel.innerHTML = `<option value="">Speaker lookup error: ${escapeHTML(err.message)}</option>`;
    }
  }

  const deviceSelect = $("select-spotify-device");
  if (deviceSelect) {
    deviceSelect.addEventListener("change", async () => {
      const id = deviceSelect.value;
      if (!id) return;
      const opt = deviceSelect.selectedOptions && deviceSelect.selectedOptions[0];
      const name = (opt && opt.dataset.name) || opt.textContent || "";
      try {
        await postJSON("/api/spotify/device", { device_id: id, device_name: name });
        setPlaylistFeedback(`Selected speaker: ${name}`, "ok");
      } catch (err) {
        setPlaylistFeedback(err.message, "error");
        showNotice(err.message, 6000);
      }
    });
  }

  const refreshDevicesBtn = $("btn-refresh-devices");
  if (refreshDevicesBtn) {
    refreshDevicesBtn.addEventListener("click", async () => {
      refreshDevicesBtn.disabled = true;
      try {
        await loadSpotifyDevices();
      } finally {
        refreshDevicesBtn.disabled = false;
      }
    });
  }

  async function triggerLoadPlaylist(uri, displayName, cardEl) {
    const label = displayName || uri;
    setPlaylistFeedback(`Loading "${label}"...`, "");
    showNotice(`Loading "${label}"...`, 4000);
    if (cardEl) cardEl.classList.add("is-loading");
    try {
      const data = await postJSON("/api/playlist/load", { uri, mode: currentMode, strategy: currentStrategy });
      const count = data.track_count || 0;
      const loadedName = data.playlist_name || label;
      if (data.playback_backend === "spotify_connect") {
        const dev = data.active_device_name || "Spotify Connect";
        setPlaylistFeedback(`Playing full songs from "${loadedName}" (${count} tracks) on ${dev}`, "ok");
        loadSpotifyDevices();
      } else {
        setPlaylistFeedback(`Loaded "${loadedName}" (${count} tracks) — analyzing & starting Deck A...`, "ok");
      }
      clientNoticeUntil = 0;
    } catch (err) {
      setPlaylistFeedback(err.message, "error");
      showNotice(err.message, 8000);
    } finally {
      if (cardEl) cardEl.classList.remove("is-loading");
    }
  }

  // Playlist loader
  $("form-playlist").addEventListener("submit", async (e) => {
    e.preventDefault();
    const uri = $("input-playlist-uri").value.trim();
    if (!uri) return;
    await triggerLoadPlaylist(uri, uri, null);
  });

  // --- My Spotify Playlists Browser ---
  function renderLibraryGrid() {
    const grid = $("library-grid");
    const countEl = $("library-count");

    if (libraryRequiresUserAuth) {
      const isAppOnly = libraryAuthMethod === "client_credentials";
      countEl.textContent = isAppOnly ? "App Key (public only)" : "OAuth required";
      const explanation = isAppOnly
        ? `You're connected via <strong>Quick Connect (App Key)</strong>, which only loads public playlists by URI because no Spotify user is signed in. Upgrade to <strong>Full Account (OAuth PKCE)</strong> to browse your private &amp; personal playlists (your Client ID is already pre-filled).`
        : `Sign in with your Spotify account (<strong>Full Account — OAuth PKCE</strong>) to browse and select your private &amp; followed playlists.`;
      const btnText = isAppOnly ? "Upgrade to Full Account (OAuth PKCE)" : "Sign in with OAuth PKCE";
      grid.innerHTML = `
        <div class="library-empty">
          <span>${explanation}</span>
          <button id="btn-library-open-oauth" class="btn btn-primary" type="button">${btnText}</button>
        </div>
      `;
      const openBtn = $("btn-library-open-oauth");
      if (openBtn) {
        openBtn.addEventListener("click", () => {
          $("auth-panel").classList.remove("hidden");
          switchAuthTab("oauth");
          $("auth-panel").scrollIntoView({ behavior: "smooth", block: "nearest" });
        });
      }
      return;
    }

    const q = librarySearch.trim().toLowerCase();
    const filtered = libraryPlaylists.filter((pl) => {
      if (libraryFilter === "private" && pl.public) return false;
      if (!q) return true;
      return (
        (pl.name || "").toLowerCase().includes(q) ||
        (pl.owner || "").toLowerCase().includes(q)
      );
    });

    const privCount = libraryPlaylists.filter((p) => !p.public).length;
    countEl.textContent = `${filtered.length} shown · ${privCount} private`;

    if (filtered.length === 0) {
      grid.innerHTML = `<div class="library-empty">${libraryPlaylists.length === 0 ? "No Spotify playlists found on this account." : "No playlists match your filter."}</div>`;
      return;
    }

    const activeURI = lastSnapshot && lastSnapshot.playlist_uri ? lastSnapshot.playlist_uri : "";
    grid.innerHTML = filtered
      .map((pl) => {
        const uri = pl.uri || (pl.id ? `spotify:playlist:${pl.id}` : "");
        const isActive = activeURI && (activeURI === uri || (pl.id && activeURI.includes(pl.id)));
        const initials = (pl.name || "PL").trim().slice(0, 2).toUpperCase();
        const thumb = pl.image_url
          ? `<img class="library-thumb" src="${escapeHTML(pl.image_url)}" alt="" loading="lazy" />`
          : `<div class="library-thumb" aria-hidden="true">${escapeHTML(initials)}</div>`;

        const tags = [];
        if (!pl.public) tags.push(`<span class="vis-tag private">PRIVATE</span>`);
        if (pl.collaborative) tags.push(`<span class="vis-tag collab">COLLAB</span>`);

        return `
          <button class="library-card${isActive ? " is-active" : ""}" data-uri="${escapeHTML(uri)}" data-name="${escapeHTML(pl.name)}" type="button">
            ${thumb}
            <div class="library-card-body">
              <div class="library-card-title">${escapeHTML(pl.name)}</div>
              <div class="library-card-meta">
                ${tags.join("")}
                <span>${pl.track_count} tracks · ${escapeHTML(pl.owner || "Spotify")}</span>
              </div>
            </div>
          </button>
        `;
      })
      .join("");

    grid.querySelectorAll(".library-card").forEach((card) => {
      card.addEventListener("click", async () => {
        const uri = card.dataset.uri;
        const name = card.dataset.name;
        if (!uri) {
          setPlaylistFeedback("This playlist has no Spotify URI or ID.", "error");
          return;
        }
        $("input-playlist-uri").value = uri;
        await triggerLoadPlaylist(uri, name, card);
      });
    });
  }

  async function loadUserPlaylists() {
    const grid = $("library-grid");
    const countEl = $("library-count");
    countEl.textContent = "Loading...";
    grid.innerHTML = `<div class="library-empty">Fetching your Spotify playlists...</div>`;
    try {
      const res = await fetch("/api/playlists");
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        throw new Error(data.error || `Failed to load playlists (${res.status})`);
      }
      libraryRequiresUserAuth = Boolean(data.requires_user_auth);
      libraryAuthMethod = data.auth_method || "";
      libraryPlaylists = Array.isArray(data.playlists) ? data.playlists : [];
      libraryLoaded = true;
      renderLibraryGrid();
    } catch (err) {
      countEl.textContent = "Error";
      grid.innerHTML = `<div class="library-empty">${escapeHTML(err.message)}</div>`;
    }
  }

  $("btn-toggle-library").addEventListener("click", () => {
    const panel = $("library-browser");
    const opening = panel.classList.contains("hidden");
    panel.classList.toggle("hidden", !opening);
    $("btn-toggle-library").setAttribute("aria-expanded", String(opening));
    if (opening) {
      loadUserPlaylists();
    }
  });

  $("btn-refresh-library").addEventListener("click", () => {
    loadUserPlaylists();
  });

  $("input-library-search").addEventListener("input", (e) => {
    librarySearch = e.target.value || "";
    renderLibraryGrid();
  });

  document.querySelectorAll(".filter-btn").forEach((btn) => {
    btn.addEventListener("click", () => {
      libraryFilter = btn.dataset.filter || "all";
      document.querySelectorAll(".filter-btn").forEach((b) => b.classList.toggle("active", b === btn));
      renderLibraryGrid();
    });
  });

  $("btn-load-demo").addEventListener("click", async () => {
    $("auth-panel").classList.add("hidden");
    await triggerLoadPlaylist("demo:party", "Demo Electronic Party Set", null);
  });

  // Playback mode selector
  document.querySelectorAll(".mode-btn").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const mode = btn.dataset.mode;
      currentMode = mode;
      document.querySelectorAll(".mode-btn").forEach((b) => b.classList.toggle("active", b === btn));
      try {
        await postJSON("/api/mode", { mode });
      } catch (err) {
        showNotice(err.message, 6000);
      }
    });
  });

  // Auto cue / mix strategy selector
  document.querySelectorAll(".strategy-btn").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const strategy = btn.dataset.strategy;
      currentStrategy = strategy;
      pendingStrategy = strategy;
      strategyLockUntil = Date.now() + 2500;
      document.querySelectorAll(".strategy-btn").forEach((b) => b.classList.toggle("active", b === btn));
      const descEl = $("strategy-desc");
      if (descEl) {
        descEl.textContent = STRATEGY_DESCRIPTIONS[strategy] || STRATEGY_DESCRIPTIONS.conservative;
      }
      if (lastSnapshot) {
        renderTelemetry(lastSnapshot);
      }
      try {
        await postJSON("/api/strategy", { strategy });
      } catch (err) {
        pendingStrategy = null;
        strategyLockUntil = 0;
        showNotice(err.message, 6000);
      }
    });
  });

  // Handle OAuth redirect feedback query params (?auth=ok or ?auth_error=...)
  const params = new URLSearchParams(window.location.search);
  if (params.get("auth") === "ok") {
    $("auth-panel").classList.remove("hidden");
    setFeedback($("auth-feedback"), "Spotify OAuth connected successfully.", "ok");
    window.history.replaceState({}, "", "/");
  } else if (params.get("auth_error")) {
    $("auth-panel").classList.remove("hidden");
    setFeedback($("auth-feedback"), `Spotify OAuth failed: ${params.get("auth_error")}`, "error");
    window.history.replaceState({}, "", "/");
  }

  // Redraw canvases cleanly on window resize
  window.addEventListener("resize", () => {
    if (lastSnapshot) renderTelemetry(lastSnapshot);
  });

  connectTelemetry();
})();
