# legacy：nodeferry 之前的 bash 实现（冻结对照版）

这里的脚本是 **V0.1 之前的唯一实现**，现已由 Go 二进制 `nodeferry` 取代。
保留它们只为三件事：**对照**（同一动作在两边的行为是否一致）、**取证**（历史作业的原始日志与语义）、
**应急**（控制面上暂时没有二进制时仍可用）。**不要再修改这些文件**：任何改动都会与
`nodeferry` 内嵌并下发到节点的同一份脚本产生漂移。

## 组成

| 文件 | 作用 |
| --- | --- |
| `mc01-node-join.sh` | 节点侧动作：`check / prepare / snapshot / detach / join / verify / rollback` |
| `mc01-join-admin.sh` | 控制面侧动作：渲染 nginx 代理、签发 token、清理、watch、verify |
| `mc01-node-move.sh` | 跨集群平移编排（8 步流程的 bash 版） |
| `mc01-node-audit.sh` | 只读巡检 |
| `mc01-node-switch.sh` | 早期"双身份快切"方案（A″），**未投产**，仅留档 |
| `mc01-clusters.conf` | 集群注册表（bash 版，键值格式） |
| `systemd/` | 巡检定时器单元 |
| `BASH-TOOLCHAIN.md` / `NODE-MOVE-SUMMARY.md` | bash 版的完整文档与实测总结（原文，未改一字） |

## 对照：bash → nodeferry

| bash | nodeferry |
| --- | --- |
| `mc01-clusters.conf`（键值） | `nodeferry.yaml` 的 `clusters:`（YAML + schema 校验） |
| `mc01-node-move.sh <node> <from> <to>` | `nodeferry move --node <node> --from <from> --to <to>` |
| `mc01-node-join.sh join`（单机接入） | `nodeferry join --node <node> --to <集群>` |
| `mc01-node-audit.sh` | `nodeferry audit`（7 类规则、`--json`） |
| `RESUME_JOB=<id> mc01-node-move.sh resume` | `nodeferry move resume [--job <id>]` |
| `mc01-node-join.sh rollback <snapshot>` | `nodeferry move rollback` |
| `mc01-join-admin.sh token` | `move`/`join` 的 `target-prep` 步骤 |
| `mc01-join-admin.sh push-config` | `target-prep` 按需推送（只推差异，不静默覆盖） |
| `mc01-join-admin.sh render_nginx_*` | `render-proxy` 步骤（Go 内渲染，与 bash 输出逐字节对齐） |
| `mc01-join-admin.sh cleanup` | `source-cleanup` 步骤（client-go 删 Node/CiliumNode/CSR） |
| `kubectl` + jsonpath | `client-go` 类型化访问（不再有引号二次解析、PATH 依赖） |

> legacy 里的 `mc01-node-move.sh` / `mc01-join-admin.sh` / `mc01-node-audit.sh` 自身仍写着
> `StrictHostKeyChecking=no`（历史实现，已冻结不再修改）。**新流程一律用 `nodeferry`**，
> 它默认严格校验，未知主机必须先用 `ssh scan` 记录。

## 关键差异（换成 Go 的原因）

| 维度 | bash | nodeferry |
| --- | --- | --- |
| 判据 | 取不到值时变量为空，`空 == 空` 会**假通过** | 取不到值 = FAIL（并有单测锁定） |
| 集群身份 | 靠脚本里的 CA 指纹字符串比对 | 注册表为唯一来源 + Go 内解析证书算指纹 |
| 中断恢复 | 靠 `RESUME_JOB` 变量与人工判断第几步 | 作业台账 `jobs/<id>/job.json` + 锁 + `resume` |
| 主机密钥 | 第二跳曾用 `StrictHostKeyChecking=no`（等于不校验） | 端侧默认严格校验；节点脚本第二跳已收紧为 `accept-new` + 显式 known_hosts |
| 凭据 | 控制面遗留 `join-env-*.sh`（实测两套集群各 1 处） | 用完即删，并新增 `cp-hygiene` 巡检规则 |
| 参数拼接 | `$*` 拼命令行，jsonpath 引号会被远程 shell 吃掉 | 逐参引用 + 类型化 API |

## 一致性锚点

`nodeferry` 内嵌（`internal/move/scripts/`）并在运行时按哈希校验下发到节点的那一份，
**与这里的 `mc01-node-join.sh` 只差一处安全收紧**：节点 → 控制面的第二跳由
`StrictHostKeyChecking=no` 改为 `accept-new` 并显式固定 known_hosts，
另外在调用前确保 `/root/.ssh` 存在。除此之外逐字节相同。

```bash
# 应当只看到 SSH_OPTS 与 ssh_master 两处差异
diff legacy/mc01-node-join.sh internal/move/scripts/mc01-node-join.sh
shasum -a 256 legacy/mc01-node-join.sh internal/move/scripts/mc01-node-join.sh
# legacy  96321dbd153f2009821b1e7f04b030d4b089303d234bbe18dc6d73a0b403ffd3
# 内嵌    7ecfc04846b4787edd416748e6eecdac036924a537e18ec11fff218bb2aa7a16
```

> 节点上已部署的 `/root/tools/mc01-node-join.sh` 是旧版（`96321dbd…`）；`nodeferry` 每次执行
> 都会按 sha256 比对并在需要时下发它自己内嵌的那一份，因此安全收紧会自动生效，无需手工分发。
