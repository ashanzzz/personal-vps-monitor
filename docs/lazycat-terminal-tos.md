# 懒猫云终端执行：首登服务条款自动确认

## 现象

新买的懒猫云实例第一次打开终端时，会先在 PTY 里打印：

```
====================== 服务条款确认 Required ======================
您需要同意 LazyCatCloud 服务条款才能继续使用本实例。
请输入 (Yes/No):
```

在此之前，任何自动化下发的命令都会被这行提示吃掉，API 表现为：

```
vps-hub /api/lazycat/terminal/exec http 500:
{"error":"实例 10919 尚未完成首次登录服务条款确认，请先在 WebShell 中输入 Yes 确认后再执行自动化指令"}
```

## 处理方式

`ExecTerminalCommandWithResult` 在吸收 MOTD 阶段就会检测该提示（匹配 `(Yes/No)`
或「服务条款 + yes」），命中后：

1. 向 PTY 写入 `Yes\r`（回车必须是 `\r`，`\n` 在部分终端不提交）；
2. 清空已匹配的横幅缓冲，重新进入静默等待（1.5s），让 shell 把首屏打完；
3. 照常下发原命令，返回值带 `tos_accepted: true`。

只有这一个交互提示会被自动应答，其它 stdin 一律不碰。确认结果由服务商侧持久化，
同一实例后续调用不会再触发。

## 开关

```
LAZYCAT_AUTO_ACCEPT_TOS=0   # 关闭自动确认，回到「报错让人工处理」
```

默认开启。关闭后错误信息里会明确标注是开关关闭导致。

## 为什么拨号要 30s + 重试

控制台 `dash.lazycat.wiki` 直连返回 403，必须走出口代理（实测 `:33000`）。
该代理仅建立连接就要 7s 左右，原来的 10s 握手预算在并发时会 `context deadline exceeded`。
现在：

- 单次握手预算 30s；
- 同一代理失败后重试 2 次（间隔 1.5s / 3s）；
- 整段拨号被 40s 的 `context.WithTimeout` 兜住，不会吃光 API 的 120s 预算。

## 验证

- 单测 `TestExecTerminalCommand_AutoAcceptsTOS` 起真实 WebSocket 模拟 PTY：
  先发横幅，客户端必须回 `Yes`，随后原命令的哨兵解析成功、`TOSAccepted=true`。
- `LAZYCAT_TERMINAL_WS_BASE` 可把上游指向测试桩，避免测试触达生产控制台。

实机回归（三台懒猫云实例）：

```
11433 0.1折 全球家宽 大杯02  exit=0  TOS_PROBE_OK
10919 HKG3大杯0.1折         exit=0  TOS_PROBE_OK
10674 HKG 0.1折             exit=0  TOS_PROBE_OK
```
