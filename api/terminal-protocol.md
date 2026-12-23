# Terminal WebSocket v1

本文件描述当前实现，不是功能愿景。端点为 `/ws/terminals/{terminalID}?offset=<十进制字节偏移>` 或 `/ws/terminals/{terminalID}?resume=1`（由后端 VT 屏幕状态原子生成快照并从对应偏移无缝续接）。

## 权限

握手在启用 `--auth` / `--remote` 时需要有效的浏览器会话 Cookie、完全匹配的 Host 与允许的 Origin；URL 不携带认证令牌。直开模式（未启用 `--auth`）允许无 `Origin` 的本机工具访问及同 `Host` 的浏览器访问（兼容 `127.0.0.1`、`localhost` 与同源反代），并拒绝跨站 `Origin`。终端属于创建它的登录会话。每个终端只允许一个写入连接，不会自动抢占别的窗口。

## 帧

| 方向 | 类型 | 内容 |
| --- | --- | --- |
| 服务端 → 浏览器 | 二进制 | `0x01` + 8 字节 unsigned big-endian **起始字节偏移** + 1–32768 字节原始终端输出 |
| 服务端 → 浏览器 | 二进制 | `0x03` + 8 字节 unsigned big-endian **快照对应偏移** + 后端 VT 屏幕快照原始 ANSI/VT 字节（仅 `?resume=1` 时在 `hello` 后发送一次；不含 OSC 52、OSC 7 或查询序列） |
| 浏览器 → 服务端 | 二进制 | `0x02` + 1–32768 字节输入；普通文本只 UTF-8 编码一次，xterm `onBinary` 按字节映射 |
| 服务端 → 浏览器 | JSON 文本 | `{"type":"hello","version":1,"offset":"0"}`（`?resume=1` 时附带 `"snapshot":true,"rows":24,"cols":80`） |
| 浏览器 → 服务端 | JSON 文本 | `{"type":"ack","offset":"<已解析字节末尾>"}` |
| 浏览器 → 服务端 | JSON 文本 | `{"type":"resize","rows":28,"cols":100}` |
| 服务端 → 浏览器 | JSON 文本 | `{"type":"state","status":"exited","exitCode":0}`；status 可能为 exited、disconnected 或 closed。远端报告退出码时带 `exitCode`（0–255），被信号终止时带 `exitSignal`（如 `TERM`），连接丢失而无退出信息时两者都省略 |

偏移是原始输出 payload 的累计字节数，不包括 9 字节 envelope，不是字符数。JSON 中使用十进制字符串，浏览器使用 BigInt。UTF-8 字符及 ANSI 序列允许跨帧，交给同一个 xterm 解析器持续处理，不按消息独立解码。

## 流控与重连

- ACK 只能在 `xterm.write` 完成解析的回调中发送；服务端拒绝回退或超过发送水位的 ACK。
- 每个连接最多 256 KiB 未确认数据；已附着时每个终端最多 8 MiB 未确认缓存（满时阻塞上游读取）；默认最多 32 个并发终端（`--max-terminals 0` 表示不限制）。
- **后台常驻与无感裁剪**：默认 `--session-ttl 0`，关闭或刷新网页后会话**不会自动回收**（直到手动关闭、启用 `--auth`/`--remote` 后主动注销，或停止 `sshw` 服务）。无浏览器附着时不再阻塞上游读取，输出持续更新后端纯 Go VT 屏幕状态，超出 `--vt-scrollback`（默认 2000 行）的旧日志静默丢弃。
- **整页刷新 / 重开恢复**：前端打开 `/ws/terminals/{id}?resume=1`，服务端在同一锁下原子捕获 `0x03` VT 快照（主/备屏、颜色、光标与安全 DEC 模式）及精确偏移，再无缝衔接后续 `0x01` 实时字节流；回放期间抑制 OSC 52，防止意外覆盖剪贴板。
- 已丢弃的 offset、未来 offset、其他登录的 terminalID、重复附着均拒绝。返回 HTTP 错误时浏览器可能只得到通用的 WebSocket 失败，不把它误称为 SSH 已重建。
- 15 秒发送一次 ping，5 秒无 pong 结束浏览器通道；SSH 另有 keepalive 与输入写入超时。
- 锁定/注销/过期会取消在途请求并结束该登录会话的终端。应用退出回收所有会话。

## 输入与副作用

快捷键在 IME composition 时让行。浏览器中超过 1 MiB 的单次输入/待发送队列不接受；断线时不缓存新命令。远端未开启 bracketed paste 模式时，多行粘贴会先弹窗确认再使用 xterm 的 paste 路径。OSC 52 仅支持受控写入剪贴板（目标限空、`c` 或 `p`，拒绝 `?` 读取、清空、非法 base64 及超过 1 MiB 的内容）；外链只允许 HTTP/HTTPS，隔离 opener。

OSC 7 只提供远端目录**候选提示**：校验 file URI、主机与路径，排除认证信息、查询、fragment 与 NUL。不会将它解释成本机路径。上传仍需要确认明确目录。

## 命令片段与广播

片段“插入/执行”和多主机广播都由浏览器通过**各终端自己的这条写入连接**发送一次 `0x02` 输入帧，不新增服务端写入通道，也不绕过“一终端一写入方”。广播逐个目标发送整条命令（不是逐键），只报告“已发送 / 未发送（连接未就绪）”；不会排队、重试或在重连后补发。应用无法判断远端 shell 是否处于提示符、密码输入或全屏程序中，这由用户在预览中确认。
