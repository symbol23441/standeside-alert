# 部署到服务器

v0.3.0 起只有一个程序 `alert`：写入、发送、管理和配置网页都在里面。发送方以部署用户的 systemd **用户级服务**常驻运行（默认每 3 秒检查一次新增告警），`alert install` 一条命令完成安装，`alert restart` 完成升级。

## 约定

- **部署用户**：通过 SSH 登录服务器的用户，下文的 `~` 指它的家目录。建议用普通用户；用 root 也能装。
- **程序位置**：任意固定目录，下文以 `~/alert` 为例。systemd 单元按安装时的绝对路径找程序，装好后不要挪动它。
- **配置目录**：程序旁边的 `config/`（即 `~/alert/config/`，也可用 `--config-dir` 或 `ALERT_CONFIG_DIR` 指到别处）。`alert install` 自动创建；迁移部署拷走整个目录即可。
- **告警文件**：`/var/log/alerts/alerts.ndjson`（可在 `settings.json` 的 `alerts_file` 改）。目录属于部署用户，权限 0755；文件权限 0666，本机任何用户都能追加，只有部署用户能删除或替换。
- 服务命令在非 Linux 主机上会拒绝执行，并提示改用前台方式（`alert` 或 `alert serve`）。

## 1. 服务器要求

Linux x86_64 或 aarch64；systemd 且有用户级 systemd（`systemctl --user`）；`/var/log`（或你指定的告警目录）在本地文件系统上（不能是 NFS/CIFS）。安装不需要外网，发送告警时需要能访问所用渠道。

检查（以部署用户直接 SSH 登录后执行，不要经 `su`/`sudo -u` 切换）：

```sh
whoami; uname -sm; systemctl --version | head -1
systemctl --user is-system-running      # running 或 degraded
df -T /var/log | tail -1
```

## 2. 获取程序

从 [Releases](https://github.com/symbol23441/standeside-alert/releases) 下载与服务器架构对应的 `alert` 可执行文件（x86_64 用 `linux-amd64`，aarch64 用 `linux-arm64`）。

或在自己的电脑上从源码构建（需要 Go 1.22+，在源码目录里执行）：

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o alert-linux-amd64 ./cmd/alert-dispatch
# aarch64 服务器把 GOARCH 换成 arm64
```

产物是静态链接的单个文件，服务器上没有任何运行时依赖。

## 3. 安装

在自己的电脑上执行（`<user>@<host>` 换成服务器）：

```sh
ssh <user>@<host> mkdir -p '~/alert'
scp alert-linux-amd64 <user>@<host>:'~/alert/alert'
ssh -t <user>@<host> '~/alert/alert install'
```

`alert install` 是幂等的，重复执行会校验已装好的内容、只替换程序自己的部分，配置和告警不受影响。它依次：

1. 确认程序能回答 `--version`（服务启动的就是这个程序）。
2. 创建并整体校验配置目录 `~/alert/config/`，打印实际路径。
3. 准备告警目录：已可写则跳过；不可写时先以当前用户建，不行再通过免密 sudo 建。sudo 不可用时停下，打印需要手工执行一次的命令，执行后重跑 `alert install` 即可。
4. 开启 linger（服务在无人登录时和开机后照常运行；同样只在需要时用 sudo）。
5. 写入用户级单元 `~/.config/systemd/user/alert.service`（`ExecStart` 是 `~/alert/alert serve --config-dir ~/alert/config`），reload、设置开机启动并立即启动。
6. 自检：确认服务进入 active，并探测网页是否在回答（网页端口被占用只是警告，发送照常）。成功时打印服务状态、实际配置目录、告警文件路径、网页地址和下一步。

需要 sudo 的只有第 3、4 步；全程不会有其他 root 操作。

## 4. 首次接入

按安装输出的提示，在自己的电脑上执行（用户名和主机名按输出替换）：

```sh
alert web <user>@<host>
```

它会用本机的 SSH 配置建立只绑定回环地址的端口转发（本机 8099 → 服务器 8099），自动打开浏览器；退出（Ctrl-C）时转发一并关闭。本机 8099 被占用时改用 `--port 9090`；远端网页不在 8099 时用 `--remote-port`；SSH 端口不是 22 时用 `--ssh-port`，例如：

```sh
alert web ubuntu@example.org --port 9090 --remote-port 8099 --ssh-port 2222
```

在打开的网页首页：

1. 在**通知渠道**里点「添加渠道」，选类型。例如未开启签名的飞书机器人，只填 Webhook 就能保存；测试可选，点了会用表单里的值真发一条。
2. 打开**接入指南**，它展示这台服务器实际的告警文件路径，并给出 Shell、Python、Java、Go、Node.js 的写入示例和复制按钮。
3. 按指南在服务器上写入一条告警，例如：

   ```sh
   ~/alert/alert emit backup_failed msg="rsync exit 23"
   ```

   对应的群里几秒内收到消息。全程无需修改文件、理解 systemd、配置规则或阅读完整手册。

服务未经配置即可启动：没有启用渠道时，首页会提示尚未接通通知，告警只留在告警文件里，游标照常前移，之后加的渠道不会补发旧告警。

## 5. 服务管理

六个命令管理同一个服务：

```sh
~/alert/alert status
~/alert/alert restart     # 升级程序后执行
~/alert/alert stop        # 停止；告警文件、游标和重试队列原样保留
~/alert/alert start
~/alert/alert uninstall   # 只删单元文件，配置和数据不动
```

`status` 的输出示例：

```
service: active, enabled at boot, linger on
program: alert v0.3.0 (alertwriter 1.0.0)
configuration: /home/ubuntu/alert/config
alerts file: /var/log/alerts/alerts.ndjson (12345 bytes, cursor at 12345)
web: http://127.0.0.1:8099
```

`cursor` 落后于文件字节数就是有待处理的积压；有告警在等重试时会多一行 `retry queue: N alert(s) waiting`。服务日志：

```sh
journalctl --user -u alert.service -n 50 --no-pager
```

## 6. 升级与从旧版本迁移

**v0.3.0 之间升级**：把新程序放到同一位置替换旧文件（服务的 `ExecStart` 是绝对路径，文件名不变即可），然后 `~/alert/alert restart`。游标、重试队列、聚合计数存在版本化的状态文件里，配置和运行数据全部保留。

**从 v0.2.x 或更早升级**（旧版是 `alert-dispatch` + 每分钟定时器 + env 文件）：程序结构变了，v0.3.0 不做自动迁移，按首次安装装好新版后：

- 旧配置目录里的 `rules.json`、`aggregates.json` 和 `templates/` 格式未变，直接拷进新配置目录即可继续用；渠道和运行参数（旧 env 文件里的 `ALERT_CHANNEL`、`ALERT_TZ` 等）需要在网页上重新添加。
- 旧版停掉：`systemctl --user disable --now alert-dispatch.timer`，并删除 `~/.config/systemd/user/` 下的 `alert-dispatch.service`、`alert-dispatch.timer`。
- 旧版的状态文件 `/var/log/alerts/.alert-dispatch.state`（无 `version` 字段）新版不识别：程序会拒绝启动并保护原文件，按报错提示把它移走归档即可。移走后游标从零开始，告警文件里已有的历史会被当作新告警重发一遍；不想重发，就在移走状态文件的同时把旧告警文件也归档（`mv alerts.ndjson alerts.ndjson.old`），写入方下次写入会自动新建文件。

## 7. 监控服务异常退出

`exit-alert@.service` 在被监控的服务失败时写一行 `"kind":"unit_failed"` 告警。单元文件在源码仓库的 `trigger/systemd-exit-alert/` 下（下文以 `<源码>` 指它的路径）。

**部署用户自己的用户级服务**：在其单元的 `[Unit]` 段加 `OnFailure=exit-alert@%n.service`，把 `exit-alert@.service` 拷到 `~/.config/systemd/user/` 后 `systemctl --user daemon-reload`。

**系统级服务**：系统级单元只能触发系统级单元，需要注册一份系统级副本：

```sh
mkdir -p ~/alert/generated
sed -e "s|%h|$HOME|g" -e '/SYSTEMCTL_SCOPE/d' \
    <源码>/exit-alert@.service \
    > ~/alert/generated/exit-alert@.service
sudo systemctl link ~/alert/generated/exit-alert@.service
sudo systemctl daemon-reload
```

再在该系统级服务的单元里加 `OnFailure=exit-alert@%n.service`。注意：系统级副本以 root 运行部署用户目录里的脚本，能登录部署用户的人借此能以 root 执行代码；`/home` 单独挂载时，开机早期的失败可能不会告警。升级后若 `exit-alert@.service` 有变化，重做这段命令。

配了 `Restart=` 的服务崩溃后先被重启，不进入失败状态；重启次数超过 `StartLimitBurst` 后才触发告警。`alert.service` 自己配了 `Restart=on-failure`，停止 3 秒后自动拉起。

## 8. 回滚与卸载

**回滚**：把旧版本程序放回同一位置，`~/alert/alert restart`。配置、告警文件、游标和重试队列不受影响。

**卸载**（配置目录里含凭据，删目录前确认是否保留）：

```sh
~/alert/alert uninstall        # 停止、取消开机启动、删除 alert.service 单元
rm -rf ~/alert                 # 不再需要配置和程序时
```

`alert uninstall` 保留配置目录、告警文件、游标和重试队列；确认不要了再手工删除。告警目录和 linger 默认保留，需要时用 `sudo rm -rf /var/log/alerts`、`sudo loginctl disable-linger <用户>` 撤销。

注册过系统级 exit-alert 时，再执行 `sudo rm -f /etc/systemd/system/exit-alert@.service && sudo systemctl daemon-reload`，并删掉各服务里的 `OnFailure=exit-alert@%n.service`。

## 9. 故障排查

```sh
systemctl --user status alert.service --no-pager
journalctl --user -u alert.service -n 50 --no-pager
```

`journalctl --user` 没有日志时用 `sudo journalctl _SYSTEMD_USER_UNIT=alert.service -n 50`。

| 现象 | 处理 |
| ---- | ---- |
| `Failed to connect to bus` | 以部署用户直接 SSH 登录，不要经 `su`/`sudo -u` 切换 |
| `FAIL`/`run this once by hand: sudo ...` | 请有权限的人执行打印出的命令（建告警目录或开 linger），再重跑 `alert install` |
| 状态文件报 `not a versioned state file` | 旧版状态文件，见第 6 节的迁移说明 |
| 退出登录后服务停止 | linger 未开启：`sudo loginctl enable-linger <用户>`，或重跑 `alert install` |
| `status=203/EXEC` 或 `Exec format error` | 程序架构与服务器不符，或安装后挪动了程序位置（重新 `alert install`） |
| `another alert sender already holds ...` | 已有一个发送方在读同一个告警文件（多半是手工跑的前台实例）；停掉多余的那个 |
| `configuration ...` 加文件名和条目 | 配置校验失败：按报错修好对应文件；服务会继续用上一份有效配置 |
| 网页打不开 / install 提示 web 未回答 | 端口被占用：改 `settings.json` 的 `web_listen` 或 `ALERT_WEB_LISTEN` 后 `alert restart`；发送不受影响 |
| `dial tcp` / `i/o timeout` | 服务器出不了网；给服务环境加 `HTTPS_PROXY=...`（`systemctl --user set-environment HTTPS_PROXY=...` 后 `alert restart`，或写进 unit 的 drop-in） |
| `x509: certificate signed by unknown authority` | 安装系统 `ca-certificates`；代理的根证书用 `SSL_CERT_FILE=<路径>` 写进服务环境 |
| `feishu rejected` 含 `19021` 或 `sign match fail` | 签名密钥错误，或服务器时钟偏差超过 1 小时 |
| 写入方 `Permission denied` | 告警文件不是 0666：执行一次 `~/alert/alert restart`（发送方会把模式修回来） |
| 告警文件属于 root | `sudo chown "$(id -un)" /var/log/alerts/alerts.ndjson`，再 `alert restart` |
| 反复失败后 `giving up` | 渠道持续拒收，重试到上限后放弃并记日志；修好渠道后新告警照常 |
| `.alert-dispatch.state` 被删 | 从告警文件开头重读（历史会重发）；无其他需处理项 |
