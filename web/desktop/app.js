(() => {
  const api = () => window.go && window.go.desktop && window.go.desktop.App;

  const state = {
    usb: null,
    items: [],
    itemsVersion: 0,
    eventsSeenVersion: 0,
    uploads: new Map(),
    config: null,
    integrations: { sendTo: false, autoStart: false },
    miniMode: false,
    filter: 'all',
    pairCode: '',
    guideQrUrl: '',
  };

  const ICONS = {
    file: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/></svg>',
    folder: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>',
    text: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 7V5h16v2"/><path d="M12 5v14"/><path d="M9 19h6"/></svg>',
  };

  const TITLES = {
    all: '中转篮子',
    pending: '待手机取用',
    phone_to_pc: '来自手机',
    clips: '文字与截图',
  };

  const els = {
    usbDot: document.getElementById('usbDot'),
    miniDot: document.getElementById('miniDot'),
    usbStateText: document.getElementById('usbStateText'),
    usbSub: document.getElementById('usbSub'),
    phoneUrlText: document.getElementById('phoneUrlText'),
    extraUrlList: document.getElementById('extraUrlList'),
    openPhoneBtn: document.getElementById('openPhoneBtn'),
    showQrBtn: document.getElementById('showQrBtn'),
    guideUrl: document.getElementById('guideUrl'),
    guideQrImg: document.getElementById('guideQrImg'),
    guideQrUrl: document.getElementById('guideQrUrl'),
    guideQrTabs: document.getElementById('guideQrTabs'),
    guideOpenPhoneBtn: document.getElementById('guideOpenPhoneBtn'),
    guidePairRow: document.getElementById('guidePairRow'),
    guidePairCode: document.getElementById('guidePairCode'),
    copyPairCodeBtn: document.getElementById('copyPairCodeBtn'),
    guidePlatformTabs: document.getElementById('guidePlatformTabs'),
    activePortHint: document.getElementById('activePortHint'),
    appVersionTag: document.getElementById('appVersionTag'),
    copyUrlBtn: document.getElementById('copyUrlBtn'),
    reconnectBtn: document.getElementById('reconnectBtn'),
    autoClipSwitch: document.getElementById('autoClipSwitch'),
    miniModeBtn: document.getElementById('miniModeBtn'),
    restoreFullBtn: document.getElementById('restoreFullBtn'),
    openDirBtn: document.getElementById('openDirBtn'),
    guideBtn: document.getElementById('guideBtn'),
    settingsBtn: document.getElementById('settingsBtn'),
    stageTitle: document.getElementById('stageTitle'),
    stageCount: document.getElementById('stageCount'),
    clearBtn: document.getElementById('clearBtn'),
    serverErrorBanner: document.getElementById('serverErrorBanner'),
    uploadsStack: document.getElementById('uploadsStack'),
    itemList: document.getElementById('itemList'),
    filterTabs: document.getElementById('filterTabs'),
    countAll: document.getElementById('countAll'),
    countPending: document.getElementById('countPending'),
    countPhone: document.getElementById('countPhone'),
    countClips: document.getElementById('countClips'),
    textBox: document.getElementById('textBox'),
    pickFilesBtn: document.getElementById('pickFilesBtn'),
    pickFolderBtn: document.getElementById('pickFolderBtn'),
    pasteClipBtn: document.getElementById('pasteClipBtn'),
    sendTextBtn: document.getElementById('sendTextBtn'),
    guideModal: document.getElementById('guideModal'),
    settingsModal: document.getElementById('settingsModal'),
    previewModal: document.getElementById('previewModal'),
    previewImg: document.getElementById('previewImg'),
    previewCopyBtn: document.getElementById('previewCopyBtn'),
    previewRevealBtn: document.getElementById('previewRevealBtn'),
    cfgRecvDir: document.getElementById('cfgRecvDir'),
    chooseRecvBtn: document.getElementById('chooseRecvBtn'),
    resetRecvBtn: document.getElementById('resetRecvBtn'),
    cfgPort: document.getElementById('cfgPort'),
    cfgHdcPath: document.getElementById('cfgHdcPath'),
    cfgAdbPath: document.getElementById('cfgAdbPath'),
    cfgPairCode: document.getElementById('cfgPairCode'),
    resetAuthBtn: document.getElementById('resetAuthBtn'),
    prefAutoCopyPhone: document.getElementById('prefAutoCopyPhone'),
    prefAutoSyncPC: document.getElementById('prefAutoSyncPC'),
    prefMinimizeTray: document.getElementById('prefMinimizeTray'),
    prefNotify: document.getElementById('prefNotify'),
    prefAllowWireless: document.getElementById('prefAllowWireless'),
    intSendTo: document.getElementById('intSendTo'),
    intAutoStart: document.getElementById('intAutoStart'),
    quitAppBtn: document.getElementById('quitAppBtn'),
    resetAllSettingsBtn: document.getElementById('resetAllSettingsBtn'),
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

  function applyPairCode(code) {
    state.pairCode = code || '';
    if (els.guidePairCode) els.guidePairCode.textContent = state.pairCode || '------';
    if (els.cfgPairCode) els.cfgPairCode.value = state.pairCode || '------';
    if (els.guidePairRow) els.guidePairRow.hidden = !state.pairCode;
  }

  function applyMiniMode(mini) {
    state.miniMode = !!mini;
    document.body.classList.toggle('mini-mode', state.miniMode);
    els.restoreFullBtn.hidden = !state.miniMode;
  }

  function setGuideTab(tabName) {
    if (!els.guidePlatformTabs) return;
    els.guidePlatformTabs.querySelectorAll('.guide-tab').forEach((btn) => {
      btn.classList.toggle('active', btn.dataset.guideTab === tabName);
    });
    document.querySelectorAll('[data-guide-panel]').forEach((panel) => {
      panel.hidden = panel.dataset.guidePanel !== tabName;
    });
  }

  function updateGuideQR(targetUrl) {
    const fallbackUrl = (state.usb && state.usb.phoneUrl) || 'http://127.0.0.1:18899';
    const url = targetUrl || fallbackUrl;
    state.guideQrUrl = url;
    if (els.guideQrUrl) els.guideQrUrl.textContent = url;
    if (els.guideQrImg) {
      els.guideQrImg.src = `/qr.png?url=${encodeURIComponent(url)}&t=${Date.now()}`;
    }
    if (els.guideQrTabs) {
      els.guideQrTabs.querySelectorAll('.guide-qr-pill').forEach((p) => {
        p.classList.toggle('active', p.dataset.qrUrl === url);
      });
    }
  }

  function renderGuideEndpointTabs(usb) {
    const endpoints = Array.isArray(usb && usb.phoneUrls) ? usb.phoneUrls : [];
    const fallback = (usb && usb.phoneUrl) || (endpoints[0] && endpoints[0].url) || 'http://127.0.0.1:18899';
    if (!els.guideQrTabs) return fallback;
    if (endpoints.length > 1) {
      els.guideQrTabs.hidden = false;
      const curr = state.guideQrUrl || (usb && usb.phoneUrl) || '';
      const hasCurr = endpoints.some((ep) => ep.url === curr);
      const activeUrl = hasCurr ? curr : endpoints[0].url;
      els.guideQrTabs.innerHTML = endpoints.map((ep) => `
        <button class="guide-qr-pill ${ep.url === activeUrl ? 'active' : ''}" data-qr-url="${escapeHtml(ep.url)}" type="button">${escapeHtml(ep.label)}</button>
      `).join('');
      return activeUrl;
    }
    els.guideQrTabs.hidden = true;
    els.guideQrTabs.innerHTML = '';
    return fallback;
  }

  function openGuideModal() {
    const usb = state.usb || {};
    const activeUrl = renderGuideEndpointTabs(usb);
    if (els.guideOpenPhoneBtn) {
      els.guideOpenPhoneBtn.hidden = !usb.canAutoOpen;
    }
    if (usb.engine === 'ios_usb' || usb.appleUsbDetected) {
      setGuideTab('ios');
    } else if (usb.engine === 'usb_net') {
      setGuideTab('usbnet');
    } else {
      setGuideTab('android');
    }
    updateGuideQR(activeUrl);
    els.guideModal.hidden = false;
  }

  function renderUSB(usb) {
    if (!usb) return;
    const prevUrl = state.usb && state.usb.phoneUrl;
    state.usb = usb;
    const labels = {
      connected: '已连接 · USB',
      unauthorized: '等待授权',
      needs_setup: 'iPhone 待启用',
      connecting: '连接中',
      disconnected: '未连接手机',
      no_hdc: '就绪 · USB 网卡',
      error: '连接异常',
    };
    const engineLabels = {
      adb: 'Android · ADB',
      hdc: 'HarmonyOS · HDC',
      ios_usb: 'iPhone USB',
      usb_net: 'USB 网卡',
      'hdc+adb': 'HDC + ADB',
      multi: '多设备',
    };
    const st = usb.state || 'disconnected';
    els.usbDot.className = 'usb-dot ' + st;
    els.miniDot.className = 'mini-status-dot ' + st;
    let stateLabel = labels[st] || st;
    if (st === 'connected' && usb.engine) {
      stateLabel = `已连接 · ${engineLabels[usb.engine] || String(usb.engine).toUpperCase()}`;
    } else if (st === 'needs_setup') {
      stateLabel = usb.engine === 'ios_usb' ? 'iPhone 待启用' : '已插线 · 待开调试';
    }
    els.usbStateText.textContent = stateLabel;

    const sub = usb.osVersion || usb.message || '请连接手机数据线';
    els.usbSub.textContent = sub;
    els.usbSub.title = usb.message || sub;

    if (usb.phoneUrl) {
      els.phoneUrlText.textContent = usb.phoneUrl.replace(/^https?:\/\//, '');
      if (els.guideUrl) els.guideUrl.textContent = usb.phoneUrl;
      if (!els.guideModal.hidden) {
        const activeUrl = renderGuideEndpointTabs(usb);
        if (!state.guideQrUrl || state.guideQrUrl !== activeUrl || prevUrl !== usb.phoneUrl) {
          updateGuideQR(activeUrl);
        }
      }
    }

    if (els.openPhoneBtn) {
      els.openPhoneBtn.hidden = !usb.canAutoOpen;
    }
    if (els.guideOpenPhoneBtn) {
      els.guideOpenPhoneBtn.hidden = !usb.canAutoOpen;
    }

    if (els.extraUrlList) {
      const endpoints = Array.isArray(usb.phoneUrls) ? usb.phoneUrls : [];
      if (endpoints.length > 1) {
        els.extraUrlList.hidden = false;
        els.extraUrlList.innerHTML = endpoints.slice(1).map((ep) => `
          <button class="device-url-row" data-copy-url="${escapeHtml(ep.url)}" title="点击复制 ${escapeHtml(ep.label)} 地址">
            <span class="mono">${escapeHtml(ep.url.replace(/^https?:\/\//, ''))}</span>
            <span class="copy-hint">${escapeHtml(ep.label)}</span>
          </button>
        `).join('');
      } else {
        els.extraUrlList.hidden = true;
        els.extraUrlList.innerHTML = '';
      }
    }

    if (els.activePortHint && usb.port) {
      const modeText = usb.autoPort ? '（端口冲突已自动切换，无需手动核对）' : '（自动可用）';
      els.activePortHint.textContent = `当前本机监听端口：${usb.port} ${modeText}`;
    }
  }

  function renderUploads() {
    const active = Array.from(state.uploads.values()).filter((u) => u.status === 'uploading');
    if (active.length === 0) {
      els.uploadsStack.hidden = true;
      els.uploadsStack.innerHTML = '';
      return;
    }
    els.uploadsStack.hidden = false;
    els.uploadsStack.innerHTML = active.map((u) => {
      const pct = u.totalBytes > 0 ? Math.min(100, Math.round((u.receivedBytes / u.totalBytes) * 100)) : 0;
      const speed = u.speedBps > 0 ? `${(u.speedBps / 1048576).toFixed(2)} MB/s` : '--';
      const eta = formatETA(u.totalBytes - u.receivedBytes, u.speedBps);
      return `
        <div class="upload-card">
          <div class="upload-top">
            <span>正在接收 · ${escapeHtml(u.filename)}</span>
            <span class="mono">${pct}%</span>
          </div>
          <div class="progress-track"><div class="progress-fill" style="width:${pct}%"></div></div>
          <div class="upload-sub mono">${formatSize(u.receivedBytes)} / ${formatSize(u.totalBytes)} · ${speed}${eta}</div>
        </div>
      `;
    }).join('');
  }

  function updateCounts() {
    els.countAll.textContent = state.items.length;
    els.countPending.textContent = state.items.filter((it) => it.direction === 'pc_to_phone' && !it.picked).length;
    els.countPhone.textContent = state.items.filter((it) => it.direction === 'phone_to_pc').length;
    els.countClips.textContent = state.items.filter((it) => it.kind === 'text' || it.kind === 'image').length;
  }

  function renderItems() {
    updateCounts();
    const filtered = state.items.filter((it) => {
      if (state.filter === 'all') return true;
      if (state.filter === 'pending') return it.direction === 'pc_to_phone' && !it.picked;
      if (state.filter === 'clips') return it.kind === 'text' || it.kind === 'image';
      return it.direction === state.filter;
    });

    els.stageTitle.textContent = TITLES[state.filter] || '中转篮子';
    els.stageCount.textContent = filtered.length > 0 ? `${filtered.length} 项` : '';
    els.clearBtn.hidden = state.items.length === 0 || state.miniMode;

    if (filtered.length === 0) {
      const url = (state.usb && state.usb.phoneUrl) || 'http://127.0.0.1:18899';
      els.itemList.innerHTML = `
        <div class="empty-state">
          <img class="empty-icon-img" src="/app-icon.png" alt="" />
          <h2 class="empty-title">插上线，随手传。</h2>
          <div class="empty-sub">支持 Android / HarmonyOS / iPhone，免装手机 App。拖入文件、按 Ctrl+V 粘贴截图，或在手机浏览器打开 <code class="mono">${escapeHtml(url)}</code></div>
        </div>`;
      return;
    }

    els.itemList.innerHTML = filtered.map((it) => {
      const isPC = it.direction === 'pc_to_phone';
      const dirBadge = isPC
        ? '<span class="dir-pill pc">发给手机</span>'
        : '<span class="dir-pill phone">来自手机</span>';
      const pickedBadge = isPC && it.picked ? '<span class="picked-pill">手机已取</span>' : '';

      let iconHtml = `<div class="item-icon">${ICONS.file}</div>`;
      if (it.kind === 'folder') iconHtml = `<div class="item-icon tone-warm">${ICONS.folder}</div>`;
      else if (it.kind === 'text') iconHtml = `<div class="item-icon">${ICONS.text}</div>`;
      else if (it.kind === 'image') {
        iconHtml = `<img class="item-thumb" src="/media/${encodeURIComponent(it.id)}" data-preview="${encodeURIComponent(it.id)}" alt="图片" onerror="this.style.display='none'" />`;
      } else {
        const badge = getFileBadge(it.name);
        if (badge) {
          iconHtml = `<div class="item-icon ext-badge tone-${badge.tone}"><span class="mono">${escapeHtml(badge.label)}</span></div>`;
        }
      }

      let metaExtra = formatSize(it.size);
      if (it.kind === 'folder') metaExtra = `${it.fileCount || 0} 个文件 · ${formatSize(it.size)} · 流式 ZIP`;
      else if (it.kind === 'text') metaExtra = `${Array.from(String(it.text || '')).length} 字符`;

      const textHtml = it.kind === 'text'
        ? `<div class="item-text-box">${escapeHtml(it.text)}</div>`
        : '';

      const firstURL = it.kind === 'text' ? extractFirstURL(it.text) : '';
      const btns = [];
      if (it.kind === 'text' || it.localPath) {
        btns.push(`<button class="action-chip copy" data-copy-item="${encodeURIComponent(it.id)}">复制</button>`);
      }
      if (firstURL) {
        btns.push(`<button class="action-chip" data-open-url="${encodeURIComponent(firstURL)}">打开链接</button>`);
      }
      if (it.kind !== 'text' && it.localPath) {
        btns.push(`<button class="action-chip" data-open-id="${encodeURIComponent(it.id)}">打开</button>`);
        btns.push(`<button class="action-chip" data-reveal-id="${encodeURIComponent(it.id)}">位置</button>`);
      }
      btns.push(`<button class="action-chip del" data-del-id="${encodeURIComponent(it.id)}">移除</button>`);

      const nameAttr = (it.kind !== 'text' && it.localPath)
        ? `class="item-name clickable" data-open-id="${encodeURIComponent(it.id)}" title="点击打开：${escapeHtml(it.localPath)}"`
        : `class="item-name" title="${escapeHtml(it.localPath || it.name)}"`;

      return `
        <div class="item-card">
          <div class="item-top">
            <div class="item-main">
              ${iconHtml}
              <div class="item-info">
                <div ${nameAttr}>${escapeHtml(it.name)}</div>
                <div class="item-meta">
                  ${dirBadge}
                  ${pickedBadge}
                  <span class="mono">${metaExtra}</span>
                  <span class="mono">${formatTime(it.createdAt)}</span>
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

  function applyConfig(cfg, integrations) {
    if (cfg) {
      state.config = cfg;
      els.cfgRecvDir.value = cfg.receiveDir || '';
      if (cfg.receiveDir) {
        els.openDirBtn.title = '打开接收目录：' + cfg.receiveDir;
      }
      els.cfgPort.value = cfg.port ? cfg.port : '';
      els.cfgHdcPath.value = cfg.hdcPath || '';
      if (els.cfgAdbPath) els.cfgAdbPath.value = cfg.adbPath || '';
      els.prefAutoCopyPhone.checked = !!cfg.autoCopyFromPhone;
      els.prefAutoSyncPC.checked = !!cfg.autoSyncPCClipboard;
      els.prefMinimizeTray.checked = !!cfg.minimizeToTray;
      els.prefNotify.checked = !!cfg.notifyOnReceive;
      if (els.prefAllowWireless) els.prefAllowWireless.checked = !!cfg.allowWirelessDebug;
      els.autoClipSwitch.checked = !!cfg.autoSyncPCClipboard;
    }
    if (integrations) {
      state.integrations = integrations;
      els.intSendTo.checked = !!integrations.sendTo;
      els.intAutoStart.checked = !!integrations.autoStart;
    }
  }

  let initialLoaded = false;
  let initialLoading = false;
  let initialRetryTimer = null;

  async function syncLatestItems() {
    if (!api()) return;
    try {
      const snap = await api().GetState();
      const snapVer = typeof snap.itemsVersion === 'number' ? snap.itemsVersion : 0;
      if (snapVer >= state.itemsVersion) {
        state.items = Array.isArray(snap.items) ? snap.items : [];
        state.itemsVersion = snapVer;
        renderItems();
      }
    } catch (_) {}
  }

  async function loadInitial() {
    if (initialLoaded || initialLoading || !api()) return;
    initialLoading = true;
    clearTimeout(initialRetryTimer);
    try {
      const snap = await api().GetState();
      if (snap.serverError) {
        els.serverErrorBanner.hidden = false;
        els.serverErrorBanner.textContent = snap.serverError;
      } else {
        els.serverErrorBanner.hidden = true;
      }
      if (snap.version && els.appVersionTag) {
        els.appVersionTag.textContent = 'v' + snap.version;
      }
      applyMiniMode(snap.miniMode);
      if (snap.pairCode) applyPairCode(snap.pairCode);
      renderUSB(snap.usb);
      const snapVer = typeof snap.itemsVersion === 'number' ? snap.itemsVersion : 0;
      if (state.eventsSeenVersion === 0 || snapVer >= state.eventsSeenVersion) {
        state.items = Array.isArray(snap.items) ? snap.items : [];
        state.itemsVersion = snapVer;
      }
      (snap.uploads || []).forEach((u) => state.uploads.set(u.uploadId, u));
      applyConfig(snap.config, snap.integrations);
      renderUploads();
      renderItems();
      initialLoaded = true;
      if (state.eventsSeenVersion > snapVer) {
        syncLatestItems();
      }
    } catch (_) {
      initialRetryTimer = setTimeout(loadInitial, 800);
    } finally {
      initialLoading = false;
    }
  }

  function setupFileDrop() {
    if (!setupFileDrop._dragEnterBound) {
      setupFileDrop._dragEnterBound = true;
      // Always block default dragenter for external files so WebView2 never navigates or opens its Download popup.
      window.addEventListener('dragenter', (ev) => {
        if (ev.dataTransfer && Array.from(ev.dataTransfer.types || []).includes('Files')) {
          ev.preventDefault();
        }
      });
    }
    if (setupFileDrop._bound) return;

    if (window.runtime && typeof window.runtime.OnFileDrop === 'function') {
      setupFileDrop._bound = true;
      window.runtime.OnFileDrop((x, y, paths) => {
        const valid = (paths || []).filter(Boolean);
        if (valid.length > 0) {
          showToast(`已放入中转站（${valid.length} 项），手机可立即取用`);
        }
      }, true);
      return;
    }

    // Fallback guard in case Wails runtime initializes slightly later.
    if (!setupFileDrop._fallback) {
      setupFileDrop._fallback = true;
      window.addEventListener('dragover', (ev) => {
        if (ev.dataTransfer && Array.from(ev.dataTransfer.types || []).includes('Files')) {
          ev.preventDefault();
        }
      });
      window.addEventListener('drop', (ev) => {
        if (ev.dataTransfer && Array.from(ev.dataTransfer.types || []).includes('Files')) {
          ev.preventDefault();
        }
      });
    }
  }

  function setupEvents() {
    setupFileDrop();
    if (setupEvents._bound) return;
    if (window.runtime && window.runtime.EventsOn) {
      setupEvents._bound = true;
      window.runtime.EventsOn('kuaichuan:event', (evt) => {
        if (!evt) return;
        if (typeof evt.version === 'number' && evt.version > 0) {
          if (evt.version > state.eventsSeenVersion) state.eventsSeenVersion = evt.version;
          if (evt.version > state.itemsVersion) state.itemsVersion = evt.version;
        }
        if (evt.type === 'usb_status' && evt.usb) {
          renderUSB(evt.usb);
        } else if (evt.type === 'mini_mode' && typeof evt.miniMode === 'boolean') {
          applyMiniMode(evt.miniMode);
          renderItems();
        } else if (evt.type === 'item_added' && evt.item) {
          if (!state.items.some((x) => x.id === evt.item.id)) {
            state.items.unshift(evt.item);
            renderItems();
          }
        } else if (evt.type === 'item_updated' && evt.item) {
          const idx = state.items.findIndex((x) => x.id === evt.item.id);
          if (idx >= 0) {
            state.items[idx] = evt.item;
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

  document.addEventListener('click', (ev) => {
    const closeId = ev.target.closest('[data-close]')?.dataset.close;
    if (closeId) {
      document.getElementById(closeId).hidden = true;
      return;
    }
    if (ev.target && ev.target.classList && ev.target.classList.contains('modal-backdrop')) {
      ev.target.hidden = true;
    }
  });

  document.addEventListener('keydown', (ev) => {
    if (ev.key === 'Escape') {
      els.guideModal.hidden = true;
      els.settingsModal.hidden = true;
      els.previewModal.hidden = true;
    }
  });

  els.guideBtn.addEventListener('click', openGuideModal);
  if (els.showQrBtn) {
    els.showQrBtn.addEventListener('click', openGuideModal);
  }
  if (els.guidePlatformTabs) {
    els.guidePlatformTabs.addEventListener('click', (ev) => {
      const tab = ev.target.closest('[data-guide-tab]');
      if (tab) setGuideTab(tab.dataset.guideTab);
    });
  }
  if (els.guideQrTabs) {
    els.guideQrTabs.addEventListener('click', (ev) => {
      const pill = ev.target.closest('[data-qr-url]');
      if (pill) updateGuideQR(pill.dataset.qrUrl);
    });
  }

  async function triggerOpenOnPhone() {
    if (!api()) return;
    try {
      const msg = await api().OpenOnPhone();
      showToast(msg || '已在手机端打开快传网页');
    } catch (e) {
      showToast(String(e));
    }
  }
  if (els.openPhoneBtn) {
    els.openPhoneBtn.addEventListener('click', triggerOpenOnPhone);
  }
  if (els.guideOpenPhoneBtn) {
    els.guideOpenPhoneBtn.addEventListener('click', triggerOpenOnPhone);
  }
  if (els.extraUrlList) {
    els.extraUrlList.addEventListener('click', async (ev) => {
      const btn = ev.target.closest('[data-copy-url]');
      if (!btn || !api()) return;
      const u = btn.dataset.copyUrl;
      await api().CopyText(u);
      showToast('已复制手机端地址：' + u);
    });
  }

  els.settingsBtn.addEventListener('click', async () => {
    if (api()) {
      const ints = await api().GetSystemIntegrations();
      applyConfig(state.config, ints);
    }
    els.settingsModal.hidden = false;
  });

  els.copyUrlBtn.addEventListener('click', async () => {
    if (!api()) return;
    const url = (state.usb && state.usb.phoneUrl) || 'http://127.0.0.1:18899';
    await api().CopyText(url);
    showToast('已复制手机端地址：' + url);
  });

  els.autoClipSwitch.addEventListener('change', async () => {
    if (!api() || !state.config) return;
    const next = els.autoClipSwitch.checked;
    try {
      const updated = await api().UpdatePreferences(
        state.config.autoCopyFromPhone,
        next,
        state.config.minimizeToTray,
        state.config.notifyOnReceive,
        !!state.config.allowWirelessDebug
      );
      applyConfig(updated, null);
      showToast(next ? '已开启：自动接管电脑 Ctrl+C' : '已关闭自动接管复制');
    } catch (e) {
      els.autoClipSwitch.checked = !next;
      showToast('更新通用剪贴板失败：' + e);
    }
  });

  els.miniModeBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().ToggleMiniMode(true);
  });

  els.restoreFullBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().ToggleMiniMode(false);
  });

  els.reconnectBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().ReconnectUSB();
    showToast('正在重新检测 USB 通道...');
  });

  els.openDirBtn.addEventListener('click', async () => {
    if (!api()) return;
    try {
      await api().OpenReceiveDir();
    } catch (e) {
      showToast('打开接收目录失败：' + e);
    }
  });

  els.pickFilesBtn.addEventListener('click', async () => {
    if (!api()) return;
    try {
      const items = await api().PickFiles();
      if (items && items.length) showToast(`已放入中转站（${items.length} 个文件）`);
    } catch (e) {
      showToast('选择文件失败：' + e);
    }
  });

  els.pickFolderBtn.addEventListener('click', async () => {
    if (!api()) return;
    try {
      const item = await api().PickFolder();
      if (item) showToast(`已放入文件夹：${item.name}`);
    } catch (e) {
      showToast('选择文件夹失败：' + e);
    }
  });

  els.pasteClipBtn.addEventListener('click', async () => {
    if (!api()) return;
    try {
      const msg = await api().PasteClipboardNow();
      showToast(msg || '已放入剪贴板内容');
    } catch (e) {
      showToast(String(e));
    }
  });

  let sendingText = false;
  async function sendTextNow() {
    if (!api() || sendingText) return;
    const text = els.textBox.value;
    if (!text.trim()) {
      showToast('请输入要发送的文字');
      return;
    }
    sendingText = true;
    els.sendTextBtn.disabled = true;
    els.textBox.value = '';
    els.textBox.style.height = 'auto';
    try {
      await api().SendText(text);
      showToast('已发入中转篮子');
    } catch (e) {
      if (!els.textBox.value) {
        els.textBox.value = text;
        els.textBox.style.height = 'auto';
        els.textBox.style.height = Math.min(els.textBox.scrollHeight, 120) + 'px';
      }
      showToast('发送失败：' + e);
    } finally {
      sendingText = false;
      els.sendTextBtn.disabled = false;
    }
  }

  els.sendTextBtn.addEventListener('click', sendTextNow);
  els.textBox.addEventListener('input', () => {
    els.textBox.style.height = 'auto';
    els.textBox.style.height = Math.min(els.textBox.scrollHeight, 120) + 'px';
  });
  els.textBox.addEventListener('keydown', (ev) => {
    if (ev.ctrlKey && ev.key === 'Enter') {
      ev.preventDefault();
      sendTextNow();
    }
  });

  function readBlobAsDataURL(blob) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(String(reader.result || ''));
      reader.onerror = () => reject(reader.error || new Error('读取图片失败'));
      reader.readAsDataURL(blob);
    });
  }

  document.addEventListener('paste', async (ev) => {
    if (!api()) return;
    // Never hijack Ctrl+V into the transfer basket while Settings, Guide, or Preview modals are open.
    if (!els.settingsModal.hidden || !els.guideModal.hidden || !els.previewModal.hidden) {
      return;
    }
    const isTypingInput = ev.target && (ev.target.tagName === 'TEXTAREA' || ev.target.tagName === 'INPUT');
    const items = (ev.clipboardData && ev.clipboardData.items) ? Array.from(ev.clipboardData.items) : [];
    const hasFileItem = items.some((it) => it.kind === 'file');
    const imageItems = items.filter((it) => it.kind === 'file' && it.type && it.type.startsWith('image/'));
    const hasPlainText = items.some((it) => it.kind === 'string' && it.type === 'text/plain');

    // Check native CF_HDROP first when pasting files from Explorer (which may expose a single icon/image preview alongside files).
    if (hasFileItem && typeof api().PasteClipboardFilesIfAny === 'function') {
      ev.preventDefault();
      try {
        const fileMsg = await api().PasteClipboardFilesIfAny();
        if (fileMsg) {
          showToast(fileMsg);
          return;
        }
      } catch (e) {
        if (imageItems.length === 0) {
          showToast(String(e));
          return;
        }
      }
    }

    if (imageItems.length > 0) {
      ev.preventDefault();
      let sentCount = 0;
      for (const clipItem of imageItems) {
        const blob = clipItem.getAsFile();
        if (!blob) continue;
        try {
          const dataUrl = await readBlobAsDataURL(blob);
          await api().SendClipboardImage('', blob.type || '', dataUrl);
          sentCount++;
        } catch (e) {
          showToast('粘贴图片失败：' + e);
        }
      }
      if (sentCount > 0) {
        showToast(sentCount === 1 ? '已粘贴截图并放入中转篮子' : `已粘贴 ${sentCount} 张图片并放入中转篮子`);
      }
      return;
    }

    // Outside text inputs (or when pasting non-text native clipboard content), read native Windows clipboard.
    if (!isTypingInput || !hasPlainText) {
      ev.preventDefault();
      try {
        const msg = await api().PasteClipboardNow();
        showToast(msg || '已放入中转篮子');
      } catch (e) {
        if (!isTypingInput) {
          showToast(String(e));
        }
      }
    }
  });

  els.filterTabs.addEventListener('click', (ev) => {
    const tab = ev.target.closest('.nav-item');
    if (!tab) return;
    els.filterTabs.querySelectorAll('.nav-item').forEach((t) => t.classList.remove('active'));
    tab.classList.add('active');
    state.filter = tab.dataset.filter;
    renderItems();
  });

  els.clearBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().ClearHistory();
    showToast('已清空记录（磁盘文件不会被删除）');
  });

  els.itemList.addEventListener('click', async (ev) => {
    if (!api()) return;
    const copyBtn = ev.target.closest('[data-copy-item]');
    if (copyBtn) {
      const id = decodeURIComponent(copyBtn.dataset.copyItem);
      try {
        const msg = await api().CopyItem(id);
        showToast(msg || '已复制到电脑剪贴板');
      } catch (e) {
        showToast('复制失败：' + e);
      }
      return;
    }
    const openUrlBtn = ev.target.closest('[data-open-url]');
    if (openUrlBtn) {
      const targetUrl = decodeURIComponent(openUrlBtn.dataset.openUrl);
      try {
        await api().OpenURL(targetUrl);
      } catch (e) {
        showToast('打开链接失败：' + e);
      }
      return;
    }
    const openBtn = ev.target.closest('[data-open-id]');
    if (openBtn) {
      const id = decodeURIComponent(openBtn.dataset.openId);
      try {
        await api().OpenItem(id);
      } catch (e) {
        showToast('打开文件失败：' + e);
      }
      return;
    }
    const revealBtn = ev.target.closest('[data-reveal-id]');
    if (revealBtn) {
      const id = decodeURIComponent(revealBtn.dataset.revealId);
      try {
        await api().RevealItem(id);
      } catch (e) {
        showToast('打开位置失败：' + e);
      }
      return;
    }
    const delBtn = ev.target.closest('[data-del-id]');
    if (delBtn) {
      const id = decodeURIComponent(delBtn.dataset.delId);
      try {
        await api().DeleteItem(id, false);
      } catch (e) {
        showToast('移除失败：' + e);
      }
      return;
    }
    const img = ev.target.closest('[data-preview]');
    if (img) {
      const id = decodeURIComponent(img.dataset.preview);
      els.previewModal.dataset.itemId = id;
      els.previewImg.src = `/media/${encodeURIComponent(id)}`;
      els.previewModal.hidden = false;
    }
  });

  els.previewCopyBtn.addEventListener('click', async () => {
    const id = els.previewModal.dataset.itemId;
    if (!api() || !id) return;
    try {
      const msg = await api().CopyItem(id);
      showToast(msg || '已复制图片');
    } catch (e) {
      showToast('复制失败：' + e);
    }
  });

  els.previewRevealBtn.addEventListener('click', async () => {
    const id = els.previewModal.dataset.itemId;
    if (!api() || !id) return;
    try {
      await api().RevealItem(id);
    } catch (e) {
      showToast('打开位置失败：' + e);
    }
  });

  els.chooseRecvBtn.addEventListener('click', async () => {
    if (!api()) return;
    try {
      const dir = await api().ChooseReceiveDir();
      if (dir) {
        els.cfgRecvDir.value = dir;
        els.openDirBtn.title = '打开接收目录：' + dir;
        if (state.config) state.config.receiveDir = dir;
        els.serverErrorBanner.hidden = true;
        showToast('接收目录已更新');
      }
    } catch (e) {
      showToast('更改接收目录失败：' + e);
    }
  });

  if (els.resetRecvBtn) {
    els.resetRecvBtn.addEventListener('click', async () => {
      if (!api()) return;
      try {
        const dir = await api().ResetReceiveDir();
        if (dir) {
          els.cfgRecvDir.value = dir;
          els.openDirBtn.title = '打开接收目录：' + dir;
          if (state.config) state.config.receiveDir = dir;
          els.serverErrorBanner.hidden = true;
          showToast('已恢复默认接收目录：' + dir);
        }
      } catch (e) {
        showToast('恢复默认目录失败：' + e);
      }
    });
  }

  els.intSendTo.addEventListener('change', async () => {
    if (!api()) return;
    try {
      const ints = await api().ToggleSendToIntegration(els.intSendTo.checked);
      applyConfig(null, ints);
      showToast(ints.sendTo ? '已添加到右键「发送到」菜单' : '已移除右键菜单快捷方式');
    } catch (e) {
      els.intSendTo.checked = !els.intSendTo.checked;
      showToast('更新右键菜单失败: ' + e);
    }
  });

  els.intAutoStart.addEventListener('change', async () => {
    if (!api()) return;
    try {
      const ints = await api().ToggleAutoStartIntegration(els.intAutoStart.checked);
      applyConfig(null, ints);
      showToast(ints.autoStart ? '已开启开机静默自启' : '已关闭开机自启');
    } catch (e) {
      els.intAutoStart.checked = !els.intAutoStart.checked;
      showToast('更新开机自启失败: ' + e);
    }
  });

  els.quitAppBtn.addEventListener('click', async () => {
    if (!api()) return;
    await api().QuitApp();
  });

  if (els.resetAllSettingsBtn) {
    els.resetAllSettingsBtn.addEventListener('click', async () => {
      if (!api()) return;
      try {
        const def = await api().ResetAllSettings();
        applyConfig(def, null);
        if (api().GetPairCode) {
          const nextCode = await api().GetPairCode();
          applyPairCode(nextCode);
        }
        els.serverErrorBanner.hidden = true;
        showToast('已一键恢复全部默认设置并即时生效');
      } catch (e) {
        showToast('恢复默认设置失败：' + e);
      }
    });
  }

  if (els.copyPairCodeBtn) {
    els.copyPairCodeBtn.addEventListener('click', async () => {
      if (!api() || !state.pairCode) return;
      try {
        await api().CopyText(state.pairCode);
        showToast('已复制 6 位配对码：' + state.pairCode);
      } catch (e) {
        showToast('复制失败：' + e);
      }
    });
  }

  if (els.resetAuthBtn) {
    els.resetAuthBtn.addEventListener('click', async () => {
      if (!api() || !api().ResetAuthSecret) return;
      try {
        const nextCode = await api().ResetAuthSecret();
        applyPairCode(nextCode);
        if (els.guideModal && !els.guideModal.hidden) {
          updateGuideQR(els.guideQrUrl && els.guideQrUrl.textContent);
        }
        showToast('访问密钥已重置，新配对码：' + nextCode);
      } catch (e) {
        showToast('重置访问密钥失败：' + e);
      }
    });
  }

  els.saveSettingsBtn.addEventListener('click', async () => {
    if (!api()) return;
    const rawPort = els.cfgPort.value.trim();
    let port = 0;
    if (rawPort !== '') {
      if (!/^\d+$/.test(rawPort)) {
        showToast('端口请留空（自动），或填写 1024–65535 之间的数字');
        return;
      }
      port = parseInt(rawPort, 10);
      if (port !== 0 && (port < 1024 || port > 65535)) {
        showToast('端口范围需在 1024–65535 之间（填 0 或留空为自动）');
        return;
      }
      if (port === 5037 || port === 8710) {
        showToast('5037 和 8710 为手机调试系统保留端口，请换用其他端口');
        return;
      }
    }
    const hdcPath = els.cfgHdcPath.value.trim();
    const adbPath = els.cfgAdbPath ? els.cfgAdbPath.value.trim() : '';
    try {
      let updated = await api().UpdateConfig(port, hdcPath, adbPath);
      updated = await api().UpdatePreferences(
        els.prefAutoCopyPhone.checked,
        els.prefAutoSyncPC.checked,
        els.prefMinimizeTray.checked,
        els.prefNotify.checked,
        els.prefAllowWireless ? els.prefAllowWireless.checked : false
      );
      applyConfig(updated, null);
      els.serverErrorBanner.hidden = true;
      els.settingsModal.hidden = true;
      showToast('设置已保存并即时生效');
    } catch (e) {
      showToast('保存设置失败：' + e);
    }
  });

  setupEvents();
  window.addEventListener('DOMContentLoaded', () => {
    setupEvents();
    loadInitial();
  });
  window.addEventListener('load', () => {
    setupEvents();
    loadInitial();
  });
  if (document.readyState !== 'loading') {
    loadInitial();
  }
})();
