# KardFi

**Cross-platform desktop & Android VoWiFi (Wi-Fi Calling), SMS & eSIM client for smart card readers.**  
跨平台（macOS / Windows / Linux / Android）全端 VoWiFi 激活、短信收发与 eSIM 管理工具——开箱即用，无需 Docker，无需 Linux 软路由，无需 Root。

---

## ✨ Features / 核心特性

- **True Cross-Platform Native PC/SC & Android OTG / OMAPI（原生全平台读卡，零外部运行时依赖）**
  - **macOS**：原生调用系统 `PCSC.framework`
  - **Windows**：纯 Go 零 CGO 动态加载 `winscard.dll`（支持交叉编译 `.exe`）
  - **Linux**：原生调用 `libpcsclite`（配合 `pcscd`）
  - **Android (APK, 无需 Root)**：内嵌独立 `ForegroundService` + 双架构 Go 原生核心，内置 **USB-C OTG CCID 读卡器驱动**与 **Android OMAPI 机内卡槽访问**、原生高优先级验证码推送与一键复制、完整移动 WebView 控制台。
  - 兼容主流 USB CCID / PC/SC 读卡器（三体 SCR Prime、ACS ACR38U、Alcor Link、HID OmniKey 等），支持多读卡器切换与一键释放。
- **All-Carrier Userspace VoWiFi Engine（用户态全运营商 VoWiFi 引擎）**
  - 内置 **676 份全球运营商 YAML 配置 + 35 套深度调优模板**（覆盖 Vodafone UK / VOXI、Three UK、giffgaff、3HK、AT&T、T-Mobile、Vodafone DE/AU 等），按 SIM 卡 MCC/MNC/GID1 自动匹配。
  - 纯用户态 IKEv2 / EAP-AKA / IPsec ESP + gVisor TCP/IP + IMS SIP，**无需修改系统路由或内核 XFRM**。
- **Built-in Wi-Fi Calling Activation Wizard & GSMA TS.43 E911（激活向导 + TS.43 E911 WebSheet）**
  - 自动识别 SIM 卡 ICCID / IMSI / PLMN / SMSC / 目标 ePDG 网关与运营商内置 TS.43 Entitlement 地址。
  - **一键网络体检**：检测 HTTP 出口国家/ISP、STUN UDP 穿透出口 IP、系统 DNS（含 Fake-IP 检测）与 DoH 真实 ePDG IP，精准定位连不上的原因。
  - **内置 GSMA TS.43 EAP-AKA 与 E911 WebSheet 激活**：直接通过 USB 读卡器与运营商 Entitlement 服务器完成 SIM 卡 EAP-AKA 鉴权、查询 `EntitlementStatus` / `AddrStatus` / `TC_Status`，并一键以 POST 方式拉起运营商官方 E911 地址登记页面（适用美卡 T-Mobile / Tello / Ultra / AT&T 等）。
  - 支持全局 TUN 代理或**单卡独立 SOCKS5 代理**，并内置英国官方免费短号测试（`85075 -> INFO` / `97888 -> CALLING`）。
- **Modern Multi-Language Local Web GUI（现代多语言本地 Web 界面）**
  - 内置 **4 种完整界面语言**（**简体中文 / 繁體中文 / English / 日本語**），彻底告别中英混杂，支持顶部一键实时切换、浏览器语言自动识别与配置持久化。
  - 按 **ICCID 分卡隔离** 保存配置与历史短信，换卡或切 eSIM 自动切换对应收件箱。
  - 自动合并长短信分片、**自动识别 OTP 验证码并提供一键复制**、Webhook 转发（可对接 Telegram / 企业微信等）。
  - **原生系统推送通知 + iPhone 同步一键复制 / 原生自动填充**：
    - 收到新短信（长短信自动合并完成）时，即使关闭浏览器也能弹出 **macOS / Windows / Linux 原生系统通知**，并自动将提取出的纯验证码写入系统剪贴板（通过 **macOS 通用剪贴板** 自动同步至 iPhone）。
    - **Bark iPhone 推送**：配置 Bark 地址后自动携带 `copy=<纯验证码>&autoCopy=1&level=timeSensitive` 推送，iPhone 锁屏秒达、点击通知自动复制纯验证码。
    - **iOS 原生键盘「来自“邮件”」一键自动填充**：内置纯 Go SMTP（提供 iCloud / Gmail / QQ / 163 一键预设），按 Apple OTP 自动填充规范推送至 `@icloud.com` / Gmail，在 iPhone 输入验证码时键盘上方直接弹出 `来自“邮件”` 一键填入（与本机收到短信体验一致）。
    - 可选 **macOS 信息（iMessage）转发** 与一键「发送测试通知」通道诊断。
  - **纯 Go 二维码一键识别与自动填充（`⌘V` / `Ctrl+V` 截图粘贴、全局拖拽、选择图片）**：内置零 CGO 纯 Go 二维码引擎，直接截图粘贴或拖入网页即可自动识别 **`SMSTO:` / `sms:` 短信验证二维码**（如 Google 注册验证短信，自动切到发短信页并填好号码与正文）、**`LPA:1$...` eSIM 激活二维码**（自动切到 eSIM 写卡页并填好激活码，实测兼容带彩色中心 Logo 的运营商二维码）以及 **`tel:` 电话二维码**（自动填好拨号盘）。
- **VoWiFi Voice Calls, Auto-Recording & Speech-to-Text（VoWiFi 实时语音通话、自动录音与离线语音转文字）**
  - 接通 `mobilecore` 语音 PCM/RTP 通道：内置**纯 Go 零 CGO 的 G.711 PCMA 与 AMR-NB（RFC 4867）语音编解码器**（macOS / Windows / Linux 全平台免 C 库依赖，兼容 DITO / Smart / VOXI / giffgaff / O2 / EE 等纯 4G/5G IMS 运营商）；支持全局来电横幅、桌面通知与铃声、一键接听/拒接/挂断、DTMF 拨号盘、主动拨号及浏览器扬声器实时播放与可选麦克风上行。
  - **自动 WAV 录音**：每次通话均自动保存本地 `data/calls/*.wav`，可在网页内反复回放或下载。
  - **语音识别转文字（STT）+ 自动提取语音验证码**：支持本地离线 `whisper.cpp`（`whisper-cli` + `ggml-base.bin`，Apple Silicon Metal GPU 亚秒级转写）以及任意 OpenAI 兼容语音 API（Groq / 硅基流动 / OpenAI / 自建 Whisper），自动将英文/中文语音播报转为文字并提取数字验证码一键复制。
  - **USSD over IMS（USSI，3GPP TS 24.390）交互菜单**：支持在网页端直接发送 `*123#` 等 USSD 代码并进行多步菜单回复（查询余额、订购套餐、保号等），实测兼容 Smart 菲律宾等华为 ATS / 3GPP USSI 运营商。
- **Built-in Pure-Go eSIM Profile Switch & Download（内置纯 Go eSIM 切卡与写卡，零外部 `lpac` 依赖）**
  - 内嵌纯 Go GSMA SGP.22 LPA 引擎（基于 `euicc-go`），直接在 Android（OMAPI 机内卡槽与 USB-C OTG 读卡器）以及 macOS / Windows / Linux 桌面读卡器上列出 Profile、一键切卡（自动释放并重连 VoWiFi）及解析 `LPA:1$...` 下载写入，无需安装外部 `lpac` CLI；同时仍保留可选自定义外部 `lpac` 路径支持。
- **Native AI Agent MCP Server（原生内置 MCP 智能体操作接口）**
  - 单文件直接支持 **Stdio (`kardfi --mcp`)** 与 **Streamable HTTP (`http://127.0.0.1:8765/mcp`)** 双传输协议（兼容 MCP `2025-03-26`），可直接接入 Antigravity、Claude Desktop、Cursor、Gemini CLI 等 AI 智能体。
  - 内置 **21 个工具 + 3 个状态资源**：查状态/读卡器、连接/断开 VoWiFi、一键网络体检、收发短信、**`kardfi_wait_for_otp` 阻塞等待新验证码**、**`kardfi_decode_qr` 识别本地二维码图片（`SMSTO:` / `LPA:` / `tel:`）**、拨打/接听/DTMF/自动转写语音验证码、交互操作 USSD (`*123#`)、切换 eSIM 与 TS.43 E911 检测，且与网页端共享同一读卡器会话零冲突。

---

## 🚀 Quick Start / 快速开始

### 1. Download & Run / 下载即用（推荐）
前往 [GitHub Releases](https://github.com/takinoboru/KardFi/releases/latest) 下载对应系统的压缩包：
- **macOS (Apple Silicon M1–M4)**：`KardFi-macOS-AppleSilicon.zip` → 解压后双击 **`KardFi.app`**
- **macOS (Intel)**：`KardFi-macOS-Intel.zip` → 解压后双击 **`KardFi.app`**
  > macOS 首次打开若提示“无法验证开发者”，在终端执行 `xattr -cr /你的路径/KardFi.app` 或前往“系统设置 → 隐私与安全性 → 仍要打开”放行一次即可。
- **Windows (64-bit)**：`KardFi-Windows-x64.zip` → 解压后直接双击 **`KardFi.exe`**
- **Linux (x86_64)**：`KardFi-Linux-x64.tar.gz` → 解压后运行 `./kardfi`（需启动 `pcscd`）
- **Android (ARM64 / ARMv7)**：`KardFi-Android.apk` → 安装后打开即可使用（外接 USB-C OTG 读卡器无需 Root；机内 SIM 槽自动尝试 OMAPI）

启动后会自动在默认浏览器打开 `http://127.0.0.1:8765`（仅监听本机回环地址，不对外暴露）；点击网页右上角 **退出** 可随时关闭后台服务并释放 USB 读卡器。

### 2. CLI Flags / 启动参数
| Flag | Default | Description |
|---|---|---|
| `--addr` | `127.0.0.1:8765` | Web 服务监听地址 |
| `--data` | *(auto)* | 卡片配置与短信目录（若当前目录有 `./data` 则使用，否则存放在系统应用数据目录） |
| `--reader` | *(auto)* | 指定默认 PC/SC 读卡器名称 |
| `--proxy` | *(empty)* | 默认 SOCKS5 代理地址（如 `127.0.0.1:7897`） |
| `--auto-connect` | `true` | 启动时自动读取读卡器并连接 VoWiFi |
| `--open` | `true` | 启动后自动打开系统默认浏览器（后台无头模式可加 `--open=false`） |
| `--mcp` | `false` | 以 **MCP Stdio 服务端**模式运行，供 AI 智能体调用已启动的 KardFi 实例 |
| `--mcp-url` | `http://127.0.0.1:8765` | `--mcp` 模式连接的目标 KardFi HTTP 地址（也可通过 `KARDFI_URL` 环境变量指定） |
| `--apdu-bridge` | *(empty)* | Android 端本地 HTTP APDU / 通知桥接地址 |
| `--bridge-token` | *(empty)* | Android 本地桥接鉴权 Token |
| `--dns` | *(auto)* | 自定义逗号分隔 DNS 服务器（Android 无 `/etc/resolv.conf` 时自动启用） |

### 3. AI Agent / MCP Setup（接入 AI 智能体）
在 Antigravity（`~/.gemini/config/mcp_config.json`）、Claude Desktop 或 Cursor 中添加以下任一配置即可让 AI 直接操控 KardFi：

```json
{
  "mcpServers": {
    "kardfi": {
      "command": "/path/to/kardfi",
      "args": ["--mcp"]
    }
  }
}
```
或使用 Streamable HTTP 直连运行中的 KardFi：
```json
{
  "mcpServers": {
    "kardfi": {
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

---

## 🛠 Build from Source / 从源码编译

需要 **Go 1.26+**（Windows 交叉编译无需 CGO；macOS 需要 Xcode Command Line Tools；Linux 需要 `libpcsclite-dev`）。

```bash
# Build for current OS
make build

# Cross-compile Windows amd64 (.exe) from macOS/Linux (zero CGO!)
make build-windows
```

Linux 运行前请确保已安装并启动 `pcscd`：
```bash
sudo apt install pcscd libpcsclite-dev
sudo systemctl enable --now pcscd
```

---

## 🗺 Roadmap / 开源规划

- [x] macOS / Windows / Linux 原生 Go PC/SC 读卡器驱动（零 Python 依赖）
- [x] 676 份运营商配置自动识别 + 用户态 VoWiFi / IMS 双向短信
- [x] Wi-Fi Calling 激活向导（IP / STUN UDP / ePDG DNS 一键体检 + 单卡代理）
- [x] 多卡 ICCID 分组收件箱 + 长短信合并 + OTP 一键复制 + Webhook 推送
- [x] 集成 `lpac` 实现小白卡 eSIM 列表切换与写卡
- [x] **v0.2**: 接通 `mobilecore` 语音 PCM/RTP 接口，支持浏览器接听/拨打 VoWiFi 电话、DTMF 按键、自动 WAV 录音回放与本地离线/API 语音转文字（STT）
- [x] **v0.3**: 实现 3GPP TS 24.390 USSD over IMS（USSI），支持在桌面端交互操作 `*123#` 等运营商 USSD 菜单
- [x] **v0.4**: 内置 GSMA TS.43 Entitlement / E911 WebSheet 激活流程（支持美卡 T-Mobile / AT&T 等需要 E911 开通的运营商）+ 多语言界面完整适配（简体中文 / 繁體中文 / English / 日本語）+ 原生 AI 智能体 MCP 服务端（Stdio & Streamable HTTP）+ 纯 Go 二维码识别 + Mac/iPhone 系统推送同步
- [x] **v0.5**: **Android 客户端（`KardFi-Android.apk`）**：原生 USB-C OTG CCID 读卡器驱动 + OMAPI 机内卡槽支持 + 后台保活服务 + 安卓系统级验证码一键复制通知 + 内置纯 Go SGP.22 eSIM 管理引擎（无需外部 `lpac`；`v0.5.2` 修复 PC/SC 切卡 `refresh=false`、Fake-IP TUN 自动 DoH 解析真实 ePDG IP、SOCKS5 ePDG IP 锁定及 SOCKS5 STUN UDP 体检；`v0.5.3` 默认停用破坏性 SIP `OPTIONS` 心跳改用 NAT-T/TCP 保活 + 周期 `REGISTER` 刷新 + `DisableDPD` 唤醒防抖 + 外层无限自动重连看门狗，实现多运营商稳稳在线）
- [ ] **v0.6**: 桌面端系统托盘图标与原生安装包（macOS `.dmg` / Windows `.msi`）

---

## 📄 License & Acknowledgements / 协议与致谢

本项目基于 **MIT License** 开源，详见 [LICENSE](LICENSE) 与 [NOTICE.md](NOTICE.md)。

特别致谢以下开源项目（均保留原始 MIT 许可与署名）：
- [`NekokoLPA2 / mobilecore`](https://github.com/iebb/NekokoLPA2)（Proletarius VoWiFi Go 核心与运营商配置库）
- [`swu-go`](https://github.com/1239t/swu-go)（纯 Go IKEv2 / SWu-ePDG 实现）
- [`euicc-go`](https://github.com/damonto/euicc-go)（纯 Go GSMA SGP.22 eUICC LPA 引擎）
- [`lpac`](https://github.com/estkme-group/lpac)（开源 eUICC Local Profile Assistant）
