# 契约：批次结束通知（`notify`）

> 本文定义批次结束后发给群机器人的通知：配置、触发规则、事件、投递与安全。
> 定时调度的告警命令 `schedule.notifyCmd` 是另一条独立通道（见[调度契约](contract-schedule.md) §6）。

## 1. 配置

写在执行机的 `nodeferry.yaml`，默认不配置（关闭），改动后重启 hub 生效：

```yaml
notify:
  channels:
    - type: wecom                              # 企业微信群机器人
      urlFile: ~/.nodeferry/notify-wecom.url   # 内容是完整 webhook 地址
    - type: feishu                             # 飞书自定义机器人
      urlFile: ~/.nodeferry/notify-feishu.url
      secretFile: ~/.nodeferry/notify-feishu.secret   # 启用"签名校验"时填
```

- `type` 取 `wecom` 或 `feishu`，每种至多一个。
- webhook 地址与签名密钥都是凭据，只从文件读取；文件权限须为 0600（仅属主可读）。
- 文件内容每次投递时读取：更换地址或密钥不需要重启 hub。
- 配置了通道而凭据文件缺失或权限过宽时，hub 拒绝启动，`config check` 会报出；运行中的 hub（含身份名单热加载）与其它命令不受影响。
- 飞书机器人若用"自定义关键词"安全设置，关键词填 `nodeferry`。
- hub 所在机器须能直接访问机器人地址。

用 `nodeferry notify test` 向每个通道发一条测试消息。它直接发送，不需要 hub 在运行，也不进重试队列；
全部送达退 0，任一失败或未配置通道退 1。

## 2. 触发

批次结束时发一条汇总。条件：

1. 批次动作同时包含 `join` 与 `verify`（完整搬运）；只读与单步排障批次不发。
2. 至少一台节点有变化（结局不是"无变化"）。

人工提交与定时调度提交都发。整批在受理时被拒绝或全部节点处于冷却期时没有批次，因此不发。

| 结局 | 判定 |
|---|---|
| 已切换 `switched` | 节点完成，且本批次的 `join` 与 `verify` 都成功 |
| 无变化 `unchanged` | 节点完成但本批次没有执行 `join`（本来就在目标集群） |
| 失败 `failed` | 节点失败 |
| 跳过 `skipped` | 节点被跳过（含受理时因冷却跳过的） |
| 结果未知 `unknown` | 其余情况 |

## 3. 消息

标题为"nodeferry 节点切换结束：源 → 目标"；正文含批次号、触发方式、时间、各结局台数和节点清单。
失败、未知、跳过的节点带原因首行（至多 200 字节），**原因文本会发到群里**。
超长时按"失败、未知、跳过、已切换"的顺序保留，末尾给出未列出的台数。
企业微信用 markdown（正文至多 4096 字节），飞书用富文本（请求体至多 20 KB）。

## 4. 投递

- 事件在批次对外显示结束之前写入 `~/.nodeferry/notify/<类型>/<事件ID>.json`（0600），由后台投递。
  通知的成败不改变批次结论。
- 送达判据：HTTP 2xx 且响应体 `errcode`（企业微信）或 `code`（飞书）为 0。
- 失败按 10 秒起步、翻倍、1 小时封顶退避（±20% 抖动）重试；hub 重启后继续。各通道相互独立。
- 24 小时仍未送达则放弃，移到 `~/.nodeferry/notify/failed/`，保留 7 天。
- 语义是至少一次：投递成功后 hub 在删除记录前中断，同一条会再发一次。
- 指标：`nodeferry_notify_pending{channel}`、`nodeferry_notify_failed{channel}`。

## 5. 限制

- hub 在批次进行中重启，该批次不发通知。
- 某台节点 `verify` 失败后单独补跑 `verify` 成功，不会补发"已切换"。
- 降级到不认识 `notify` 的旧版本前，须先删掉配置里的 `notify` 段（配置严格解析）。
