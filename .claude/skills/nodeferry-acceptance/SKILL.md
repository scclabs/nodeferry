---
name: nodeferry-acceptance
description: 在执行机 192.168.3.21（mn-192-168-3-21）上对 nodeferry 跑全流程真机验收（P0 清零 → P1 部署 → P2 升级 → P3–P10 判据 → 复位与报告）。当用户要求"全流程测试 / 真机验收 / 从零测试 / 升级验收 / 跑 acceptance / 按 procedure 执行"时使用。全程由 AI Agent 自动执行，不换机器。
---

# nodeferry 全流程真机验收

本 skill 是 [docs/acceptance/procedure.md](../../../docs/acceptance/procedure.md) 的执行规程。
**阶段、判据、约定以该文档为唯一来源**；本文件只规定执行方式、顺序与检查点。文档与本文件冲突时，以文档为准，并停下来告诉用户。

支持的模型：DeepSeek 系列与当前使用的模型，本流程对模型无特殊依赖，行为规则相同。

## 0. 硬规则（任何情况都不能违反）

1. **所有命令经 SSH 在执行机上执行**：`ssh -n root@192.168.3.21 '<命令>'`。禁止在本机（发起方）替执行机判断或执行任何验收动作。
2. **身份校验在远端完成**，输出必须是 `IDENTITY_OK`，否则整轮停止，不换机器继续：
   ```sh
   ssh -n root@192.168.3.21 '[ "$(hostname)" = "mn-192-168-3-21" ] && ip -4 -o addr show | grep -q "inet 192\.168\.3\.21/" && echo IDENTITY_OK || { echo "执行机身份不符，停止"; exit 1; }'
   ```
   每次执行任何阶段前都要做。
3. **节点清单固定为默认 5 台**：`cn-192-168-3-50` … `-54`（`run.sh` 默认值），除非用户明确改动。
4. **版本必须是当前源码重新编译的产物**，禁止复用旧 `bin/` 产物或旧 `.sha256`。
5. **先 dry-run 再真跑**：`--dry-run` 通过后才加 `--confirm` 执行。
6. **一台失败不停**：脚本跑完整阶段，最后看 `REPORT.md`。记录只写"过/不过/未跑"，不写推测。
7. 改手册时只改 `docs/acceptance/procedure.md`；本 skill 不复制判据。

## 1. 路径选择

- **从零路径**：用户说"从零 / 从零开始 / 从零测试"。入口 P1a，直接用待测版部署。
- **升级路径（默认）**：用户没指定时用这条。需要上一发布版二进制 `inputs/prev/nodeferry`。

用户没有明确说明时，**先问清楚**，不要自行假设。

## 2. 构建待测版（本地，发起方）

本地仓库根目录执行。构建只在发起方做，产物再上传。

```sh
export GOCACHE="$(mktemp -d)/gocache"   # 沙箱中 ~/Library/Caches 不可写，必须指向可写目录
make build-linux-amd64
```

- 报 `operation not permitted` 写缓存的错误时，就是 GOCACHE 问题，按上面设置后重跑。
- `go: writing stat cache ... operation not permitted` 只是警告，不影响产物；以 `make` 的退出码为准（应为 0）。
- **重新生成 `.sha256`**（旧文件已过期）：
  ```sh
  cd bin && shasum -a 256 nodeferry-linux-amd64 | sed 's#  .*#  nodeferry-linux-amd64#' > nodeferry-linux-amd64.sha256 && cd ..
  ```
- 记录版本信息：`strings bin/nodeferry-linux-amd64 | grep -E '^[0-9]+\.[0-9]+\.[0-9]+$'` 与 `git rev-parse --short HEAD`。工作区有未提交改动时版本带 `+dirty`，要在报告中注明。

## 3. 上传与同步（发起方 → 执行机）

```sh
scp -q bin/nodeferry-linux-amd64 bin/nodeferry-linux-amd64.sha256 root@192.168.3.21:/root/nodeferry-acceptance/inputs/
scp -q tools/acceptance/run.sh root@192.168.3.21:/root/nodeferry-acceptance/run.sh.new
ssh -n root@192.168.3.21 'cd /root/nodeferry-acceptance && cp run.sh run.sh.pre-$(date +%Y%m%d%H%M).bak 2>/dev/null; mv run.sh.new run.sh && chmod +x run.sh'
```

然后远端校验（注意 `.sha256` 里记的是相对文件名，必须在 `inputs/` 目录内校验）：

```sh
ssh -n root@192.168.3.21 'cd /root/nodeferry-acceptance/inputs && sha256sum -c nodeferry-linux-amd64.sha256 && ./nodeferry-linux-amd64 version'
```

校验失败或版本号不对，停止。

## 4. 执行前检查（远端，只读）

按文档 §4 "前置检查"，经 SSH 执行。期望：crontab、timer 无输出；hub 单元与 agent 单元的存在情况记入报告。

若执行机上已有 `nodeferry hub serve` 在运行，这是正常的，P0 会清掉它。**但要先向用户确认它不是其他人在用的生产 hub**（如果用户没说明，就停下来问）。

## 5. dry-run

```sh
ssh -n root@192.168.3.21 'cd /root/nodeferry-acceptance && sh run.sh all --path zero --run-id <RUN_ID> --new-binary /root/nodeferry-acceptance/inputs/nodeferry-linux-amd64 --dry-run --confirm'
```

升级路径把 `--path zero` 换成 `--path upgrade --prev-binary /root/nodeferry-acceptance/inputs/prev/nodeferry`。

dry-run 中 P9、P6 出现 `[FAIL]` 是正常的（没有真实搬运结果就没有可比对对象），不是故障。以真跑结果为准。

## 6. 真跑（后台）

`RUN_ID` 形如 `<UTC 时间>-v<版本>-zero`（或 `-upgrade`）。

```sh
ssh -n root@192.168.3.21 'mkdir -p /root/nodeferry-acceptance/logs && cd /root/nodeferry-acceptance && setsid sh -c "sh run.sh all --path zero --run-id <RUN_ID> --new-binary /root/nodeferry-acceptance/inputs/nodeferry-linux-amd64 --confirm" > logs/acc-<RUN_ID>.log 2>&1 </dev/null & echo launched'
```

- **必须用 `ssh -n` + `setsid` + `</dev/null`**。不加的话 SSH 会话会一直挂着直到超时（已踩过）。
- 启动后用 `pgrep -af "run.sh all"` 确认进程存在。
- 全流程约 10 分钟以上，用 `sleep` 轮询进度，不要频繁轮询。进度看日志：`grep -E "^===|FAIL|不过|未判定|仅记录" logs/acc-<RUN_ID>.log`。
- 结束标志：进程消失，且日志出现 `=== summary ===` 与 `brief: .../REPORT.md`。

## 7. 结果汇总

```sh
ssh -n root@192.168.3.21 'cat /root/nodeferry-acceptance/runs/<RUN_ID>/REPORT.md'
```

向用户报告：
- 总数：PASS / FAIL / 仅记录 / 未判定（以 `REPORT.md` 首行为准）。
- 每个 FAIL 项及其原因（引用证据文件名，如 `p6-0xx-*.out`）。
- 版本、commit、sha256、证据目录、日志路径。
- `仅记录` 项明确说明它们未判定。

不要把 FAIL 说成"产品缺陷"，除非证据确定指向产品；前置条件不满足应如实说明。

## 8. 已知坑（来自真实执行）

| 现象 | 原因 | 处理 |
| --- | --- | --- |
| 构建报 `operation not permitted` 写 Go 缓存 | 沙箱不允许写 `~/Library/Caches` | `export GOCACHE=$(mktemp -d)/gocache` |
| SSH 后台启动后超时 | 后台进程占住会话 | `ssh -n` + `setsid` + `</dev/null` |
| `sha256sum -c` 报 `FAILED open or read` | 在上级目录校验，相对路径找不到 | 进入 `inputs/` 目录再校验 |
| 执行机 `run.sh` 引用不存在的 `install.sh` | 执行机上是旧版脚本 | 每轮都同步当前仓库的 `run.sh` |
| P6 `nodes-vs-move-same-judgment` FAIL | mlops 没有"不能搬"的候选，比对无对象 | 属前置条件不满足，如实报告，不改判据 |
| P10 归属与基线不同 | P6 的 `--force-cooling` 会把机器搬回 | 以 P10 三方一致为准，文档 P10 说明与脚本有出入，需向用户确认 |

## 9. 不做的事

- 不做"窗口内中断 cutover"、断连补删、`uninstall` 撤名单这类 `仅记录` 项的破坏性演练。
- 不换执行机，不在其他机器上跑。
- 不改节点清单，不跳过身份校验。
