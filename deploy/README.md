# 部署（deploy/）

项目根 `/root/.nodeferry`（即 `$HOME/.nodeferry`）。本目录：`systemd/` 两个单元 +
`hub-install.sh`、`agent-install.sh`、`agent-ctl.sh`。主流程见 [runbook](../docs/runbook.md)。

子目录 `bin/ pki/ state/ tools/ tools/logs/ logs/ kubeconfig/ enroll-tokens/` 由脚本自动创建，
`agent-ctl.sh doctor` 会核对存在性与权限。

## 执行机

```bash
sh install.sh install                                       # 二进制（仓库根的 install.sh）
sh deploy/hub-install.sh install                            # 目录 + 单元 + enable
BIN=/root/.nodeferry/bin/nodeferry
$BIN config init /root/.kube/maas.yaml /root/.kube/mlops.yaml   # 写 nodeferry.yaml 的 clusters + 登记 kubeconfig/
vi /root/.nodeferry/nodeferry.yaml        # listen.address 填节点能连到的 IP；identity.enrolled 填节点 machine-id
$BIN config check --role hub
$BIN ca init                              # 服务端证书 SAN 取 listen.address，所以必须先填上面的 IP
systemctl start nodeferry-hub
$BIN hub token issue --machine-id <节点 machine-id>   # 给节点发一次性凭据
```

## 节点

先把二进制、`install.sh`、`deploy/` 和执行机给的 `<machine-id>.yaml` 送到节点：

```bash
sh install.sh install
cp <machine-id>.yaml /root/.nodeferry/enroll.yaml && chmod 600 /root/.nodeferry/enroll.yaml
sh deploy/agent-install.sh install                          # 目录 + agent.yaml + 单元 + 启动 + 接入自检
sh deploy/agent-ctl.sh doctor                               # 体检：目录、配置、接入、服务
rm -f /root/.nodeferry/enroll.yaml                          # 入网成功后一次性凭据已失效，删掉即可
```

## 日常命令

| 命令 | 用途 |
| --- | --- |
| `sh deploy/agent-ctl.sh doctor` | 体检（只读），有问题退出码 1 |
| `sh deploy/agent-ctl.sh status` / `logs` / `restart` | 看状态 / 看日志 / 重启 |
| `sh deploy/hub-install.sh update` / `uninstall` | 执行机换版本 / 卸载 |
| `sh deploy/agent-install.sh update` / `uninstall` | 节点换版本 / 卸载 |

动作：`layout` 只铺目录，`install` 首次部署，`update` 换二进制与单元（配置、凭据不动），
`uninstall` 删单元（数据保留，`NODEFERRY_PURGE=1` 才清二进制与运行残留）。
脚本自带 `-h`，可覆盖的环境变量与退出码见 `-h`。

## 必须知道的四点

- 两个单元都以 root 跑，`Environment=HOME=/root` 不能删；换用户时 `HOME` 与单元里的路径一起改。
- `enroll.yaml` 是一次性凭据（0600），入网成功后即失效。
- agent 的停止上限是 600 秒：`systemctl stop` 会等手上的动作跑完，不要强杀。
- `/etc/kubernetes`、`/var/lib/kubelet`、`/etc/containerd`、`/etc/cni` 由动作按需修改，不要手工动。
