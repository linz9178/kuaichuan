(() => {
  const memoryStore = new Map();
  function safeStorageGet(key) {
    try {
      const v = window.localStorage && window.localStorage.getItem(key);
      if (v !== null && v !== undefined) return v;
    } catch (_) {}
    return memoryStore.has(key) ? memoryStore.get(key) : null;
  }
  function safeStorageSet(key, val) {
    memoryStore.set(key, String(val));
    try {
      if (window.localStorage) window.localStorage.setItem(key, String(val));
    } catch (_) {}
  }

  const clientIdKey = 'kuaichuan_client_id';
  let clientId = safeStorageGet(clientIdKey);
  if (!clientId) {
    clientId = 'm_' + Math.random().toString(36).slice(2, 12);
    safeStorageSet(clientIdKey, clientId);
  }

  const state = {
    items: [],
    itemsVersion: 0,
    latestWsVersion: 0,
    filter: 'all',
    chunkSize: 4 * 1024 * 1024,
    uploads: new Map(),
    uploadQueue: [],
    activeUploadCount: 0,
    maxConcurrentFiles: 2,
    ws: null,
    authBlocked: false,
  };

  const ICONS = {
    file: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/></svg>',
    folder: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>',
    text: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 7V5h16v2"/><path d="M12 5v14"/><path d="M9 19h6"/></svg>',
  };

  const els = {
    connPill: document.getElementById('connPill'),
    connText: document.getElementById('connText'),
    deviceInfo: document.getElementById('deviceInfo'),
    offlineBanner: document.getElementById('offlineBanner'),
    reconnectNowBtn: document.getElementById('reconnectNowBtn'),
    pwaTip: document.getElementById('pwaTip'),
    pwaTipText: document.getElementById('pwaTipText'),
    dismissTipBtn: document.getElementById('dismissTipBtn'),
    fileInput: document.getElementById('fileInput'),
    mediaInput: document.getElementById('mediaInput'),
    quickPasteBtn: document.getElementById('quickPasteBtn'),
    uploadList: document.getElementById('uploadList'),
    textInput: document.getElementById('textInput'),
    sendTextBtn: document.getElementById('sendTextBtn'),
    refreshBtn: document.getElementById('refreshBtn'),
    filterTabs: document.getElementById('filterTabs'),
    pendingTabBtn: document.getElementById('pendingTabBtn'),
    itemList: document.getElementById('itemList'),
    batchBar: document.getElementById('batchBar'),
    batchTitle: document.getElementById('batchTitle'),
    batchSub: document.getElementById('batchSub'),
    lightbox: document.getElementById('lightbox'),
    lightboxImg: document.getElementById('lightboxImg'),
    lightboxCopy: document.getElementById('lightboxCopy'),
    lightboxDownload: document.getElementById('lightboxDownload'),
    lightboxClose: document.getElementById('lightboxClose'),
    pairModal: document.getElementById('pairModal'),
    pairCodeInput: document.getElementById('pairCodeInput'),
    pairSubmitBtn: document.getElementById('pairSubmitBtn'),
    pairError: document.getElementById('pairError'),
    toast: document.getElementById('toast'),
  };

  function showToast(msg) {
    els.toast.textContent = msg;
    els.toast.hidden = false;
    clearTimeout(showToast._t);
    showToast._t = setTimeout(() => {
      els.toast.hidden = true;
    }, 2400);
  }

  function formatSize(bytes) {
    if (!bytes) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB'];
    let i = 0;
    let v = bytes;
    while (v >= 1024 && i < units.length - 1) {
      v /= 1024;
      i++;
    }
    return `${v.toFixed(i === 0 ? 0 : 2)} ${units[i]}`;
  }

  function formatTime(iso) {
    if (!iso) return '';
    return new Date(iso).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  }

  function formatETA(remainingBytes, speedBps) {
    if (!remainingBytes || remainingBytes <= 0 || !speedBps || speedBps <= 1024) return '';
    const sec = Math.max(1, Math.round(remainingBytes / speedBps));
    if (sec < 60) return ` · 约 ${sec} 秒`;
    const m = Math.floor(sec / 60);
    const s = sec % 60;
    return ` · 约 ${m} 分 ${s} 秒`;
  }

  function extractFirstURL(text) {
    if (!text) return '';
    const m = String(text).match(/https?:\/\/[^\s<>"'()]+/i);
    return m ? m[0].replace(/[.,;:!?。，；：！？]+$/, '') : '';
  }

  function getFileBadge(name) {
    const raw = String(name || '');
    const dot = raw.lastIndexOf('.');
    if (dot <= 0 || dot === raw.length - 1) return null;
    const ext = raw.slice(dot + 1).toLowerCase();
    const label = ext.length > 4 ? ext.slice(0, 4).toUpperCase() : ext.toUpperCase();
    let tone = 'neutral';
    if (['pdf', 'doc', 'docx', 'ppt', 'pptx', 'pages', 'key', 'md'].includes(ext)) tone = 'doc';
    else if (['xls', 'xlsx', 'csv', 'numbers', 'mp3', 'wav', 'flac', 'm4a', 'aac'].includes(ext)) tone = 'sage';
    else if (['zip', 'rar', '7z', 'tar', 'gz', 'mp4', 'mov', 'mkv', 'avi', 'webm', 'apk', 'hap'].includes(ext)) tone = 'warm';
    return { label, tone };
  }

  function escapeHtml(str) {
    return String(str || '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  const isStandalone = window.matchMedia('(display-mode: standalone)').matches || window.navigator.standalone;
  const isIOS = /iP(hone|ad|od)/i.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  if (els.pwaTipText && isIOS) {
    els.pwaTipText.innerHTML = '<strong>添加到主屏幕随时用：</strong>打开浏览器底部「分享 → 添加到主屏幕」，以后插线点图标即可秒开。';
  }
  if (!isStandalone && !safeStorageGet('kuaichuan_hide_tip')) {
    els.pwaTip.hidden = false;
  }
  els.dismissTipBtn.addEventListener('click', () => {
    els.pwaTip.hidden = true;
    safeStorageSet('kuaichuan_hide_tip', '1');
  });

  let swReg = null;
  let pendingSWWorker = null;
  let allowSWReload = false;
  let reloadedForSW = false;

  function isPageIdleForSWUpdate() {
    if (state.uploadQueue.length > 0 || state.activeUploadCount > 0) return false;
    for (const t of state.uploads.values()) {
      if (t.status === 'uploading' || t.status === 'queued') return false;
    }
    if (els.textInput && els.textInput.value.trim()) return false;
    return true;
  }

  function tryActivatePendingSW() {
    if (!pendingSWWorker || !isPageIdleForSWUpdate()) return;
    const worker = pendingSWWorker;
    pendingSWWorker = null;
    allowSWReload = true;
    try {
      worker.postMessage({ type: 'SKIP_WAITING' });
    } catch (_) {}
  }

  if ('serviceWorker' in navigator && window.isSecureContext) {
    const hadController = !!navigator.serviceWorker.controller;
    navigator.serviceWorker.addEventListener('controllerchange', () => {
      if (hadController && allowSWReload && !reloadedForSW) {
        reloadedForSW = true;
        window.location.reload();
      }
    });
    navigator.serviceWorker.register('/sw.js').then((reg) => {
      swReg = reg;
      const handleWaiting = (worker) => {
        if (!worker || !navigator.serviceWorker.controller) return;
        pendingSWWorker = worker;
        if (isPageIdleForSWUpdate()) {
          tryActivatePendingSW();
        } else {
          showToast('发现新版本，将在传输完成后自动更新');
        }
      };
      if (reg.waiting) {
        handleWaiting(reg.waiting);
      }
      reg.addEventListener('updatefound', () => {
        const next = reg.installing;
        if (!next) return;
        next.addEventListener('statechange', () => {
          if (next.state === 'installed') {
            handleWaiting(next);
          }
        });
      });
      reg.update().catch(() => {});
    }).catch(() => {});
  }

  function showPairModal(errMsg) {
    state.authBlocked = true;
    clearTimeout(wsRetryTimer);
    clearTimeout(bootRetryTimer);
    if (state.ws) {
      const old = state.ws;
      state.ws = null;
      old.onclose = null;
      old.onerror = null;
      try { old.close(); } catch (_) {}
    }
    setConnStatus(false, '待配对验证');
    if (els.pairError) {
      if (errMsg) {
        els.pairError.textContent = errMsg;
        els.pairError.hidden = false;
      } else {
        els.pairError.hidden = true;
      }
    }
    if (els.pairModal) {
      els.pairModal.hidden = false;
      if (els.pairCodeInput) {
        setTimeout(() => els.pairCodeInput.focus(), 50);
      }
    }
  }

  async function submitPairCode() {
    if (!els.pairCodeInput) return;
    const code = els.pairCodeInput.value.replace(/\D/g, '').trim();
    if (code.length !== 6) {
      if (els.pairError) {
        els.pairError.textContent = '请输入 6 位数字配对码';
        els.pairError.hidden = false;
      }
      return;
    }
    if (els.pairSubmitBtn) els.pairSubmitBtn.disabled = true;
    if (els.pairError) els.pairError.hidden = true;
    try {
      const resp = await fetch('/api/v1/auth/pair', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (els.pairError) {
          els.pairError.textContent = (data && data.error) || '配对失败，请重试';
          els.pairError.hidden = false;
        }
        return;
      }
      state.authBlocked = false;
      els.pairCodeInput.value = '';
      if (els.pairModal) els.pairModal.hidden = true;
      showToast('配对成功，已建立安全会话');
      wsRetryMs = 1000;
      connectWS(true);
      fetchState(false);
    } catch (_) {
      if (els.pairError) {
        els.pairError.textContent = '网络异常，请检查 USB 连接';
        els.pairError.hidden = false;
      }
    } finally {
      if (els.pairSubmitBtn) els.pairSubmitBtn.disabled = false;
    }
  }

  if (els.pairSubmitBtn) {
    els.pairSubmitBtn.addEventListener('click', submitPairCode);
  }
  if (els.pairCodeInput) {
    els.pairCodeInput.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        submitPairCode();
      }
    });
  }

  async function checkAuthRequired() {
    try {
      const resp = await fetch('/api/v1/health', { cache: 'no-store' });
      if (!resp.ok) return false;
      const data = await resp.json();
      if (data && data.authRequired && !data.authorized) {
        showPairModal();
        return true;
      }
    } catch (_) {}
    return false;
  }

  let fetchSeq = 0;
  let inFlightFetch = null;
  let initialStateLoaded = false;
  let bootRetryTimer = null;
  let bootRetryMs = 1000;

  function scheduleBootFetch() {
    clearTimeout(bootRetryTimer);
    if (initialStateLoaded || state.authBlocked) return;
    bootRetryTimer = setTimeout(async () => {
      const ok = await fetchState(false);
      if (!ok && !initialStateLoaded && !state.authBlocked) {
        bootRetryMs = Math.min(bootRetryMs * 1.5, 5000);
        scheduleBootFetch();
      }
    }, bootRetryMs);
  }

  async function fetchState(manual) {
    if (!manual && inFlightFetch) {
      return inFlightFetch;
    }
    const reqSeq = ++fetchSeq;
    const p = (async () => {
      try {
        const resp = await fetch('/api/v1/state', { cache: 'no-store' });
        if (resp.status === 401) {
          showPairModal();
          return false;
        }
        if (!resp.ok) throw new Error('HTTP ' + resp.status);
        const data = await resp.json();
        const snapVer = typeof data.itemsVersion === 'number' ? data.itemsVersion : 0;
        const newerEventArrived = state.latestWsVersion > 0 && snapVer < state.latestWsVersion;
        if (!newerEventArrived && (reqSeq === fetchSeq || !initialStateLoaded) && (snapVer >= state.itemsVersion || snapVer === 0)) {
          state.items = Array.isArray(data.items) ? data.items : [];
          if (snapVer > state.itemsVersion) {
            state.itemsVersion = snapVer;
          }
          renderItems();
        }
        if (data.config && data.config.chunkSizeMB) {
          state.chunkSize = data.config.chunkSizeMB * 1024 * 1024;
        }
        if (data.usb && data.usb.osVersion) {
          els.deviceInfo.textContent = data.usb.osVersion;
        }
        initialStateLoaded = true;
        bootRetryMs = 1000;
        clearTimeout(bootRetryTimer);
        if (manual) showToast('已刷新');
        if (newerEventArrived) {
          setTimeout(() => fetchState(false), 50);
        }
        return true;
      } catch (e) {
        if (manual) showToast('刷新失败，请检查 USB 连接');
        return false;
      } finally {
        if (inFlightFetch === p) {
          inFlightFetch = null;
        }
      }
    })();
    if (!manual) {
      inFlightFetch = p;
    }
    return p;
  }

  function setConnStatus(ok, label) {
    els.connPill.className = 'status-pill ' + (ok ? 'ok' : 'warn');
    els.connText.textContent = label;
    if (els.offlineBanner) {
      els.offlineBanner.hidden = ok;
    }
  }

  let wsRetryMs = 1000;
  let wsRetryTimer = null;
  function connectWS(force) {
    clearTimeout(wsRetryTimer);
    if (state.ws) {
      if (!force && (state.ws.readyState === WebSocket.OPEN || state.ws.readyState === WebSocket.CONNECTING)) {
        return;
      }
      const old = state.ws;
      state.ws = null;
      old.onclose = null;
      old.onerror = null;
      try { old.close(); } catch (_) {}
    }
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const ws = new WebSocket(`${proto}//${location.host}/api/v1/ws`);
    state.ws = ws;

    ws.onopen = () => {
      wsRetryMs = 1000;
      setConnStatus(true, 'USB 直连');
      fetchState(false);
      if (swReg) {
        swReg.update().catch(() => {});
      }
    };

    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        if (typeof msg.version === 'number' && msg.version > 0) {
          if (msg.version > state.latestWsVersion) state.latestWsVersion = msg.version;
          if (msg.version > state.itemsVersion) state.itemsVersion = msg.version;
        }
        if (msg.type === 'item_added' && msg.payload) {
          if (!state.items.some((x) => x.id === msg.payload.id)) {
            state.items.unshift(msg.payload);
            renderItems();
          }
        } else if (msg.type === 'item_updated' && msg.payload) {
          const idx = state.items.findIndex((x) => x.id === msg.payload.id);
          if (idx >= 0) {
            state.items[idx] = msg.payload;
            renderItems();
          }
        } else if (msg.type === 'item_deleted' && msg.payload) {
          state.items = state.items.filter((x) => x.id !== msg.payload.itemId);
          renderItems();
        } else if (msg.type === 'items_cleared') {
          state.items = [];
          renderItems();
        } else if (msg.type === 'usb_status' && msg.payload && msg.payload.osVersion) {
          els.deviceInfo.textContent = msg.payload.osVersion;
        } else if (msg.type === 'server_restarted') {
          setConnStatus(false, '服务切换中');
          showToast('电脑端口已切换，正在重新连接...');
        }
      } catch (e) {}
    };

    ws.onclose = async () => {
      state.ws = null;
      if (state.authBlocked) return;
      if (await checkAuthRequired()) return;
      setConnStatus(false, '未连上电脑');
      wsRetryTimer = setTimeout(connectWS, wsRetryMs);
      wsRetryMs = Math.min(wsRetryMs * 1.5, 5000);
    };

    ws.onerror = () => {
      ws.close();
    };
  }

  if (els.reconnectNowBtn) {
    els.reconnectNowBtn.addEventListener('click', () => {
      wsRetryMs = 1000;
      setConnStatus(false, '重连中');
      connectWS(true);
      fetchState(false);
    });
  }

  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') {
      if (!state.ws || state.ws.readyState !== WebSocket.OPEN) {
        connectWS(false);
      } else {
        fetchState(false);
      }
    }
  });

  function updateBasketSummary() {
    const pendingFiles = state.items.filter(
      (it) => it.direction === 'pc_to_phone' && !it.picked && (it.kind === 'file' || it.kind === 'image' || it.kind === 'folder')
    );
    const pendingAll = state.items.filter((it) => it.direction === 'pc_to_phone' && !it.picked);
    els.pendingTabBtn.textContent = pendingAll.length > 0 ? `待取 (${pendingAll.length})` : '待取';

    if (pendingFiles.length >= 2) {
      const totalBytes = pendingFiles.reduce((acc, it) => acc + (it.size || 0), 0);
      els.batchTitle.textContent = `有 ${pendingFiles.length} 项待取文件`;
      els.batchSub.textContent = `总计 ${formatSize(totalBytes)} · 流式打包`;
      els.batchBar.hidden = false;
    } else {
      els.batchBar.hidden = true;
    }
  }

  function renderItems() {
    updateBasketSummary();
    const filtered = state.items.filter((it) => {
      if (state.filter === 'all') return true;
      if (state.filter === 'pending') return it.direction === 'pc_to_phone' && !it.picked;
      return it.direction === state.filter;
    });

    if (filtered.length === 0) {
      els.itemList.innerHTML = `
        <div class="empty-state">
          <img class="empty-icon-img" src="/icon-192.png" alt="" />
          <h2 class="empty-title">插上线，随手传。</h2>
          <div class="empty-sub">在下方选文件、相册，或让电脑拖入文件即可开始</div>
        </div>`;
      return;
    }

    els.itemList.innerHTML = filtered.map((it) => {
      const isPC = it.direction === 'pc_to_phone';
      const dirLabel = isPC ? '<span class="dir-badge pc">电脑发来</span>' : '<span class="dir-badge phone">手机发出</span>';
      const pickedPill = isPC && it.picked ? '<span class="picked-pill">已取</span>' : '';

      let thumbOrIcon = `<div class="item-icon">${ICONS.file}</div>`;
      if (it.kind === 'folder') thumbOrIcon = `<div class="item-icon tone-warm">${ICONS.folder}</div>`;
      else if (it.kind === 'text') thumbOrIcon = `<div class="item-icon">${ICONS.text}</div>`;
      else if (it.kind === 'image') {
        thumbOrIcon = `<img class="item-thumb" src="/api/v1/items/${encodeURIComponent(it.id)}/preview" loading="lazy" data-preview="${encodeURIComponent(it.id)}" alt="图片" />`;
      } else {
        const badge = getFileBadge(it.name);
        if (badge) {
          thumbOrIcon = `<div class="item-icon ext-badge tone-${badge.tone}"><span class="mono">${escapeHtml(badge.label)}</span></div>`;
        }
      }

      let metaExtra = formatSize(it.size);
      if (it.kind === 'folder') metaExtra = `${it.fileCount || 0} 个文件 · ${formatSize(it.size)}`;
      else if (it.kind === 'text') metaExtra = `${Array.from(String(it.text || '')).length} 字符`;

      const bodyHtml = it.kind === 'text' ? `<div class="item-text-box">${escapeHtml(it.text)}</div>` : '';
      const firstURL = it.kind === 'text' ? extractFirstURL(it.text) : '';
      const delBtn = `<button class="btn-del-sm" data-del-id="${encodeURIComponent(it.id)}" type="button">移除</button>`;

      let actionHtml = '';
      if (it.kind === 'text') {
        const linkBtn = firstURL
          ? `<a class="btn-secondary-sm" href="${escapeHtml(firstURL)}" target="_blank" rel="noopener noreferrer">打开链接</a>`
          : '';
        actionHtml = `${delBtn}${linkBtn}<button class="btn-primary-sm" data-copy-id="${encodeURIComponent(it.id)}" type="button">一键复制</button>`;
      } else if (it.kind === 'folder') {
        actionHtml = `${delBtn}<a class="btn-primary-sm" href="/api/v1/items/${encodeURIComponent(it.id)}/download" download="${escapeHtml(it.name)}.zip">打包保存 (.zip)</a>`;
      } else if (it.kind === 'image') {
        actionHtml = `
          ${delBtn}
          <button class="btn-secondary-sm" data-copy-img="${encodeURIComponent(it.id)}" type="button">复制图片</button>
          <a class="btn-primary-sm" href="/api/v1/items/${encodeURIComponent(it.id)}/download" download="${escapeHtml(it.name)}">保存原图</a>
        `;
      } else {
        actionHtml = `${delBtn}<a class="btn-primary-sm" href="/api/v1/items/${encodeURIComponent(it.id)}/download" download="${escapeHtml(it.name)}">保存到本地</a>`;
      }

      return `
        <div class="item-card ${it.picked ? 'picked' : ''}">
          <div class="item-top">
            ${thumbOrIcon}
            <div class="item-info">
              <div class="item-name">${escapeHtml(it.name)}</div>
              <div class="item-meta">
                ${dirLabel}
                ${pickedPill}
                <span class="mono">${metaExtra}</span>
                <span class="mono">${formatTime(it.createdAt)}</span>
              </div>
            </div>
          </div>
          ${bodyHtml}
          <div class="item-actions">${actionHtml}</div>
        </div>
      `;
    }).join('');
  }

  async function markPicked(id) {
    try {
      await fetch(`/api/v1/items/${encodeURIComponent(id)}/picked`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
      });
    } catch (e) {}
  }

  async function fetchImageAsPNGBlob(id) {
    const resp = await fetch(`/api/v1/items/${encodeURIComponent(id)}/preview`, { cache: 'no-store' });
    if (!resp.ok) throw new Error('加载图片失败');
    const rawBlob = await resp.blob();
    if (rawBlob.type === 'image/png') return rawBlob;
    const canvas = document.createElement('canvas');
    if (typeof createImageBitmap === 'function') {
      const bmp = await createImageBitmap(rawBlob);
      try {
        canvas.width = bmp.width;
        canvas.height = bmp.height;
        canvas.getContext('2d').drawImage(bmp, 0, 0);
      } finally {
        if (typeof bmp.close === 'function') bmp.close();
      }
    } else {
      const objUrl = URL.createObjectURL(rawBlob);
      try {
        const img = await new Promise((resolve, reject) => {
          const el = new Image();
          el.onload = () => resolve(el);
          el.onerror = () => reject(new Error('图片解码失败'));
          el.src = objUrl;
        });
        canvas.width = img.naturalWidth || img.width;
        canvas.height = img.naturalHeight || img.height;
        canvas.getContext('2d').drawImage(img, 0, 0);
      } finally {
        URL.revokeObjectURL(objUrl);
      }
    }
    return await new Promise((resolve, reject) => {
      canvas.toBlob((b) => (b ? resolve(b) : reject(new Error('PNG 转换失败'))), 'image/png');
    });
  }

  async function copyImageById(id) {
    if (!navigator.clipboard || !navigator.clipboard.write || typeof ClipboardItem === 'undefined') {
      showToast('当前浏览器不支持直接复制图片，请点「保存原图」或长按大图');
      return;
    }
    try {
      // Pass a Promise into ClipboardItem directly so iOS Safari preserves user-gesture activation.
      try {
        await navigator.clipboard.write([new ClipboardItem({ 'image/png': fetchImageAsPNGBlob(id) })]);
      } catch (_) {
        const pngBlob = await fetchImageAsPNGBlob(id);
        await navigator.clipboard.write([new ClipboardItem({ 'image/png': pngBlob })]);
      }
      const item = state.items.find((x) => x.id === id);
      if (item && item.direction === 'pc_to_phone' && !item.picked) {
        markPicked(item.id);
      }
      showToast('已复制图片到手机剪贴板');
    } catch (e) {
      showToast('浏览器限制图片复制，请点「保存原图」或长按大图复制');
    }
  }

  els.itemList.addEventListener('click', async (ev) => {
    const copyBtn = ev.target.closest('[data-copy-id]');
    if (copyBtn) {
      const id = decodeURIComponent(copyBtn.dataset.copyId);
      const item = state.items.find((x) => x.id === id);
      if (item && item.text) {
        const copied = await copyText(item.text);
        if (copied && item.direction === 'pc_to_phone' && !item.picked) {
          markPicked(item.id);
        }
      }
      return;
    }
    const copyImgBtn = ev.target.closest('[data-copy-img]');
    if (copyImgBtn) {
      const id = decodeURIComponent(copyImgBtn.dataset.copyImg);
      await copyImageById(id);
      return;
    }
    const delBtn = ev.target.closest('[data-del-id]');
    if (delBtn) {
      const id = decodeURIComponent(delBtn.dataset.delId);
      try {
        const resp = await fetch(`/api/v1/items/${encodeURIComponent(id)}`, { method: 'DELETE' });
        if (!resp.ok && resp.status !== 404) {
          throw new Error('HTTP ' + resp.status);
        }
        state.items = state.items.filter((x) => x.id !== id);
        renderItems();
      } catch (e) {
        showToast('移除失败，请检查 USB 连接');
      }
      return;
    }
    const img = ev.target.closest('[data-preview]');
    if (img) {
      const id = decodeURIComponent(img.dataset.preview);
      const item = state.items.find((x) => x.id === id);
      els.lightbox.dataset.itemId = id;
      els.lightboxImg.src = `/api/v1/items/${encodeURIComponent(id)}/preview`;
      els.lightboxDownload.href = `/api/v1/items/${encodeURIComponent(id)}/download`;
      els.lightboxDownload.download = (item && item.name) || 'image';
      els.lightbox.hidden = false;
    }
  });

  function closeLightbox() {
    els.lightbox.hidden = true;
    els.lightboxImg.src = '';
  }

  els.lightboxCopy.addEventListener('click', async () => {
    const id = els.lightbox.dataset.itemId;
    if (id) await copyImageById(id);
  });

  els.lightboxClose.addEventListener('click', closeLightbox);
  els.lightbox.addEventListener('click', (ev) => {
    if (ev.target === els.lightbox) closeLightbox();
  });
  document.addEventListener('keydown', (ev) => {
    if (ev.key === 'Escape' && !els.lightbox.hidden) closeLightbox();
  });

  async function copyText(text) {
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
        showToast('已复制到手机剪贴板');
        return true;
      }
    } catch (e) {}
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed';
    ta.style.top = '0';
    ta.style.left = '0';
    ta.style.opacity = '0';
    ta.style.fontSize = '16px';
    document.body.appendChild(ta);
    let ok = false;
    try {
      if (isIOS) {
        ta.contentEditable = 'true';
        ta.readOnly = true;
        const range = document.createRange();
        range.selectNodeContents(ta);
        const sel = window.getSelection();
        sel.removeAllRanges();
        sel.addRange(range);
        ta.setSelectionRange(0, text.length);
      } else {
        ta.setAttribute('readonly', '');
        ta.focus();
        ta.select();
        ta.setSelectionRange(0, text.length);
      }
      ok = document.execCommand('copy');
    } catch (_) {
      ok = false;
    } finally {
      document.body.removeChild(ta);
    }
    showToast(ok ? '已复制到手机剪贴板' : '浏览器限制自动复制，请长按文字手动复制');
    return ok;
  }

  async function sendTextToPC(text) {
    const resp = await fetch('/api/v1/text', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ text }),
    });
    if (!resp.ok) throw new Error('发送失败');
    try {
      const created = await resp.json();
      if (created && created.id && !state.items.some((x) => x.id === created.id)) {
        state.items.unshift(created);
        renderItems();
      }
    } catch (_) {}
  }

  els.quickPasteBtn.addEventListener('click', async () => {
    try {
      if (navigator.clipboard && navigator.clipboard.readText) {
        const txt = await navigator.clipboard.readText();
        if (txt && txt.trim()) {
          await sendTextToPC(txt);
          showToast('已从剪贴板秒发电脑');
          return;
        }
      }
    } catch (e) {}
    els.textInput.focus();
    showToast('请在下方长按粘贴后点发送');
  });

  els.filterTabs.addEventListener('click', (ev) => {
    const btn = ev.target.closest('.tab');
    if (!btn) return;
    els.filterTabs.querySelectorAll('.tab').forEach((b) => b.classList.remove('active'));
    btn.classList.add('active');
    state.filter = btn.dataset.filter;
    renderItems();
  });

  els.refreshBtn.addEventListener('click', () => fetchState(true));

  els.textInput.addEventListener('input', () => {
    els.textInput.style.height = 'auto';
    els.textInput.style.height = Math.min(els.textInput.scrollHeight, 96) + 'px';
  });

  els.sendTextBtn.addEventListener('click', async () => {
    const text = els.textInput.value;
    if (!text.trim()) {
      showToast('请先输入文字');
      return;
    }
    els.sendTextBtn.disabled = true;
    els.textInput.value = '';
    els.textInput.style.height = 'auto';
    try {
      await sendTextToPC(text);
      showToast('已发给电脑');
    } catch (e) {
      if (!els.textInput.value) {
        els.textInput.value = text;
        els.textInput.style.height = 'auto';
        els.textInput.style.height = Math.min(els.textInput.scrollHeight, 96) + 'px';
      }
      showToast('发送失败，请检查 USB 连接');
    } finally {
      els.sendTextBtn.disabled = false;
      tryActivatePendingSW();
    }
  });

  // Compact pure-JS SHA-256 (works on non-HTTPS HTTP USB-Net origins where window.crypto.subtle is unavailable).
  const SHA256_K = new Uint32Array([
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
  ]);
  function sha256Hex(bytes) {
    const len = bytes.length;
    const bitLen = len * 8;
    const padLen = Math.ceil((len + 9) / 64) * 64;
    const buf = new Uint8Array(padLen);
    buf.set(bytes);
    buf[len] = 0x80;
    const dv = new DataView(buf.buffer);
    dv.setUint32(padLen - 8, Math.floor(bitLen / 0x100000000), false);
    dv.setUint32(padLen - 4, bitLen >>> 0, false);

    let h0 = 0x6a09e667, h1 = 0xbb67ae85, h2 = 0x3c6ef372, h3 = 0xa54ff53a;
    let h4 = 0x510e527f, h5 = 0x9b05688c, h6 = 0x1f83d9ab, h7 = 0x5be0cd19;
    const w = new Uint32Array(64);
    for (let off = 0; off < padLen; off += 64) {
      for (let i = 0; i < 16; i++) w[i] = dv.getUint32(off + i * 4, false);
      for (let i = 16; i < 64; i++) {
        const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3);
        const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10);
        w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
      }
      let a = h0, b = h1, c = h2, d = h3, e = h4, f = h5, g = h6, h = h7;
      for (let i = 0; i < 64; i++) {
        const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
        const ch = (e & f) ^ ((~e) & g);
        const temp1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
        const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
        const maj = (a & b) ^ (a & c) ^ (b & c);
        const temp2 = (S0 + maj) >>> 0;
        h = g; g = f; f = e; e = (d + temp1) >>> 0;
        d = c; c = b; b = a; a = (temp1 + temp2) >>> 0;
      }
      h0 = (h0 + a) >>> 0; h1 = (h1 + b) >>> 0; h2 = (h2 + c) >>> 0; h3 = (h3 + d) >>> 0;
      h4 = (h4 + e) >>> 0; h5 = (h5 + f) >>> 0; h6 = (h6 + g) >>> 0; h7 = (h7 + h) >>> 0;
    }
    return [h0, h1, h2, h3, h4, h5, h6, h7].map((v) => v.toString(16).padStart(8, '0')).join('');
  }

  function readBlobBytes(blob) {
    if (typeof blob.arrayBuffer === 'function') {
      return blob.arrayBuffer().then((ab) => new Uint8Array(ab));
    }
    return new Promise((resolve, reject) => {
      const fr = new FileReader();
      fr.onload = () => resolve(new Uint8Array(fr.result));
      fr.onerror = () => reject(fr.error || new Error('read failed'));
      fr.readAsArrayBuffer(blob);
    });
  }

  async function computeFileFingerprint(file) {
    try {
      const sliceSize = 64 * 1024;
      const parts = [];
      const pushSlice = async (start, end) => {
        if (end > start) {
          parts.push(await readBlobBytes(file.slice(start, end)));
        }
      };
      if (file.size <= sliceSize * 3) {
        await pushSlice(0, file.size);
      } else {
        await pushSlice(0, sliceSize);
        const midStart = Math.max(sliceSize, Math.floor(file.size / 2) - Math.floor(sliceSize / 2));
        await pushSlice(midStart, midStart + sliceSize);
        await pushSlice(file.size - sliceSize, file.size);
      }
      const header = new TextEncoder().encode(`${file.size}|${file.lastModified || 0}|${file.type || ''}|`);
      const totalLen = header.length + parts.reduce((acc, p) => acc + p.length, 0);
      const joined = new Uint8Array(totalLen);
      joined.set(header, 0);
      let pos = header.length;
      for (const p of parts) {
        joined.set(p, pos);
        pos += p.length;
      }
      return sha256Hex(joined).slice(0, 24);
    } catch (_) {
      return '';
    }
  }

  function renderUploads() {
    const prevScroll = els.uploadList.scrollTop;
    const rank = { uploading: 0, error: 1, queued: 2, completed: 3 };
    const tasks = Array.from(state.uploads.values()).sort((a, b) => (rank[a.status] ?? 9) - (rank[b.status] ?? 9));
    els.uploadList.innerHTML = tasks.map((t) => {
      const pct = t.totalBytes > 0 ? Math.min(100, Math.round((t.receivedBytes / t.totalBytes) * 100)) : (t.status === 'completed' ? 100 : 0);
      const speed = t.speedBps > 0 ? `${(t.speedBps / 1048576).toFixed(2)} MB/s` : '--';
      const eta = t.status === 'uploading' ? formatETA(t.totalBytes - t.receivedBytes, t.speedBps) : '';
      let ctrl = '';
      let metaText = `${formatSize(t.receivedBytes)} / ${formatSize(t.totalBytes)} · ${speed}${eta}`;
      if (t.status === 'queued') {
        metaText = `${formatSize(t.totalBytes)} · 排队等待传输...`;
        ctrl = `<button class="btn-mini" data-cancel="${t.key}" type="button">取消</button>`;
      } else if (t.status === 'uploading') {
        ctrl = `<button class="btn-mini" data-cancel="${t.key}" type="button">取消</button>`;
      } else if (t.status === 'error') {
        ctrl = `<button class="btn-mini retry" data-retry="${t.key}" type="button">断点续传</button>`;
      } else if (t.status === 'completed') {
        ctrl = '<span style="color:#2F6F5E;font-weight:500">已完成</span>';
      }
      return `
        <div class="upload-item">
          <div class="upload-row">
            <span class="upload-name">${escapeHtml(t.file.name)}</span>
            <span class="mono">${t.status === 'queued' ? '排队中' : pct + '%'}</span>
          </div>
          <div class="progress-track"><div class="progress-fill" style="width:${pct}%"></div></div>
          <div class="upload-meta">
            <span class="mono">${metaText}</span>
            ${ctrl}
          </div>
        </div>
      `;
    }).join('');
    els.uploadList.scrollTop = prevScroll;
  }

  function pumpUploadQueue() {
    while (state.activeUploadCount < state.maxConcurrentFiles && state.uploadQueue.length > 0) {
      const next = state.uploadQueue.shift();
      if (!next || next.aborted || next.status !== 'queued') continue;
      state.activeUploadCount++;
      startChunkedUpload(next).finally(() => {
        state.activeUploadCount = Math.max(0, state.activeUploadCount - 1);
        pumpUploadQueue();
        tryActivatePendingSW();
      });
    }
  }

  els.uploadList.addEventListener('click', (ev) => {
    const cancelBtn = ev.target.closest('[data-cancel]');
    if (cancelBtn) {
      const task = state.uploads.get(cancelBtn.dataset.cancel);
      if (task) {
        task.aborted = true;
        if (task.controller) task.controller.abort();
        state.uploadQueue = state.uploadQueue.filter((q) => q.key !== task.key);
        if (task.uploadId) {
          fetch(`/api/v1/uploads/${encodeURIComponent(task.uploadId)}`, { method: 'DELETE' }).catch(() => {});
        }
        state.uploads.delete(task.key);
        renderUploads();
        tryActivatePendingSW();
      }
      return;
    }
    const retryBtn = ev.target.closest('[data-retry]');
    if (retryBtn) {
      const task = state.uploads.get(retryBtn.dataset.retry);
      if (task && task.status === 'error') {
        task.status = 'queued';
        task.aborted = false;
        state.uploadQueue.push(task);
        renderUploads();
        pumpUploadQueue();
      }
    }
  });

  let uploadKeySeq = 0;
  function handleSelectedFiles(fileList) {
    let skippedDup = 0;
    for (const file of fileList) {
      const dup = Array.from(state.uploads.values()).some((t) =>
        (t.status === 'queued' || t.status === 'uploading' || t.status === 'error') &&
        t.file.name === file.name &&
        t.file.size === file.size &&
        (t.file.lastModified || 0) === (file.lastModified || 0)
      );
      if (dup) {
        skippedDup++;
        continue;
      }
      const key = `u_${++uploadKeySeq}_${Date.now()}`;
      const task = {
        key,
        attemptId: `att_${uploadKeySeq}_${Math.random().toString(36).slice(2, 10)}_${Date.now()}`,
        fingerprint: '',
        file,
        uploadId: '',
        totalBytes: file.size,
        receivedBytes: 0,
        speedBps: 0,
        status: 'queued',
        aborted: false,
        controller: new AbortController(),
      };
      state.uploads.set(key, task);
      state.uploadQueue.push(task);
    }
    if (skippedDup > 0) {
      showToast('已在传输队列中的文件未重复添加');
    }
    renderUploads();
    pumpUploadQueue();
  }

  els.fileInput.addEventListener('change', (ev) => {
    if (ev.target.files.length) {
      handleSelectedFiles(ev.target.files);
      ev.target.value = '';
    }
  });

  els.mediaInput.addEventListener('change', (ev) => {
    if (ev.target.files.length) {
      handleSelectedFiles(ev.target.files);
      ev.target.value = '';
    }
  });

  async function startChunkedUpload(task) {
    task.status = 'uploading';
    task.aborted = false;
    const runController = new AbortController();
    task.controller = runController;
    renderUploads();

    try {
      if (!task.fingerprint) {
        task.fingerprint = await computeFileFingerprint(task.file);
      }
      if (task.aborted || runController.signal.aborted) return;

      const initResp = await fetch('/api/v1/uploads/init', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        signal: runController.signal,
        body: JSON.stringify({
          clientId,
          attemptId: task.attemptId,
          fingerprint: task.fingerprint,
          filename: task.file.name,
          size: task.file.size,
          lastModified: task.file.lastModified || 0,
          chunkSize: state.chunkSize,
          mimeType: task.file.type || '',
        }),
      });
      if (!initResp.ok) throw new Error('初始化上传失败');
      const initData = await initResp.json();
      task.uploadId = initData.uploadId;

      if (initData.completedItem && initData.completedItem.id) {
        if (!state.items.some((x) => x.id === initData.completedItem.id)) {
          state.items.unshift(initData.completedItem);
          renderItems();
        }
        task.status = 'completed';
        task.receivedBytes = task.totalBytes;
        renderUploads();
        setTimeout(() => {
          state.uploads.delete(task.key);
          renderUploads();
        }, 2500);
        showToast(`已传完：${task.file.name}`);
        return;
      }

      const doneSet = new Set(initData.uploadedChunks || []);
      const totalChunks = initData.totalChunks ?? initData.TotalChunks ?? 0;
      const chunkSize = initData.chunkSize || state.chunkSize;

      let alreadyBytes = 0;
      for (const idx of doneSet) {
        const start = idx * chunkSize;
        const end = Math.min(start + chunkSize, task.file.size);
        alreadyBytes += Math.max(0, end - start);
      }
      task.receivedBytes = alreadyBytes;
      renderUploads();

      const pending = [];
      for (let i = 0; i < totalChunks; i++) {
        if (!doneSet.has(i)) pending.push(i);
      }

      let cursor = 0;
      let tLast = performance.now();
      let bytesSince = 0;

      async function worker() {
        while (cursor < pending.length && !task.aborted && !runController.signal.aborted) {
          const idx = pending[cursor++];
          const start = idx * chunkSize;
          const end = Math.min(start + chunkSize, task.file.size);
          const blob = task.file.slice(start, end);

          let attempt = 0;
          while (true) {
            if (task.aborted || runController.signal.aborted) return;
            try {
              const resp = await fetch(`/api/v1/uploads/${encodeURIComponent(task.uploadId)}/chunks/${idx}`, {
                method: 'PUT',
                body: blob,
                signal: runController.signal,
              });
              if (!resp.ok) throw new Error('HTTP ' + resp.status);
              task.receivedBytes += blob.size;
              bytesSince += blob.size;
              const now = performance.now();
              if (now - tLast >= 250) {
                task.speedBps = bytesSince / ((now - tLast) / 1000);
                tLast = now;
                bytesSince = 0;
              }
              renderUploads();
              break;
            } catch (err) {
              if (task.aborted || runController.signal.aborted) throw err;
              attempt++;
              if (attempt >= 3) {
                runController.abort();
                throw err;
              }
              await new Promise((r) => setTimeout(r, attempt * 500));
            }
          }
        }
      }

      const concurrency = Math.min(3, Math.max(1, pending.length));
      const settled = await Promise.allSettled(Array.from({ length: concurrency }, () => worker()));
      if (task.aborted) return;
      const firstFail = settled.find((r) => r.status === 'rejected');
      if (firstFail) {
        throw firstFail.reason;
      }

      const compResp = await fetch(`/api/v1/uploads/${encodeURIComponent(task.uploadId)}/complete`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        signal: runController.signal,
      });
      if (!compResp.ok) throw new Error('合并校验失败');
      try {
        const created = await compResp.json();
        if (created && created.id && !state.items.some((x) => x.id === created.id)) {
          state.items.unshift(created);
          renderItems();
        }
      } catch (_) {}

      task.status = 'completed';
      task.receivedBytes = task.totalBytes;
      renderUploads();
      setTimeout(() => {
        state.uploads.delete(task.key);
        renderUploads();
      }, 2500);
      showToast(`已传完：${task.file.name}`);
    } catch (err) {
      if (task.aborted) return;
      task.status = 'error';
      renderUploads();
      showToast('传输中断，可点击“断点续传”继续');
    }
  }

  checkAuthRequired().then((blocked) => {
    if (!blocked) {
      fetchState(false).then((ok) => {
        if (!ok) scheduleBootFetch();
      });
      connectWS();
    }
  });
})();
