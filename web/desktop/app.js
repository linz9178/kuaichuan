(() => {
  const api = () => window.go && window.go.desktop && window.go.desktop.App;

  const state = {
    usb: null,
    items: [],
    uploads: new Map(),
    config: null,
    filter: 'all',
  };

  const els = {
    usbPill: document.getElementById('usbPill'),
    usbStateText: document.getElementById('usbStateText'),
    usbSub: document.getElementById('usbSub'),
    phoneUrlText: document.getElementById('phoneUrlText'),
    guideUrl: document.getElementById('guideUrl'),
    copyUrlBtn: document.getElementById('copyUrlBtn'),
    guideBtn: document.getElementById('guideBtn'),
    reconnectBtn: document.getElementById('reconnectBtn'),
    openDirBtn: document.getElementById('openDirBtn'),
    settingsBtn: document.getElementById('settingsBtn'),
    serverErrorBanner: document.getElementById('serverErrorBanner'),
    pickFilesBtn: document.getElementById('pickFilesBtn'),
    pickFolderBtn: document.getElementById('pickFolderBtn'),
    textBox: document.getElementById('textBox'),
    sendTextBtn: document.getElementById('sendTextBtn'),
    recvDirPreview: document.getElementById('recvDirPreview'),
    uploadsCard: document.getElementById('uploadsCard'),
    uploadCount: document.getElementById('uploadCount'),
    uploadList: document.getElementById('uploadList'),
    filterTabs: document.getElementById('filterTabs'),
    clearBtn: document.getElementById('clearBtn'),
    itemList: document.getElementById('itemList'),
    guideModal: document.getElementById('guideModal'),
    settingsModal: document.getElementById('settingsModal'),
    previewModal: document.getElementById('previewModal'),
    previewImg: document.getElementById('previewImg'),
    cfgRecvDir: document.getElementById('cfgRecvDir'),
    chooseRecvBtn: document.getElementById('chooseRecvBtn'),
    cfgPort: document.getElementById('cfgPort'),
    cfgHdcPath: document.getElementById('cfgHdcPath'),
    saveSettingsBtn: document.getElementById('saveSettingsBtn'),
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

  function escapeHtml(str) {
    return String(str || '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  function renderUSB(usb) {
    if (!usb) return;
    state.usb = usb;
    const labels = {
      connected: '已连接',
      unauthorized: '等待授权',
      connecting: '连接中',
      disconnected: '未检测到手机',
      no_hdc: '缺少 hdc',
      error: '异常',
    };
    els.usbPill.className = 'usb-pill ' + (usb.state || 'disconnected');
    els.usbStateText.textContent = labels[usb.state] || usb.state;

    const details = [];
    if (usb.osVersion) details.push(usb.osVersion);
    else if (usb.deviceId) details.push(usb.deviceId);
    if (usb.message) details.push(usb.message);
    els.usbSub.textContent = details.join(' · ') || '等待 USB 连接';

    if (usb.phoneUrl) {
      els.phoneUrlText.textContent = usb.phoneUrl;
      els.guideUrl.textContent = usb.phoneUrl;
    }
  }

  function renderUploads() {
    const active = Array.from(state.uploads.values()).filter((u) => u.status === 'uploading');
    if (active.length === 0) {
      els.uploadsCard.hidden = true;
      els.uploadList.innerHTML = '';
      return;
    }
    els.uploadsCard.hidden = false;
    els.uploadCount.textContent = `${active.length} 个任务`;
    els.uploadList.innerHTML = active.map((u) => {
      const pct = u.totalBytes > 0 ? Math.min(100, Math.round((u.receivedBytes / u.totalBytes) * 100)) : 0;
      const speed = u.speedBps > 0 ? `${(u.speedBps / 1048576).toFixed(2)} MB/s` : '--';
      return `
        <div class="upload-row-item">
          <div class="upload-row-top">
            <span>${escapeHtml(u.filename)}</span>
            <span>${pct}%</span>
          </div>
          <div class="progress-track"><div class="progress-fill" style="width:${pct}%"></div></div>
          <div class="upload-row-sub">${formatSize(u.receivedBytes)} / ${formatSize(u.totalBytes)} · ${speed}</div>
        </div>
      `;
    }).join('');
  }

  function renderItems() {
    const filtered = state.items.filter((it) => {
      if (state.filter === 'all') return true;
      if (state.filter === 'clips') return it.kind === 'text' || it.kind === 'image';
      return it.direction === state.filter;
    });

    if (filtered.length === 0) {
      els.itemList.innerHTML = `
        <div class="empty-state">
          <div class="empty-emoji">🔌</div>
          <div>暂无记录。把文件/文件夹拖到左边，或用手机浏览器打开 <code>${escapeHtml(els.phoneUrlText.textContent)}</code> 开始互传</div>
        </div>`;
      return;
    }

    els.itemList.innerHTML = filtered.map((it) => {
      const isPC = it.direction === 'pc_to_phone';
      const dirBadge = isPC
        ? '<span class="dir-badge pc">发给手机</span>'
        : '<span class="dir-badge phone">来自手机</span>';

      let iconHtml = '<div class="item-icon">📄</div>';
      if (it.kind === 'folder') iconHtml = '<div class="item-icon">📁</div>';
      else if (it.kind === 'text') iconHtml = '<div class="item-icon">📝</div>';
      else if (it.kind === 'image') {
        iconHtml = `<img class="item-thumb" src="/media/${encodeURIComponent(it.id)}" data-preview="${encodeURIComponent(it.id)}" alt="图片" />`;
      }

      let metaExtra = formatSize(it.size);
      if (it.kind === 'folder') metaExtra = `${it.fileCount || 0} 个文件 · ${formatSize(it.size)} · 流式 ZIP`;
      else if (it.kind === 'text') metaExtra = `${it.size} 字符`;

      const textHtml = it.kind === 'text'
        ? `<div class="item-text-box">${escapeHtml(it.text)}</div>`
        : '';

      const btns = [];
      if (it.kind === 'text') {
        btns.push(`<button class="btn" data-copy-id="${encodeURIComponent(it.id)}">复制</button>`);
      } else if (it.localPath) {
        btns.push(`<button class="btn" data-reveal-id="${encodeURIComponent(it.id)}">打开位置</button>`);
      }
      btns.push(`<button class="btn danger-ghost" data-del-id="${encodeURIComponent(it.id)}">移除</button>`);

      return `
        <div class="item-card">
          <div class="item-top">
            <div class="item-main">
              ${iconHtml}
              <div class="item-info">
                <div class="item-name" title="${escapeHtml(it.localPath || it.name)}">${escapeHtml(it.name)}</div>
                <div class="item-meta">
                  ${dirBadge}
                  <span>${metaExtra}</span>
                  <span>${formatTime(it.createdAt)}</span>
                </div>
              </div>
            </div>
            <div class="item-actions">${btns.join('')}</div>
          </div>
          ${textHtml}
        </div>
      `;
    }).join('');
  }

  function applyConfig(cfg) {
    if (!cfg) return;
    state.config = cfg;
    els.recvDirPreview.textContent = `接收目录：${cfg.receiveDir}`;
    els.cfgRecvDir.value = cfg.receiveDir || '';
    els.cfgPort.value = cfg.port || 18899;
    els.cfgHdcPath.value = cfg.hdcPath || '';
  }

  async function loadInitial() {
    if (!api()) return;
    const snap = await api().GetState();
    if (snap.serverError) {
      els.serverErrorBanner.hidden = false;
      els.serverErrorBanner.textContent = `本地端口启动失败：${snap.serverError}（可在设置中更换端口并重启）`;
    }
    renderUSB(snap.usb);
    state.items = Array.isArray(snap.items) ? snap.items : [];
    (snap.uploads || []).forEach((u) => state.uploads.set(u.uploadId, u));
    applyConfig(snap.config);
    renderUploads();
    renderItems();
  }

  function setupEvents() {
    if (window.runtime && window.runtime.EventsOn) {
      window.runtime.EventsOn('kuaichuan:event', (evt) => {
        if (!evt) return;
        if (evt.type === 'usb_status' && evt.usb) {
          renderUSB(evt.usb);
        } else if (evt.type === 'item_added' && evt.item) {
          if (!state.items.some((x) => x.id === evt.item.id)) {
            state.items.unshift(evt.item);
            renderItems();
          }
        } else if (evt.type === 'item_deleted') {
          state.items = state.items.filter((x) => x.id !== evt.itemId);
          renderItems();
        } else if (evt.type === 'items_cleared') {
          state.items = [];
          renderItems();
        } else if (evt.type === 'upload_progress' && evt.upload) {
          if (evt.upload.status === 'uploading') {
            state.uploads.set(evt.upload.uploadId, evt.upload);
          } else {
            state.uploads.delete(evt.upload.uploadId);
          }
          renderUploads();
        }
      });
    }
  }

  // Modal helpers
  document.addEventListener('click', (ev) => {
    const closeId = ev.target.closest('[data-close]')?.dataset.close;
    if (closeId) {
      document.getElementById(closeId).hidden = true;
    }
  });

  els.guideBtn.addEventListener('click', () => {
    els.guideModal.hidden = false;
  });

  els.settingsBtn.addEventListener('click', () => {
    if (state.config) applyConfig(state.config);
    els.settingsModal.hidden = false;
  });

  els.copyUrlBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().CopyText(els.phoneUrlText.textContent);
    showToast('已复制手机端地址：' + els.phoneUrlText.textContent);
  });

  els.reconnectBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().ReconnectUSB();
    showToast('正在重新检测 USB 连接...');
  });

  els.openDirBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().OpenReceiveDir();
  });

  els.pickFilesBtn.addEventListener('click', async () => {
    if (!api()) return;
    const items = await api().PickFiles();
    if (items && items.length) showToast(`已添加 ${items.length} 个文件`);
  });

  els.pickFolderBtn.addEventListener('click', async () => {
    if (!api()) return;
    const item = await api().PickFolder();
    if (item) showToast(`已添加文件夹：${item.name}`);
  });

  async function sendTextNow() {
    if (!api()) return;
    const text = els.textBox.value;
    if (!text.trim()) {
      showToast('请输入要发送的文字');
      return;
    }
    await api().SendText(text);
    els.textBox.value = '';
    showToast('已添加到中转站');
  }

  els.sendTextBtn.addEventListener('click', sendTextNow);
  els.textBox.addEventListener('keydown', (ev) => {
    if (ev.ctrlKey && ev.key === 'Enter') {
      ev.preventDefault();
      sendTextNow();
    }
  });

  // Support Ctrl+V pasting screenshots anywhere in the desktop window
  document.addEventListener('paste', async (ev) => {
    if (!api() || !ev.clipboardData) return;
    const items = ev.clipboardData.items || [];
    for (const clipItem of items) {
      if (clipItem.type && clipItem.type.startsWith('image/')) {
        ev.preventDefault();
        const blob = clipItem.getAsFile();
        if (!blob) continue;
        const reader = new FileReader();
        reader.onload = async () => {
          await api().SendClipboardImage('clipboard.png', blob.type, String(reader.result));
          showToast('已粘贴截图并添加到中转站');
        };
        reader.readAsDataURL(blob);
        return;
      }
    }
  });

  els.filterTabs.addEventListener('click', (ev) => {
    const tab = ev.target.closest('.tab');
    if (!tab) return;
    els.filterTabs.querySelectorAll('.tab').forEach((t) => t.classList.remove('active'));
    tab.classList.add('active');
    state.filter = tab.dataset.filter;
    renderItems();
  });

  els.clearBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().ClearHistory();
    showToast('已清空列表（磁盘文件不会被删除）');
  });

  els.itemList.addEventListener('click', async (ev) => {
    if (!api()) return;
    const copyBtn = ev.target.closest('[data-copy-id]');
    if (copyBtn) {
      const id = decodeURIComponent(copyBtn.dataset.copyId);
      const item = state.items.find((x) => x.id === id);
      if (item && item.text) {
        await api().CopyText(item.text);
        showToast('已复制到电脑剪贴板');
      }
      return;
    }
    const revealBtn = ev.target.closest('[data-reveal-id]');
    if (revealBtn) {
      const id = decodeURIComponent(revealBtn.dataset.revealId);
      await api().RevealItem(id);
      return;
    }
    const delBtn = ev.target.closest('[data-del-id]');
    if (delBtn) {
      const id = decodeURIComponent(delBtn.dataset.delId);
      await api().DeleteItem(id, false);
      return;
    }
    const img = ev.target.closest('[data-preview]');
    if (img) {
      els.previewImg.src = `/media/${img.dataset.preview}`;
      els.previewModal.hidden = false;
    }
  });

  els.chooseRecvBtn.addEventListener('click', async () => {
    if (!api()) return;
    const dir = await api().ChooseReceiveDir();
    if (dir) {
      els.cfgRecvDir.value = dir;
      if (state.config) state.config.receiveDir = dir;
      els.recvDirPreview.textContent = `接收目录：${dir}`;
      showToast('接收目录已更新');
    }
  });

  els.saveSettingsBtn.addEventListener('click', async () => {
    if (!api()) return;
    const port = parseInt(els.cfgPort.value, 10) || 18899;
    const hdcPath = els.cfgHdcPath.value.trim();
    const updated = await api().UpdateConfig(port, hdcPath);
    applyConfig(updated);
    els.settingsModal.hidden = true;
    showToast('设置已保存');
  });

  setupEvents();
  window.addEventListener('DOMContentLoaded', loadInitial);
  if (document.readyState !== 'loading') {
    loadInitial();
  }
})();
