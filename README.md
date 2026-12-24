# SSH Workbench (`sshw`)

开箱即用的 Web SSH / SFTP 工作台。Go 单进程内嵌 React 19 / TypeScript / xterm.js / Monaco 界面，零运行时依赖，支持直接读取本机 `~/.ssh/config` 一键直连，命令行使用简短的 `sshw` 启动。

## 一键安装与升级

### macOS / Linux 一键安装（与升级）

```sh
curl -fsSL https://raw.githubusercontent.com/xxddccaa/ssh-workbench/main/install.sh | sh
```

已安装后，可随时直接升级到 GitHub 最新 Release：

```sh
sshw upgrade
```

### Windows

从 [GitHub Releases](https://github.com/xxddccaa/ssh-workbench/releases/latest) 下载 `sshw_*_windows_amd64.zip`，解压后直接运行 `sshw.exe`，或使用内置升级命令：

```powershell
.\sshw.exe upgrade
```

## 快速使用

```sh
# 本机启动（默认后台运行并自动打开浏览器，如 8622 被非 sshw 占用则自动顺延端口）
sshw

# 查看后台状态 / 停止后台服务 / 前台运行
sshw status
sshw stop
sshw --foreground

# 开机 / 登录后自动启动（macOS LaunchAgent、Linux systemd --user、Windows 登录启动项）
sshw autostart enable
sshw autostart status
sshw autostart disable

# 自启动时沿用 serve 参数，例如监听所有网卡
sshw autostart enable --listen 0.0.0.0:8622

# 局域网 / 服务器部署（监听所有网卡，HTTP 直接访问，不弹出登录拦截）
sshw --listen 0.0.0.0:8622

# 如需后台无浏览器启动
sshw --listen 0.0.0.0:8622 --no-browser

# 在本地终端中打开某个文本文件到浏览器 Monaco 编辑器
sshw edit ./app.conf
```

### 核心特性

- **开箱直连**：默认直接打开工作区，支持 `localhost`、`127.0.0.1`、局域网 IP 与反代 HTTP 直接访问。如需对外暴露并加密码/HTTPS，可按需启用 `--auth` 或 `--remote --origin https://... --tls-cert ... --tls-key ...`。
- **内置本地终端（macOS / Linux）**：支持在工作区直接新建并分屏使用本机默认 Shell（PTY）。
- **后台真常驻与刷新无损恢复**：
  - 默认 `--session-ttl 0`，关闭或刷新浏览器标签页**不会回收** SSH / 本地 PTY 会话（仅手动关闭、启用 `--auth`/`--remote` 注销或停止 `sshw` 时结束）。
  - 后端内置纯 Go 虚拟终端屏幕缓冲（`charm.land/cvt`，MIT），重开页面时通过二进制快照帧（`0x03`）还原主/备屏（如 `vim`/`agy`/`htop`）、颜色、光标及安全 DEC 模式，并无缝续接增量输出；超过 `--vt-scrollback`（默认 `2000` 行）的旧日志静默丢弃，无浏览器附着时不再阻塞远端输出。
  - 默认同时打开上限放宽至 `32`（支持 `--max-terminals 0` 无限制）。
- **完整兼容 Mac / Linux `~/.ssh/config`**：
  - 侧边栏与快速启动台自动列出 `~/.ssh/config` 主机（支持 `Include` 与外部软链接，如 OrbStack、Colima、dotfiles），点击即连。
  - 支持 `ProxyCommand`（如 `cloudflared`、`aws ssm`、`ssh -W`）与**多级 `ProxyJump`**（最多 4 级，自动防环）。
  - 按 OpenSSH 优先级自动匹配认证：配置私钥列表 → `~/.ssh/id_ed25519` / `id_ecdsa` / `id_rsa` → `SSH_AUTH_SOCK` agent → 密码 / MFA 交互提示。
  - 支持 `~/.ssh/known_hosts` 自动匹配与首次连接自动信任（TOFU），仅在密钥冲突时告警。
- **高效终端与工作区**：
  - 紧凑单行顶栏 + 可拖拽标签页 + 单屏 / 左右 / 上下 / 四宫格分屏 + **单格一键放大（Zoom，`Alt+Shift+Z`）**。
  - **统一命令面板（`Alt+Shift+Space`）**：快速切换会话、连接主机、插入命令片段与触发工作区操作。
  - **PWA 独立窗口 + 按键直通模式（`Alt+Shift+G`）**：支持安装为 Standalone 应用，安全上下文全屏下支持 `navigator.keyboard.lock()`；开启直通模式后屏蔽其余工作台快捷键，避免抢占 `agy` / Zellij / Neovim 按键。可在设置中开关「启动时默认直通」与 `macOS Option 作为 Meta`。
  - 原生 UTF-8 二进制流与输入法组合保护，不干扰中文/IME 输入。
  - 右侧 SFTP 文件面板默认收起、按需展开，支持目录树、拖拽上传文件夹、打包 zip 下载与内置 Monaco 编辑器。
  - **终端路径点击速览（Quick Peek）**：`⌘+点击`（macOS）/ `Ctrl+点击`（Win/Linux）终端输出中的文件或目录路径（支持 `OSC 8 file://`、软/硬折行拼接、剥离中文标点与 `:行号` 跳转），在**不影响主界面宽度**的浮层中预览（`.md` 自动渲染、代码带行号高亮、目录可直接浏览，`Esc` 秒关回到终端，支持一键转交文件面板 / 编辑器 / 下载）。
  - 支持 **VS Code 式远端端口自动发现 + 一键 `-L` 本地转发**（复用已有 SSH 连接，无需二次输入密码/MFA，本机端口被占用时自动顺延）、持久 `-L` 端口转发隧道、命令片段库与多主机整条命令广播、可选加密凭据库。

## 从源码构建与发版

开发与构建需要 Go 1.26+ 和 Node 24+（运行编译产物无需 Node）：

```sh
make install   # 安装前后端依赖
make run       # 构建并启动
make test      # 契约漂移检查、Go -race / vet、TypeScript 与 Vitest 单测
make e2e       # Playwright 浏览器端到端验收
make build     # 输出单可执行文件 bin/sshw
make dist      # 交叉编译 macOS/Linux/Windows 五平台归档与 SHA256SUMS
```

### GitHub Actions 自动编译与发布 Release

推送 `v*` 标签即可触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)，自动运行测试并交叉编译 `darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64` 产物及 `SHA256SUMS` 发布到 GitHub Releases：

```sh
git tag v0.3.0
git push origin v0.3.0
```
