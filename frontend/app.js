/* YT Blaze v2 — frontend controller.
   Talks to the Go backend over its dynamic localhost API (Wails binding
   provides the base URL). No framework, no build step. */
(() => {
  'use strict';

  // ---------------- state ----------------
  const state = {
    apiBase: 'http://127.0.0.1:8080/api',
    up: false,
    everUp: false,
    version: '',
    mode: 'video',
    format: 'mp4',
    quality: '4k',
    audio: 'mp3',
    est: null,
    estUrl: '',
    estLoading: false,
    settings: {
      output_dir: '',
      connections: 16,
      max_parallel: 3,
      clipboard_watch: true,
      finish_sound: true,
      accent: 'blaze',
    },
    settingsLoaded: false,
    downloads: [],
    renderedIds: '',
    history: [],
    tab: 'queue',
    primed: false,
    sse: null,
    estAbort: null,
  };

  // ---------------- dom helpers ----------------
  const $ = (id) => document.getElementById(id);
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

  const urlInput = $('url-input');
  const goBtn = $('go-btn');
  const goSub = $('go-sub');
  const statusLine = $('status-line');
  const estLabel = $('est-label');
  const actionNote = $('action-note');
  const stageCard = $('stage-card');
  const urlSpinner = $('url-spinner');
  const clearBtn = $('btn-clear');
  const queueBadge = $('queue-badge');
  const historyBadge = $('history-badge');
  const dlList = $('dl-list');
  const queueEmpty = $('queue-empty');
  const histList = $('history-list');
  const historyEmpty = $('history-empty');
  const clearHistoryBtn = $('btn-clear-history');
  const toasts = $('toasts');
  const footerLive = $('footer-live');
  const footerPath = $('footer-path');

  const QUALITY_LABEL = { '4k': '4K', '1080p': '1080p', '720p': '720p', '480p': '480p', '360p': '360p' };
  const STATUS_LABEL = {
    pending: 'PENDING', resolving: 'RESOLVING', queued: 'QUEUED',
    downloading: 'DOWNLOADING', merging: 'MERGING',
    finished: 'DONE', failed: 'FAILED', cancelled: 'CANCELLED',
  };
  const URL_RE = /^https?:\/\/[^\s]+$/i;
  const URL_SCAN_RE = /https?:\/\/[^\s]+/gi;

  // ---------------- api ----------------
  async function api(path, opts = {}) {
    const res = await fetch(`${state.apiBase}${path}`, {
      headers: { 'Content-Type': 'application/json' },
      ...opts,
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    return data;
  }

  async function wailsCall(name, ...args) {
    try {
      const fn = window.go?.main?.App?.[name];
      if (typeof fn === 'function') return await fn(...args);
    } catch { /* plain browser */ }
    return undefined;
  }

  async function bindAPIBase() {
    const base = await wailsCall('APIBase');
    if (typeof base === 'string' && base.trim()) {
      state.apiBase = base.trim().replace(/\/+$/, '');
    }
  }

  // ---------------- small utilities ----------------
  function humanSize(bytes) {
    if (!bytes || bytes <= 0) return '—';
    const mb = bytes / (1024 * 1024);
    if (mb >= 1024) return `${(mb / 1024).toFixed(2)} GB`;
    if (mb >= 100) return `${Math.round(mb)} MB`;
    if (mb >= 10) return `${mb.toFixed(0)} MB`;
    return `${mb.toFixed(1)} MB`;
  }

  function formatDuration(seconds) {
    if (!seconds || seconds <= 0) return '';
    const s = Math.round(seconds);
    const h = Math.floor(s / 3600);
    const m = Math.floor((s % 3600) / 60);
    const sec = s % 60;
    if (h > 0) return `${h}:${String(m).padStart(2, '0')}:${String(sec).padStart(2, '0')}`;
    return `${m}:${String(sec).padStart(2, '0')}`;
  }

  function shortUrl(u) {
    try {
      const p = new URL(u);
      return (p.host + p.pathname).replace(/^www\./, '');
    } catch {
      return String(u).slice(0, 48);
    }
  }

  function extractUrls(text) {
    const trimmed = String(text || '').trim();
    if (!trimmed) return [];
    if (URL_RE.test(trimmed) && !/\s/.test(trimmed)) return [trimmed];
    const found = trimmed.match(URL_SCAN_RE) || [];
    return [...new Set(found)];
  }

  function status(msg, kind = '') {
    statusLine.textContent = msg || '';
    statusLine.classList.toggle('err', kind === 'err');
    statusLine.classList.toggle('good', kind === 'good');
  }

  // ---------------- toasts & sound ----------------
  function toast(type, title, sub) {
    // Collapse duplicates: refresh the newest matching toast instead of
    // stacking five of them when a batch of downloads finish together.
    const existing = toasts.querySelector(`[data-title="${CSS.escape(title)}"]`);
    if (existing) existing.remove();

    const t = document.createElement('div');
    t.className = `toast ${type}`;
    t.dataset.title = title;
    const b = document.createElement('b');
    b.textContent = title;
    t.appendChild(b);
    if (sub) {
      const s = document.createElement('span');
      s.textContent = sub;
      t.appendChild(s);
    }
    toasts.appendChild(t);
    setTimeout(() => {
      t.classList.add('out');
      setTimeout(() => t.remove(), 220);
    }, 4500);
  }

  function chime() {
    if (!state.settings?.finish_sound) return;
    try {
      const AC = window.AudioContext || window.webkitAudioContext;
      if (!AC) return;
      const ctx = new AC();
      const now = ctx.currentTime;
      [880, 1174.66].forEach((freq, i) => {
        const osc = ctx.createOscillator();
        const gain = ctx.createGain();
        osc.type = 'sine';
        osc.frequency.value = freq;
        const t0 = now + i * 0.13;
        gain.gain.setValueAtTime(0.0001, t0);
        gain.gain.exponentialRampToValueAtTime(0.1, t0 + 0.02);
        gain.gain.exponentialRampToValueAtTime(0.0001, t0 + 0.3);
        osc.connect(gain).connect(ctx.destination);
        osc.start(t0);
        osc.stop(t0 + 0.34);
      });
      setTimeout(() => ctx.close().catch(() => {}), 800);
    } catch { /* audio unavailable */ }
  }

  // ---------------- engines / health ----------------
  function setEngine(name, ready) {
    const node = document.querySelector(`.engine[data-engine="${name}"]`);
    if (node) node.dataset.ready = ready ? '1' : '0';
  }

  function applyVersion(v) {
    if (!v) return;
    state.version = v;
    $('version-chip').textContent = `v${v}`;
    $('footer-version').textContent = `v${v}`;
  }

  function setBackendUp(up, health) {
    if (up === state.up && state.everUp) return;
    state.up = up;
    if (up) {
      if (!state.everUp) {
        state.everUp = true;
        connectSSE();
        loadDownloads();
        loadHistory();
      }
      if (health) {
        setEngine('aria2', !!health.tools?.aria2);
        setEngine('ytdlp', !!health.tools?.ytdlp);
        setEngine('ffmpeg', !!health.tools?.ffmpeg);
        applyVersion(health.version);
        if (health.settings && !state.settingsLoaded) {
          state.settings = health.settings;
          state.settingsLoaded = true;
          applySettings(state.settings);
        }
        if (health.output_dir) footerPath.textContent = health.output_dir;
      }
      status('');
    } else {
      ['aria2', 'ytdlp', 'ffmpeg'].forEach((n) => setEngine(n, false));
      if (state.sse) { state.sse.close(); state.sse = null; }
      if (!state.everUp) status('Warming up engines — first launch installs yt-dlp + ffmpeg once.');
      else status('Reconnecting to the engine…', 'err');
    }
    updateAction();
  }

  async function healthLoop() {
    for (;;) {
      let health = null;
      try {
        health = await api('/health', { signal: AbortSignal.timeout(1400) });
      } catch {
        health = null;
      }
      setBackendUp(!!health, health);
      if (health) {
        setEngine('aria2', !!health.tools?.aria2);
        setEngine('ytdlp', !!health.tools?.ytdlp);
        setEngine('ffmpeg', !!health.tools?.ffmpeg);
      }
      await sleep(health ? 5000 : 900);
    }
  }

  async function initErrorWatch() {
    for (let i = 0; i < 120; i++) {
      const err = await wailsCall('InitError');
      if (err) {
        const banner = $('boot-banner');
        $('boot-error').textContent = err;
        banner.hidden = false;
        return;
      }
      if (state.everUp) return;
      await sleep(2000);
    }
  }

  // ---------------- estimates & preview ----------------
  let estTimer = null;

  function scheduleEstimate(delay = 650) {
    clearTimeout(estTimer);
    estTimer = setTimeout(fetchEstimate, delay);
  }

  function resetEstimate() {
    if (state.estAbort) { state.estAbort.abort(); state.estAbort = null; }
    state.est = null;
    state.estUrl = '';
    state.estLoading = false;
    urlSpinner.hidden = true;
    setStage('idle');
    updateSizes();
    updateAction();
  }

  async function fetchEstimate() {
    const url = extractUrls(urlInput.value)[0] || '';
    if (!url) { resetEstimate(); return; }
    if (state.est && state.estUrl === url) { updateSizes(); updateAction(); return; }

    if (state.estAbort) state.estAbort.abort();
    const ac = new AbortController();
    state.estAbort = ac;
    state.estLoading = true;
    urlSpinner.hidden = false;
    setStage('loading');
    updateAction();

    try {
      const data = await api('/estimate', {
        method: 'POST',
        body: JSON.stringify({ url }),
        signal: ac.signal,
      });
      if ((extractUrls(urlInput.value)[0] || '') !== url) return;
      state.est = data;
      state.estUrl = url;
      state.estLoading = false;
      renderPreview(data);
      setStage('ready');
      updateSizes();
      updateAction();
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      if ((extractUrls(urlInput.value)[0] || '') !== url) return;
      state.est = null;
      state.estUrl = '';
      state.estLoading = false;
      setStage('idle');
      updateSizes();
      updateAction();
      if (err && err.message) status(err.message, 'err');
    } finally {
      if (state.estAbort === ac) {
        state.estAbort = null;
        urlSpinner.hidden = true;
      }
    }
  }

  function setStage(mode) {
    stageCard.dataset.state = mode;
  }

  function renderPreview(data) {
    state.est = data;
    const img = $('preview-img');
    const thumb = document.querySelector('.preview-thumb');
    if (data.thumb) {
      img.src = data.thumb;
      img.hidden = false;
      thumb.classList.remove('blank');
    } else {
      img.removeAttribute('src');
      img.hidden = true;
      thumb.classList.add('blank');
    }
    $('preview-duration').textContent = formatDuration(data.duration_s);
    $('preview-title').textContent = data.title || 'Untitled media';
    const bits = [];
    if (data.uploader) bits.push(data.uploader);
    if (data.duration_s) bits.push(formatDuration(data.duration_s));
    $('preview-sub').textContent = bits.join('  ·  ') || 'Ready to download';

    const chips = $('preview-chips');
    chips.textContent = '';
    const topQ = topQuality(data);
    if (topQ) chips.appendChild(chip(`UP TO ${topQ.toUpperCase()}`, true));
    if (data.video?.mp4) chips.appendChild(chip('MP4 READY'));
    chips.appendChild(chip('16× PARALLEL'));
    $('preview-eyebrow').textContent = 'READY TO DOWNLOAD';
  }

  function chip(text, hot) {
    const s = document.createElement('span');
    s.className = `preview-chip${hot ? ' hot' : ''}`;
    s.textContent = text;
    return s;
  }

  function topQuality(data) {
    const order = ['4k', '1080p', '720p', '480p', '360p'];
    const sizes = data?.video?.mp4 || {};
    for (const q of order) {
      if ((sizes[q] || 0) > 0) return QUALITY_LABEL[q];
    }
    return '';
  }

  function selectedBytes() {
    if (!state.est) return 0;
    if (state.mode === 'audio') return state.est.audio?.[state.audio] || 0;
    const byContainer = state.est.video || {};
    return byContainer[state.format]?.[state.quality]
      || byContainer.mp4?.[state.quality]
      || 0;
  }

  function updateSizes() {
    document.querySelectorAll('#video-quality .q-card').forEach((card) => {
      const q = card.dataset.q;
      const sizeEl = card.querySelector('[data-size]');
      const bytes = state.est?.video?.[state.format]?.[q] || state.est?.video?.mp4?.[q] || 0;
      sizeEl.textContent = bytes ? `≈ ${humanSize(bytes)}` : '—';
    });
    document.querySelectorAll('#audio-quality .a-card').forEach((card) => {
      const a = card.dataset.a;
      const sizeEl = card.querySelector('[data-size]');
      const bytes = state.est?.audio?.[a] || 0;
      sizeEl.textContent = bytes ? `≈ ${humanSize(bytes)}` : '—';
    });
  }

  function updateAction() {
    const urls = extractUrls(urlInput.value);
    const valid = urls.length > 0;
    goBtn.disabled = !valid || !state.up;
    if (state.mode === 'audio') {
      goSub.textContent = `${state.audio.toUpperCase()} · AUDIO ONLY`;
    } else {
      goSub.textContent = `${state.format.toUpperCase()} · ${QUALITY_LABEL[state.quality] || state.quality}`;
    }
    const bytes = selectedBytes();
    if (bytes > 0) {
      estLabel.textContent = `≈ ${humanSize(bytes)}`;
    } else if (state.estLoading) {
      estLabel.textContent = 'estimating…';
    } else {
      estLabel.textContent = '—';
    }
    if (urls.length > 1) {
      actionNote.textContent = `${urls.length} links detected — all will queue`;
    } else {
      actionNote.textContent = `${state.settings.connections || 16} connections per file`;
    }
  }

  // ---------------- mode & options ----------------
  function setMode(mode) {
    state.mode = mode;
    document.querySelectorAll('#mode-switch button').forEach((b) => {
      b.classList.toggle('active', b.dataset.mode === mode);
    });
    $('video-options').hidden = mode !== 'video';
    $('audio-options').hidden = mode !== 'audio';
    $('options-note').textContent = mode === 'audio'
      ? `Extracting audio as ${state.audio.toUpperCase()}`
      : 'Estimated sizes update as you type';
    updateSizes();
    updateAction();
  }

  function wireSelect(containerId, attr, onChange) {
    const box = $(containerId);
    box.addEventListener('click', (e) => {
      const btn = e.target.closest(`button[${attr}]`);
      if (!btn || !box.contains(btn)) return;
      box.querySelectorAll(`button[${attr}]`).forEach((b) => b.classList.toggle('active', b === btn));
      onChange(btn.getAttribute(attr));
    });
  }

  document.querySelectorAll('#mode-switch button').forEach((btn) => {
    btn.addEventListener('click', () => setMode(btn.dataset.mode));
  });

  wireSelect('format-btns', 'data-format', (v) => {
    state.format = v;
    if (state.mode === 'audio') setMode('video');
    updateSizes();
    updateAction();
  });
  wireSelect('video-quality', 'data-q', (v) => {
    state.quality = v;
    setMode('video');
    updateAction();
  });
  wireSelect('audio-quality', 'data-a', (v) => {
    state.audio = v;
    setMode('audio');
    updateAction();
  });

  // default selections matched to the markup
  document.querySelector('#format-btns [data-format="mp4"]')?.classList.add('active');
  document.querySelector('#video-quality [data-q="4k"]')?.classList.add('active');
  document.querySelector('#audio-quality [data-a="mp3"]')?.classList.add('active');

  // ---------------- url input ----------------
  urlInput.addEventListener('input', () => {
    const has = urlInput.value.trim().length > 0;
    clearBtn.hidden = !has;
    state.est = null;
    state.estUrl = '';
    const urls = extractUrls(urlInput.value);
    if (!urls.length) {
      resetEstimate();
    } else {
      scheduleEstimate();
    }
    updateAction();
  });

  urlInput.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      startDownload();
    }
  });

  clearBtn.addEventListener('click', () => {
    urlInput.value = '';
    clearBtn.hidden = true;
    resetEstimate();
    urlInput.focus();
  });

  $('btn-paste').addEventListener('click', async () => {
    try {
      const text = await navigator.clipboard.readText();
      if (text && text.trim()) {
        urlInput.value = text.trim();
        clearBtn.hidden = false;
        urlInput.dispatchEvent(new Event('input'));
      }
    } catch {
      urlInput.focus();
      toast('info', 'Clipboard unavailable', 'Paste with Ctrl+V instead.');
    }
  });

  // Clipboard watch on window focus.
  window.addEventListener('focus', async () => {
    if (!state.settings?.clipboard_watch) return;
    if (urlInput.value.trim() || document.activeElement === urlInput) return;
    if (!$('settings-backdrop').hidden) return;
    try {
      const text = (await navigator.clipboard.readText()).trim();
      if (!text || text.length > 2048) return;
      if (!/^https?:\/\//i.test(text)) return;
      if (!URL_RE.test(text.split(/\s/)[0])) return;
      urlInput.value = text.split(/\s/)[0];
      clearBtn.hidden = false;
      urlInput.dispatchEvent(new Event('input'));
      status('Link picked up from the clipboard.');
    } catch { /* clipboard permission */ }
  });

  // ---------------- download start ----------------
  async function startDownload() {
    const urls = extractUrls(urlInput.value);
    if (!urls.length) {
      urlInput.focus();
      status('Paste a valid link first — it must start with http:// or https://', 'err');
      return;
    }
    if (!state.up) {
      status('Engines are still warming up — give it a few seconds.', 'err');
      return;
    }

    const base = {
      container: state.format,
      quality: state.quality,
      audio_only: state.mode === 'audio',
      audio: state.audio,
    };

    goBtn.disabled = true;
    status(urls.length > 1 ? `Queueing ${urls.length} downloads…` : 'Queueing download…');

    const results = await Promise.allSettled(
      urls.map((url) => api('/download', { method: 'POST', body: JSON.stringify({ ...base, url }) }))
    );
    const ok = results.filter((r) => r.status === 'fulfilled').length;
    const bad = results.find((r) => r.status === 'rejected');

    goBtn.disabled = false;
    if (ok > 0) {
      toast('info', ok === 1 ? 'Download queued' : `${ok} downloads queued`,
        ok === 1 ? urls[0] : 'Running with your current format and quality.');
      urlInput.value = '';
      clearBtn.hidden = true;
      resetEstimate();
      switchTab('queue');
      loadDownloads();
      status('');
    }
    if (bad) {
      toast('error', 'Could not queue download', bad.reason?.message || 'unknown error');
      status(bad.reason?.message || 'Could not queue download', 'err');
    }
    updateAction();
  }

  goBtn.addEventListener('click', startDownload);

  // ---------------- SSE ----------------
  function connectSSE() {
    if (state.sse) return;
    let es;
    try {
      es = new EventSource(`${state.apiBase}/progress/stream`);
    } catch {
      return;
    }
    state.sse = es;
    es.onmessage = (e) => {
      let ev;
      try { ev = JSON.parse(e.data); } catch { return; }
      handleProgress(ev);
    };
    es.onerror = () => { /* EventSource retries on its own */ };
  }

  function handleProgress(ev) {
    if (Array.isArray(ev.downloads)) reconcileDownloads(ev.downloads);
    const active = ev.active_count || 0;
    if (active > 0) {
      footerLive.textContent = `${active} ACTIVE · ${ev.speed || '—'}`;
      footerLive.classList.add('hot');
    } else {
      footerLive.textContent = 'IDLE';
      footerLive.classList.remove('hot');
    }
  }

  function reconcileDownloads(items) {
    const prev = new Map(state.downloads.map((d) => [d.id, d.status]));
    state.downloads = items;

    const active = items.filter((d) => isActive(d)).length;
    queueBadge.textContent = String(active);

    for (const d of items) {
      const old = prev.get(d.id);
      if (old && old !== d.status) {
        if (d.status === 'finished') {
          toast('success', 'Download finished', d.title || d.url);
          chime();
          loadHistory();
        } else if (d.status === 'failed') {
          toast('error', 'Download failed', `${d.title || d.url} — ${d.error || 'unknown error'}`);
        } else if (d.status === 'cancelled') {
          toast('info', 'Download cancelled', d.title || d.url);
        }
      }
    }
    state.primed = true;

    const ids = items.map((d) => d.id).join('|');
    if (ids !== state.renderedIds) {
      renderQueue();
    } else {
      items.forEach((d) => patchCard(d));
    }
    if (!items.length) {
      queueEmpty.hidden = false;
    } else {
      queueEmpty.hidden = true;
    }
  }

  function isActive(d) {
    return ['pending', 'resolving', 'queued', 'downloading', 'merging'].includes(d.status);
  }

  async function loadDownloads() {
    try {
      const items = await api('/downloads', { signal: AbortSignal.timeout(3000) });
      if (Array.isArray(items)) reconcileDownloads(items);
    } catch { /* backend warming */ }
  }

  // ---------------- queue rendering ----------------
  function renderQueue() {
    dlList.textContent = '';
    queueEmpty.hidden = state.downloads.length > 0;
    for (const d of state.downloads) {
      dlList.appendChild(buildCard(d));
    }
    state.renderedIds = state.downloads.map((d) => d.id).join('|');
  }

  function buildCard(d) {
    const card = document.createElement('div');
    card.className = 'dl-card';
    card.dataset.id = d.id;

    const thumb = document.createElement('div');
    thumb.className = 'dl-thumb';
    if (d.thumb) {
      const img = document.createElement('img');
      img.alt = '';
      img.referrerPolicy = 'no-referrer';
      img.loading = 'lazy';
      img.src = d.thumb;
      img.addEventListener('error', () => img.remove(), { once: true });
      thumb.appendChild(img);
    } else {
      const no = document.createElement('div');
      no.className = 'noimg';
      no.textContent = 'FLAME';
      thumb.appendChild(no);
    }

    const body = document.createElement('div');
    body.className = 'dl-body';

    const head = document.createElement('div');
    head.className = 'dl-head';
    const title = document.createElement('span');
    title.className = 'dl-title';
    const pill = document.createElement('span');
    pill.className = 'pill';
    head.append(title, pill);

    const sub = document.createElement('div');
    sub.className = 'dl-sub';

    const bar = document.createElement('div');
    bar.className = 'dl-bar';
    const fill = document.createElement('i');
    bar.appendChild(fill);

    const stats = document.createElement('div');
    stats.className = 'dl-stats';

    body.append(head, sub, bar, stats);

    const foot = document.createElement('div');
    foot.className = 'dl-foot';

    card.append(thumb, body, foot);
    patchCard(d, card);
    return card;
  }

  function patchCard(d, cardEl) {
    const card = cardEl || dlList.querySelector(`.dl-card[data-id="${CSS.escape(d.id)}"]`);
    if (!card) return;

    card.classList.toggle('running', isActive(d));
    card.classList.toggle('done', d.status === 'finished');
    card.classList.toggle('err', d.status === 'failed');

    const title = card.querySelector('.dl-title');
    title.textContent = d.title || shortUrl(d.url || '');
    title.title = d.title || d.url || '';

    const pill = card.querySelector('.pill');
    if (pill.dataset.status !== d.status) {
      pill.dataset.status = d.status;
      pill.className = `pill ${d.status}`;
      pill.textContent = STATUS_LABEL[d.status] || d.status.toUpperCase();
    }

    const sub = card.querySelector('.dl-sub');
    const bits = [];
    if (d.audio_only) bits.push(`${(d.container || 'mp3').toUpperCase()} AUDIO`);
    else if (d.container) bits.push(d.container.toUpperCase());
    if (d.engine) bits.push(d.engine.toUpperCase());
    if (d.uploader) bits.push(d.uploader);
    sub.textContent = bits.join('  ·  ');

    const fill = card.querySelector('.dl-bar > i');
    const pct = d.status === 'finished' ? 100 : Math.max(0, Math.min(100, d.progress || 0));
    fill.style.width = `${pct.toFixed(1)}%`;

    const stats = card.querySelector('.dl-stats');
    stats.textContent = '';
    if (d.status === 'downloading') {
      stats.append(stat(d.speed || '—', 'spd'));
      stats.append(stat(`ETA ${d.eta || '—'}`));
      if (d.total_bytes > 0) stats.append(stat(sizePair(d)));
    } else if (d.status === 'merging') {
      stats.append(stat('Merging streams…'));
    } else if (d.status === 'queued' || d.status === 'pending') {
      stats.append(stat('Waiting for a free slot'));
    } else if (d.status === 'resolving') {
      stats.append(stat('Resolving streams…'));
    } else if (d.status === 'finished') {
      if (d.total_bytes > 0) stats.append(stat(humanSize(d.total_bytes)));
      if (d.engine) stats.append(stat(`via ${d.engine}`));
    } else if (d.status === 'failed') {
      stats.append(stat(d.error || 'failed', 'bad'));
    } else if (d.status === 'cancelled') {
      stats.append(stat('Cancelled'));
    }

    if (card.dataset.status !== d.status) {
      card.dataset.status = d.status;
      rebuildFoot(card, d);
    }
  }

  function stat(text, cls) {
    const s = document.createElement('span');
    if (cls) s.className = cls;
    s.textContent = text;
    return s;
  }

  function sizePair(d) {
    const done = d.done_bytes || 0;
    const total = d.total_bytes || 0;
    if (!total) return humanSize(done);
    return `${humanSize(done)} / ${humanSize(total)}`;
  }

  function rebuildFoot(card, d) {
    const foot = card.querySelector('.dl-foot');
    foot.textContent = '';
    const add = (label, cls, fn) => {
      const b = document.createElement('button');
      b.className = `mini-btn ${cls || ''}`;
      b.textContent = label;
      b.addEventListener('click', fn);
      foot.appendChild(b);
      return b;
    };
    const spacer = document.createElement('span');
    spacer.className = 'spacer';

    if (isActive(d)) {
      add('CANCEL', 'danger', async () => {
        try { await api(`/downloads/${encodeURIComponent(d.id)}`, { method: 'DELETE' }); }
        catch (err) { toast('error', 'Cancel failed', err.message); }
      });
    } else if (d.status === 'finished') {
      if (d.file_path) {
        add('OPEN', 'accent', () => openDownload(d, false));
        add('FOLDER', '', () => openDownload(d, true));
      }
      foot.appendChild(spacer);
      add('✕', 'danger', () => dismissDownload(d));
    } else if (d.status === 'failed' || d.status === 'cancelled') {
      add('RETRY', 'accent', async () => {
        try {
          await api(`/downloads/${encodeURIComponent(d.id)}/retry`, { method: 'POST' });
          loadDownloads();
        } catch (err) {
          toast('error', 'Retry failed', err.message);
        }
      });
      if (d.file_path) add('FOLDER', '', () => openDownload(d, true));
      foot.appendChild(spacer);
      add('✕', 'danger', () => dismissDownload(d));
    } else {
      foot.appendChild(spacer);
    }
  }

  async function openDownload(d, reveal) {
    try {
      await api(`/downloads/${encodeURIComponent(d.id)}/${reveal ? 'reveal' : 'open'}`, { method: 'POST' });
    } catch (err) {
      toast('error', reveal ? 'Could not open folder' : 'Could not open file', err.message);
    }
  }

  async function dismissDownload(d) {
    try {
      await api(`/downloads/${encodeURIComponent(d.id)}`, { method: 'DELETE' });
      state.downloads = state.downloads.filter((x) => x.id !== d.id);
      renderQueue();
    } catch (err) {
      toast('error', 'Could not dismiss', err.message);
    }
  }

  // ---------------- history ----------------
  async function loadHistory() {
    try {
      const items = await api('/history', { signal: AbortSignal.timeout(3000) });
      if (Array.isArray(items)) {
        state.history = items;
        renderHistory();
      }
    } catch { /* warming */ }
  }

  function renderHistory() {
    histList.textContent = '';
    historyEmpty.hidden = state.history.length > 0;
    clearHistoryBtn.hidden = state.history.length === 0;
    historyBadge.textContent = String(state.history.length);

    for (const h of state.history) {
      const card = document.createElement('div');
      card.className = 'hist-card';
      card.title = h.url;

      const thumb = document.createElement('div');
      thumb.className = 'hist-thumb';
      if (h.thumb) {
        const img = document.createElement('img');
        img.alt = '';
        img.referrerPolicy = 'no-referrer';
        img.loading = 'lazy';
        img.src = h.thumb;
        img.addEventListener('error', () => img.remove(), { once: true });
        thumb.appendChild(img);
      }

      const body = document.createElement('div');
      body.className = 'hist-body';
      const title = document.createElement('div');
      title.className = 'hist-title';
      title.textContent = h.title || shortUrl(h.url);
      const meta = document.createElement('div');
      meta.className = 'hist-meta';
      const date = h.at ? new Date(h.at).toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) : '';
      const bits = [date];
      if (h.size_bytes) bits.push(humanSize(h.size_bytes));
      if (h.audio_only) bits.push('AUDIO');
      else if (h.container) bits.push(h.container.toUpperCase());
      meta.textContent = bits.filter(Boolean).join('  ·  ');
      body.append(title, meta);

      const actions = document.createElement('div');
      actions.className = 'hist-actions';
      const reuse = document.createElement('button');
      reuse.className = 'mini-btn accent';
      reuse.textContent = 'USE';
      reuse.addEventListener('click', (e) => {
        e.stopPropagation();
        urlInput.value = h.url;
        clearBtn.hidden = false;
        urlInput.dispatchEvent(new Event('input'));
        switchTab('queue');
        window.scrollTo(0, 0);
        urlInput.focus();
      });
      const del = document.createElement('button');
      del.className = 'mini-btn danger';
      del.textContent = '✕';
      del.addEventListener('click', async (e) => {
        e.stopPropagation();
        try {
          await api(`/history/${encodeURIComponent(h.id)}`, { method: 'DELETE' });
          loadHistory();
        } catch (err) {
          toast('error', 'Could not remove entry', err.message);
        }
      });
      actions.append(reuse, del);

      card.append(thumb, body, actions);
      card.addEventListener('click', () => {
        urlInput.value = h.url;
        clearBtn.hidden = false;
        urlInput.dispatchEvent(new Event('input'));
        switchTab('queue');
        urlInput.focus();
      });
      histList.appendChild(card);
    }
  }

  let clearArm = null;
  clearHistoryBtn.addEventListener('click', async () => {
    if (!clearArm) {
      clearHistoryBtn.textContent = 'CLICK AGAIN TO CLEAR';
      clearArm = setTimeout(() => {
        clearHistoryBtn.textContent = 'CLEAR HISTORY';
        clearArm = null;
      }, 3000);
      return;
    }
    clearTimeout(clearArm);
    clearArm = null;
    clearHistoryBtn.textContent = 'CLEAR HISTORY';
    try {
      await api('/history', { method: 'DELETE' });
      loadHistory();
      toast('info', 'History cleared');
    } catch (err) {
      toast('error', 'Could not clear history', err.message);
    }
  });

  // ---------------- tabs ----------------
  function switchTab(tab) {
    state.tab = tab;
    document.querySelectorAll('.lib-tab').forEach((b) => b.classList.toggle('active', b.dataset.tab === tab));
    $('pane-queue').hidden = tab !== 'queue';
    $('pane-history').hidden = tab !== 'history';
    if (tab === 'history') loadHistory();
  }
  document.querySelectorAll('.lib-tab').forEach((b) => {
    b.addEventListener('click', () => switchTab(b.dataset.tab));
  });

  // ---------------- settings ----------------
  const settingsBackdrop = $('settings-backdrop');
  let draft = null;

  function fillSettings(s) {
    $('settings-outdir').value = s.output_dir || '';
    $('set-connections').querySelectorAll('button').forEach((b) => {
      b.classList.toggle('active', Number(b.dataset.val) === s.connections);
    });
    $('set-parallel').querySelectorAll('button').forEach((b) => {
      b.classList.toggle('active', Number(b.dataset.val) === s.max_parallel);
    });
    $('set-clipboard').setAttribute('aria-checked', String(!!s.clipboard_watch));
    $('set-sound').setAttribute('aria-checked', String(!!s.finish_sound));
    $('set-accent').querySelectorAll('.swatch').forEach((b) => {
      b.classList.toggle('active', b.dataset.accent === s.accent);
    });
  }

  function openSettings() {
    draft = { ...state.settings };
    fillSettings(draft);
    settingsBackdrop.hidden = false;
  }

  function closeSettings() {
    settingsBackdrop.hidden = true;
    document.body.dataset.accent = state.settings.accent || 'blaze';
    draft = null;
  }

  function wireSeg(containerId, key) {
    $(containerId).addEventListener('click', (e) => {
      const btn = e.target.closest('button[data-val]');
      if (!btn || !draft) return;
      draft[key] = Number(btn.dataset.val);
      $(containerId).querySelectorAll('button').forEach((b) => b.classList.toggle('active', b === btn));
    });
  }
  wireSeg('set-connections', 'connections');
  wireSeg('set-parallel', 'max_parallel');

  $('set-clipboard').addEventListener('click', () => {
    if (!draft) return;
    draft.clipboard_watch = !draft.clipboard_watch;
    $('set-clipboard').setAttribute('aria-checked', String(draft.clipboard_watch));
  });
  $('set-sound').addEventListener('click', () => {
    if (!draft) return;
    draft.finish_sound = !draft.finish_sound;
    $('set-sound').setAttribute('aria-checked', String(draft.finish_sound));
  });

  $('set-accent').addEventListener('click', (e) => {
    const btn = e.target.closest('.swatch');
    if (!btn || !draft) return;
    draft.accent = btn.dataset.accent;
    $('set-accent').querySelectorAll('.swatch').forEach((b) => b.classList.toggle('active', b === btn));
    document.body.dataset.accent = draft.accent;
  });

  $('btn-browse').addEventListener('click', async () => {
    const picked = await wailsCall('PickOutputDir', $('settings-outdir').value);
    if (typeof picked === 'string' && picked.trim()) {
      $('settings-outdir').value = picked;
    }
  });

  $('settings-save').addEventListener('click', async () => {
    if (!draft) return;
    const payload = {
      ...draft,
      output_dir: $('settings-outdir').value.trim() || draft.output_dir,
    };
    try {
      const saved = await api('/settings', { method: 'PUT', body: JSON.stringify(payload) });
      state.settings = saved;
      state.settingsLoaded = true;
      applySettings(saved);
      settingsBackdrop.hidden = true;
      draft = null;
      toast('success', 'Settings saved');
    } catch (err) {
      toast('error', 'Could not save settings', err.message);
    }
  });

  $('settings-cancel').addEventListener('click', closeSettings);
  $('settings-close').addEventListener('click', closeSettings);
  settingsBackdrop.addEventListener('click', (e) => {
    if (e.target === settingsBackdrop) closeSettings();
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && !settingsBackdrop.hidden) closeSettings();
  });

  function applySettings(s) {
    document.body.dataset.accent = s.accent || 'blaze';
    footerPath.textContent = s.output_dir || '';
    footerPath.parentElement.title = s.output_dir || '';
    updateAction();
  }

  $('btn-settings').addEventListener('click', openSettings);

  // ---------------- folder links ----------------
  async function showFolder() {
    const dir = state.settings.output_dir;
    const res = await wailsCall('ShowOutputDir');
    if (res === undefined && dir) {
      // plain browser dev fallback: nothing to open
      toast('info', 'Downloads folder', dir);
    }
  }
  $('btn-folder').addEventListener('click', showFolder);
  $('footer-folder').addEventListener('click', showFolder);

  // ---------------- boot ----------------
  (async () => {
    await bindAPIBase();
    initErrorWatch();
    healthLoop();
  })();
})();

/* Rail navigation bridges — the floating icon rail dispatches to the
   real controls that already live in the top bar / library tabs. */
(() => {
  'use strict';
  const $id = (id) => document.getElementById(id);
  const railBtns = Array.from(document.querySelectorAll('.rail-btn[data-rail]'));
  const setActive = (key) => {
    railBtns.forEach((b) => b.classList.toggle('active', b.dataset.rail === key));
  };
  railBtns.forEach((btn) => {
    btn.addEventListener('click', () => {
      const key = btn.dataset.rail;
      if (key === 'home') {
        $id('url-input')?.focus();
        setActive('home');
      } else if (key === 'queue' || key === 'history') {
        document.querySelector(`.lib-tab[data-tab="${key}"]`)?.click();
        setActive(key);
      } else if (key === 'folder') {
        $id('btn-folder')?.click();
      } else if (key === 'settings') {
        $id('btn-settings')?.click();
      }
    });
  });
})();
