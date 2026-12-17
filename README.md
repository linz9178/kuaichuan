# USB 快传 · Kuaichuan

**电脑 ↔ 手机 纯 USB 有线免装 App 互传中转站**

> 网速太慢、Wi-Fi 传大文件龟速？普通有线工具还要两边各装一个客户端、手动核对 IP 和端口？
> **Kuaichuan 只需要在电脑打开一个轻量程序，手机什么都不用装**——插上 USB 数据线，自动识别设备与空闲端口，手机浏览器扫一下（或电脑点一下「手机打开」）就能高速双向传文件、文件夹、原图和剪贴板。

---

## 为什么做 Kuaichuan？

| 痛点 | 传统无线/云端快传 | 传统有线互传软件 | **USB 快传 · Kuaichuan** |
| :--- | :--- | :--- | :--- |
| 依赖慢速 Wi-Fi / 路由器 | 需要同局域网，慢网速受限 | 不需要 | **纯 USB 有线直连，不走路由器与流量** |
| 手机端是否需要安装 App | 往往需要 | 两端都得下载安装 | **零安装！手机自带浏览器打开本地网页即用** |
| 端口冲突 / 手动核对端口 | 经常要手输 IP:端口 | 需核对或配置端口 | **自动探测空闲端口 + 跨端口映射 + 动态二维码 / 一键唤醒手机浏览器** |
| 支持的手机系统 | 视 App 而定 | 常绑定单一品牌 | **Android / HarmonyOS / iPhone & iPad 全覆盖，支持多机同时连** |

---

## 支持平台与三引擎自动识别

插上数据线后，Kuaichuan 会在后台并行检测三种纯 USB 通道，**自动匹配并切换**，无需手动选择模式：

| 手机系统 | 自动识别通道 | 手机端访问方式 | 备注 |
| :--- | :--- | :--- | :--- |
| **Android**（小米 / 荣耀 / OPPO / vivo / 三星 / Pixel 等） | **ADB 纯 USB 隧道**（内置 `ADB_LIBUSB=1` 免装第三方驱动） | `http://127.0.0.1:<端口>` 或点击电脑端 **「手机打开」** | 仅需首次开启 USB 调试；不走网络、飞行模式可用 |
| **HarmonyOS**（2 / 3 / 4 & 5 / 6 / 7） | **HDC + ADB 双引擎自动适配** | `http://127.0.0.1:<端口>` 或点击电脑端 **「手机打开」** | 兼容全代鸿蒙系统，无需安装手机 App |
| **iPhone / iPad**（iOS / iPadOS） | **iOS USB 网卡直连**（`Apple Mobile Device Ethernet`） | 手机相机扫码，**Safari** 直接打开 USB 网卡地址 | 电脑需安装官方 **Apple 设备 / iTunes** 驱动，手机开启个人热点后全程走 USB 线 |
| **任意手机免开开发者模式** | **USB 共享网卡**（`RNDIS` / `USB NCM`） | 手机相机扫码直接打开 | 手机开启「USB 网络共享」即可，无需开启 USB 调试 |

> **隐私与安全边界**：
> - 纯本地运行，**零云端、零账号、零遥测**，绝不修改或干扰你的系统代理与网络配置。
> - 默认仅绑定 `127.0.0.1` 回环地址；当且仅当检测到 iPhone 或手机 USB 网卡时，才**定向绑定该 USB 网卡私有 IP**，绝不监听 `0.0.0.0`，不会向公共 Wi-Fi 暴露任何文件。

---

## 核心特性

### 1. 无感跨端中转体验
- **自动识别端口，免核对免重启**：默认优先使用 `18899`，若被其他程序占用则自动无缝切换至空闲端口，并通过反向隧道保持手机书签地址可用；也可在偏好设置中修改端口并即时生效。
- **一键在手机打开 + 实时离线二维码**：Android / HarmonyOS 插线后点电脑端 **「手机打开」** 直接唤起手机浏览器；iPhone / 多设备模式自动生成对应 USB 地址的离线二维码，手机相机一扫即开。
- **全窗口拖放 + 重复去重刷新**：文件或整文件夹直接拖入窗口即亮起液态玻璃蒙层，松手实时推送至手机；重复拖入同一文件自动刷新大小并置顶为「待取」。
- **电脑端全类型原生剪贴板复制**：中转站任意条目均支持一键 **「复制」**——文件/文件夹写入 `CF_HDROP`（直接 `Ctrl+V` 贴入微信、QQ、桌面），图片同时写入 `CF_HDROP` + `CF_DIB`（既可当文件粘贴，也可直接贴入文档/聊天框）。
- **双向「通用剪贴板」**：手机发来的文字默认自动写入电脑剪贴板；开启「通用剪贴板」后，电脑任意位置 `Ctrl+C` 文字、截图或文件都会静默入站（带系统序列号防回环）。
- **Windows 系统集成（免管理员权限）**：关闭默认缩进右下角托盘（悬停动态显示连接状态）、右侧边缘 **352px 迷你悬浮槽**、开机静默自启、右键 **「发送到 → USB 快传」** 与 Windows 原生通知提醒。

### 2. 高速可靠传输与克制美学
- **大文件分片断点续传 + 并发队列**：手机端默认 4 MB 分片、单文件 3 并发、多文件排队传输，显示实时速率与剩余耗时 ETA，按偏移量写盘并校验 SHA-256，断线可一键续传并自动清理 7 天前陈旧分片。
- **整文件夹零拷贝流式 ZIP**：拖入整个文件夹不复制不占临时磁盘，手机端下载与多文件 **「打包带走」** 均采用 Store 模式实时流式打包。
- **Anthropic 编辑风 × 液态玻璃视觉**：暖纸 `#FAF9F5` / 亚麻 `#F0EEE6` / 陶土橙 `#D97757` 克制配色，零渐变色，内置 `Newsreader` + `Plus Jakarta Sans` + `JetBrains Mono` 离线字体并精心调优中英混排排版。

---

## 快速开始

### 1. 下载成品
前往本仓库 **[Releases 页面](https://github.com/linz9178/kuaichuan/releases)** 下载最新版本：
- **`kuaichuan-v1.4.0-windows-amd64-bundle.zip`（推荐）**：包含 `kuaichuan.exe` + Google 官方签名 `adb.exe` 与 WinUSB 运行库，解压即用，Android / HarmonyOS / iPhone 全开箱支持。
- **`kuaichuan-v1.4.0-windows-amd64.exe`**：单文件绿色版，适合 iPhone / USB 网卡直连或已装有 `adb` / `hdc` 的用户。

### 2. 连接你的手机（按系统三选一）

#### Android / HarmonyOS（推荐，纯有线零防火墙）
1. 首次在手机开启 **开发者选项 → USB 调试**，插线时勾选「始终允许」。
2. 打开电脑端 `kuaichuan.exe`，待左侧显示 **「已连接」** 后，直接点 **「手机打开」** 或点击 **「扫码连接」**。
3. 在手机浏览器菜单选择 **「添加到主屏幕 / 添加至桌面」**，以后插线点图标即可秒开。

#### iPhone / iPad（纯 USB 线 + Safari，免装 iOS App）
1. 首次在 Windows 微软商店安装官方 **Apple 设备（Apple Devices）** 或 iTunes（提供 `Apple Mobile Device Ethernet` 驱动）。
2. 用 USB 数据线连接 iPhone 与电脑并在手机上点 **「信任此电脑」**，打开手机 **设置 → 个人热点 → 允许其他人加入**。
3. 电脑端会自动检测到 iPhone USB 网卡并更新二维码（首次弹出 Windows 防火墙提示请点 **「允许访问」**）。
4. 用 iPhone 相机扫码，点顶部 Safari 横幅即可直接打开并高速传文件；可点 Safari 底部 **「分享 → 添加到主屏幕」** 方便下次使用。

#### 不想开「USB 调试」的 Android / 鸿蒙手机
1. 插上 USB 数据线，在手机开启 **设置 → 热点与共享 → USB 网络共享**。
2. 电脑端自动识别 `RNDIS / USB NCM` 网卡并生成二维码，手机扫码即开。

---

## 本地开发与编译

环境要求：Go 1.22+（纯 Go 构建，`CGO_ENABLED=0`，Windows 原生 WebView2，无需 gcc / Node.js）。

```powershell
# 运行全部单元测试与集成测试
$env:CGO_ENABLED="0"
go vet ./...
go test -count=1 -v ./...

# 自动更新资源图标/版本信息、跑测试并构建独立桌面成品（dist\kuaichuan.exe）
.\scripts\build.ps1
```

---

## 项目结构

```text
.
├── main.go                     # Wails v2 单实例桌面入口
├── LICENSE                     # MIT 开源协议
├── winres/                     # Windows EXE 图标、PerMonitorV2 清单与版本信息
├── internal/
│   ├── clipboard/              # 纯 Go Win32 剪贴板监听与 CF_UNICODETEXT / CF_HDROP / CF_DIB 双向读写
│   ├── config/                 # 自动端口配置持久化与统一版本号
│   ├── hdc/                    # HDC + ADB + iOS/USB-Net 三引擎发现、跨端口映射与一键唤醒浏览器
│   ├── store/                  # 中转篮子、去重、分片断点续传、流式/批量 ZIP、过期分片清理
│   ├── server/                 # 自动空闲端口回环服务 + USB 网卡定向动态监听 + WebSocket 实时推送
│   └── desktop/                # Wails 桌面绑定、Win32 托盘、ShellExecute 打开、动态二维码、SendTo/Toast
├── web/
│   ├── embed.go                # 静态资源、离线字体与托盘图标内嵌
│   ├── fonts/                  # 离线 WOFF2 字体（Newsreader / Plus Jakarta Sans / JetBrains Mono）
│   ├── desktop/                # 电脑桌面端界面（含迷你悬浮槽与三平台连接指南）
│   └── mobile/                 # 手机浏览器 PWA 界面（兼容 Android / HarmonyOS / iOS Safari）
└── scripts/
    └── build.ps1               # 测试与 Windows 无黑框发布构建脚本
```

---

## 开源协议

本项目基于 [MIT License](LICENSE) 开源，欢迎 Star、提 Issue 与 PR。
