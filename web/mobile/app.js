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
    uploads: new Map(), // localKey -> upload task UI state
    ws: null,
  };

  const els = {
    connPill: document.getElementById('connPill'),
    connText: document.getElementById('connText'),
    deviceInfo: document.getElementById('deviceInfo'),
    pwaTip: document.getElementById('pwaTip'),
    dismissTipBtn: document.getElementById('dismissTipBtn'),
    fileInput: document.getElementById('fileInput'),
    mediaInput: document.getElementById('mediaInput'),
    uploadList: document.getElementById('uploadList'),
    textInput: document.getElementById('textInput'),
    sendTextBtn: document.getElementById('sendTextBtn'),
    refreshBtn: document.getElementById('refreshBtn'),
    filterTabs: document.getElementById('filterTabs'),
    itemList: document.getElementById('itemList'),
    lightbox: document.getElementById('lightbox'),
    lightboxImg: document.getElementById('lightboxImg'),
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
    const d = new Date(iso);
    return d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  }

  function escapeHtml(str) {
    return String(str || '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  // Show PWA tip only when running inside mobile browser tab (not standalone)
  const isStandalone = window.matchMedia('(display-mode: standalone)').matches || window.navigator.standalone;
  if (!isStandalone && !localStorage.getItem('kuaichuan_hide_tip')) {
    els.pwaTip.hidden = false;
  }
  els.dismissTipBtn.addEventListener('click', () => {
    els.pwaTip.hidden = true;
    localStorage.setItem('kuaichuan_hide_tip', '1');
  });

  if ('serviceWorker' in navigator) {
    navigator.serviceWorker.register('/sw.js').catch(() => {});
  }

  async function fetchState() {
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
    } catch (e) {
      showToast('刷新失败，请检查 USB 线连接');
    }
  }

  function setConnStatus(ok, label) {
    els.connPill.className = 'status-pill ' + (ok ? 'ok' : 'warn');
    els.connText.textContent = label;
  }

  let wsRetryMs = 1000;
  function connectWS() {
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const ws = new WebSocket(`${proto}//${location.host}/api/v1/ws`);
    state.ws = ws;

    ws.onopen = () => {
      wsRetryMs = 1000;
      setConnStatus(true, 'USB 有线直连');
      fetchState();
    };

    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        if (msg.type === 'item_added' && msg.payload) {
          const exists = state.items.some((x) => x.id === msg.payload.id);
          if (!exists) {
            state.items.unshift(msg.payload);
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
      setConnStatus(false, '重连中...');
      setTimeout(connectWS, wsRetryMs);
      wsRetryMs = Math.min(wsRetryMs * 1.5, 5000);
    };

    ws.onerror = () => {
      ws.close();
    };
  }

  function renderItems() {
    const filtered = state.items.filter((it) => state.filter === 'all' || it.direction === state.filter);
    if (filtered.length === 0) {
      els.itemList.innerHTML = '<div class="empty-state">暂无匹配记录</div>';
      return;
    }

    els.itemList.innerHTML = filtered.map((it) => {
      const isPC = it.direction === 'pc_to_phone';
      const dirLabel = isPC ? '<span class="dir-badge pc">电脑发来</span>' : '<span class="dir-badge phone">手机发出</span>';

      let thumbOrIcon = '<div class="item-icon">📄</div>';
      if (it.kind === 'folder') {
        thumbOrIcon = '<div class="item-icon">📁</div>';
      } else if (it.kind === 'text') {
        thumbOrIcon = '<div class="item-icon">📝</div>';
      } else if (it.kind === 'image') {
        thumbOrIcon = `<img class="item-thumb" src="/api/v1/items/${encodeURIComponent(it.id)}/preview" loading="lazy" data-preview="${encodeURIComponent(it.id)}" alt="图片" />`;
      }

      let metaExtra = formatSize(it.size);
      if (it.kind === 'folder') {
        metaExtra = `${it.fileCount || 0} 个文件 · ${formatSize(it.size)}`;
      } else if (it.kind === 'text') {
        metaExtra = `${it.size} 字符`;
      }

      let bodyHtml = '';
      if (it.kind === 'text') {
        bodyHtml = `<div class="item-text-box">${escapeHtml(it.text)}</div>`;
      }

      let actionHtml = '';
      if (it.kind === 'text') {
        actionHtml = `<button class="btn-primary-sm" data-copy-id="${encodeURIComponent(it.id)}">复制文字</button>`;
      } else if (it.kind === 'folder') {
        actionHtml = `<a class="btn-primary-sm" href="/api/v1/items/${encodeURIComponent(it.id)}/download" download="${escapeHtml(it.name)}.zip">打包下载 (.zip)</a>`;
      } else {
        actionHtml = `<a class="btn-primary-sm" href="/api/v1/items/${encodeURIComponent(it.id)}/download" download="${escapeHtml(it.name)}">${it.kind === 'image' ? '保存原图' : '下载文件'}</a>`;
      }

      return `
        <div class="item-card">
          <div class="item-top">
            <div class="item-title-wrap">
              ${thumbOrIcon}
              <div class="item-info">
                <div class="item-name">${escapeHtml(it.name)}</div>
                <div class="item-meta">
                  ${dirLabel}
                  <span>${metaExtra}</span>
                  <span>${formatTime(it.createdAt)}</span>
                </div>
              </div>
            </div>
          </div>
          ${bodyHtml}
          <div class="item-actions">${actionHtml}</div>
        </div>
      `;
    }).join('');
  }

  els.itemList.addEventListener('click', async (ev) => {
    const copyBtn = ev.target.closest('[data-copy-id]');
    if (copyBtn) {
      const id = decodeURIComponent(copyBtn.dataset.copyId);
      const item = state.items.find((x) => x.id === id);
      if (item && item.text) {
        await copyText(item.text);
      }
      return;
    }
    const img = ev.target.closest('[data-preview]');
    if (img) {
      const id = img.dataset.preview;
      els.lightboxImg.src = `/api/v1/items/${id}/preview`;
      els.lightboxDownload.href = `/api/v1/items/${id}/download`;
      els.lightbox.hidden = false;
    }
  });

  els.lightboxClose.addEventListener('click', () => {
    els.lightbox.hidden = true;
    els.lightboxImg.src = '';
  });

  async function copyText(text) {
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
        showToast('已复制到剪贴板');
        return;
      }
    } catch (e) {}
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    document.execCommand('copy');
    document.body.removeChild(ta);
    showToast('已复制到剪贴板');
  }

  els.filterTabs.addEventListener('click', (ev) => {
    const btn = ev.target.closest('.tab');
    if (!btn) return;
    els.filterTabs.querySelectorAll('.tab').forEach((b) => b.classList.remove('active'));
    btn.classList.add('active');
    state.filter = btn.dataset.filter;
    renderItems();
  });

  els.refreshBtn.addEventListener('click', fetchState);

  els.sendTextBtn.addEventListener('click', async () => {
    const text = els.textInput.value;
    if (!text.trim()) {
      showToast('请先输入文字');
      return;
    }
    els.sendTextBtn.disabled = true;
    try {
      const resp = await fetch('/api/v1/text', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ text }),
      });
      if (!resp.ok) throw new Error('发送失败');
      els.textInput.value = '';
      showToast('已发给电脑');
    } catch (e) {
      showToast('发送失败，请检查连接');
    } finally {
      els.sendTextBtn.disabled = false;
    }
  });

  function renderUploads() {
    const tasks = Array.from(state.uploads.values());
    els.uploadList.innerHTML = tasks.map((t) => {
      const pct = t.totalBytes > 0 ? Math.min(100, Math.round((t.receivedBytes / t.totalBytes) * 100)) : (t.status === 'completed' ? 100 : 0);
      const speed = t.speedBps > 0 ? `${(t.speedBps / 1048576).toFixed(2)} MB/s` : '--';
      let ctrl = '';
      if (t.status === 'uploading') {
        ctrl = `<button class="btn-mini" data-cancel="${t.key}">取消</button>`;
      } else if (t.status === 'error') {
        ctrl = `<button class="btn-mini retry" data-retry="${t.key}">断点续传</button>`;
      } else if (t.status === 'completed') {
        ctrl = '<span style="color:#0f766e">已完成</span>';
      }
      return `
        <div class="upload-item">
          <div class="upload-row">
            <span class="upload-name">${escapeHtml(t.file.name)}</span>
            <span>${pct}%</span>
          </div>
          <div class="progress-track"><div class="progress-fill" style="width:${pct}%"></div></div>
          <div class="upload-meta">
            <span>${formatSize(t.receivedBytes)} / ${formatSize(t.totalBytes)} · ${speed}</span>
            ${ctrl}
          </div>
        </div>
      `;
    }).join('');
  }

  els.uploadList.addEventListener('click', (ev) => {
    const cancelBtn = ev.target.closest('[data-cancel]');
    if (cancelBtn) {
      const task = state.uploads.get(cancelBtn.dataset.cancel);
      if (task) {
        task.aborted = true;
        task.controller.abort();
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
        startChunkedUpload(task);
      }
    }
  });

  function handleSelectedFiles(fileList) {
    for (const file of fileList) {
      const key = `${file.name}_${file.size}_${file.lastModified}_${Date.now()}_${Math.random()}`;
      const task = {
        key,
        file,
        uploadId: '',
        totalBytes: file.size,
        receivedBytes: 0,
        speedBps: 0,
        status: 'uploading',
        aborted: false,
        controller: new AbortController(),
      };
      state.uploads.set(key, task);
      renderUploads();
      startChunkedUpload(task);
    }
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
      const totalChunks = initData.TotalChunks || initData.totalChunks;
      const chunkSize = initData.chunkSize || state.chunkSize;

      // Calculate already uploaded bytes for resumed progress bar.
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
