(() => {
  const clientIdKey = 'kuaichuan_client_id';
  let clientId = localStorage.getItem(clientIdKey);
  if (!clientId) {
    clientId = 'm_' + Math.random().toString(36).slice(2, 12);
    localStorage.setItem(clientIdKey, clientId);
  }

  const state = {
    items: [],
    filter: 'all',
    chunkSize: 4 * 1024 * 1024,
    uploads: new Map(),
    uploadQueue: [],
    activeUploadCount: 0,
    maxConcurrentFiles: 2,
    ws: null,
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
  if (!isStandalone && !localStorage.getItem('kuaichuan_hide_tip')) {
    els.pwaTip.hidden = false;
  }
  els.dismissTipBtn.addEventListener('click', () => {
    els.pwaTip.hidden = true;
    localStorage.setItem('kuaichuan_hide_tip', '1');
  });

  let swReg = null;
  if ('serviceWorker' in navigator && window.isSecureContext) {
    const hadController = !!navigator.serviceWorker.controller;
    let reloadedForSW = false;
    navigator.serviceWorker.addEventListener('controllerchange', () => {
      if (hadController && !reloadedForSW) {
        reloadedForSW = true;
        window.location.reload();
      }
    });
    navigator.serviceWorker.register('/sw.js').then((reg) => {
      swReg = reg;
      reg.update().catch(() => {});
    }).catch(() => {});
  }

  async function fetchState(manual) {
    try {
      const resp = await fetch('/api/v1/state', { cache: 'no-store' });
      if (!resp.ok) throw new Error('HTTP ' + resp.status);
      const data = await resp.json();
      state.items = Array.isArray(data.items) ? data.items : [];
      if (data.config && data.config.chunkSizeMB) {
        state.chunkSize = data.config.chunkSizeMB * 1024 * 1024;
      }
      if (data.usb && data.usb.osVersion) {
        els.deviceInfo.textContent = data.usb.osVersion;
      }
      renderItems();
      if (manual) showToast('已刷新');
    } catch (e) {
      if (manual) showToast('刷新失败，请检查 USB 连接');
    }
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
        }
      } catch (e) {}
    };

    ws.onclose = () => {
      state.ws = null;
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
      await fetch(`/api/v1/items/${encodeURIComponent(id)}/picked`, { method: 'POST' });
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
        await copyText(item.text);
        if (item.direction === 'pc_to_phone' && !item.picked) {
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
        await fetch(`/api/v1/items/${encodeURIComponent(id)}`, { method: 'DELETE' });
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
        return;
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
    try {
      await sendTextToPC(text);
      els.textInput.value = '';
      els.textInput.style.height = 'auto';
      showToast('已发给电脑');
    } catch (e) {
      showToast('发送失败，请检查 USB 连接');
    } finally {
      els.sendTextBtn.disabled = false;
    }
  });

  function renderUploads() {
    const tasks = Array.from(state.uploads.values());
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
  }

  function pumpUploadQueue() {
    while (state.activeUploadCount < state.maxConcurrentFiles && state.uploadQueue.length > 0) {
      const next = state.uploadQueue.shift();
      if (!next || next.aborted || next.status !== 'queued') continue;
      state.activeUploadCount++;
      startChunkedUpload(next).finally(() => {
        state.activeUploadCount = Math.max(0, state.activeUploadCount - 1);
        pumpUploadQueue();
      });
    }
  }

  els.uploadList.addEventListener('click', (ev) => {
    const cancelBtn = ev.target.closest('[data-cancel]');
    if (cancelBtn) {
      const task = state.uploads.get(cancelBtn.dataset.cancel);
      if (task) {
        task.aborted = true;
        task.controller.abort();
        state.uploadQueue = state.uploadQueue.filter((q) => q.key !== task.key);
        if (task.uploadId) {
          fetch(`/api/v1/uploads/${encodeURIComponent(task.uploadId)}`, { method: 'DELETE' }).catch(() => {});
        }
        state.uploads.delete(task.key);
        renderUploads();
      }
      return;
    }
    const retryBtn = ev.target.closest('[data-retry]');
    if (retryBtn) {
      const task = state.uploads.get(retryBtn.dataset.retry);
      if (task) {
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
    for (const file of fileList) {
      const key = `u_${++uploadKeySeq}_${Date.now()}`;
      const task = {
        key,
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
    task.controller = new AbortController();
    renderUploads();

    try {
      const initResp = await fetch('/api/v1/uploads/init', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        signal: task.controller.signal,
        body: JSON.stringify({
          clientId,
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
        while (cursor < pending.length && !task.aborted) {
          const idx = pending[cursor++];
          const start = idx * chunkSize;
          const end = Math.min(start + chunkSize, task.file.size);
          const blob = task.file.slice(start, end);

          let attempt = 0;
          while (true) {
            try {
              const resp = await fetch(`/api/v1/uploads/${encodeURIComponent(task.uploadId)}/chunks/${idx}`, {
                method: 'PUT',
                body: blob,
                signal: task.controller.signal,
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
              if (task.aborted) throw err;
              attempt++;
              if (attempt >= 3) throw err;
              await new Promise((r) => setTimeout(r, attempt * 500));
            }
          }
        }
      }

      const concurrency = Math.min(3, Math.max(1, pending.length));
      await Promise.all(Array.from({ length: concurrency }, () => worker()));

      if (task.aborted) return;

      const compResp = await fetch(`/api/v1/uploads/${encodeURIComponent(task.uploadId)}/complete`, {
        method: 'POST',
        signal: task.controller.signal,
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

  connectWS();
})();
