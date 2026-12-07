# 部署到服务器

发送方以部署用户的 systemd 用户级服务运行，每分钟一次。有两种部署方式，服务器上最终的状态相同：

- **发布包**（推荐，第 3、4 步）：服务器上只放编译好的程序和运行所需的几个文件，不放源码，不装 git、Go 或其他运行时。
- **git 部署**（第 4 步末尾）：开发机一条命令把源码仓库和编译好的程序推到服务器，适合经常改代码的人。

## 约定

- **部署用户**：通过 SSH 登录服务器的用户，下文的 `~` 指它的家目录。建议用普通用户；用 root 也能安装，`setup.sh` 只打印一条 `WARN`，不再需要 sudo。
- **安装目录**：`~/standeside-alert`，名字固定，systemd 单元按它找文件。
- **告警文件**：`/var/log/alerts/alerts.ndjson`，目录属于部署用户，权限 0755；文件权限 0666，本机任何用户都能追加，只有部署用户能删除或替换。
- **配置**：全部在 `~/standeside-alert/deploy/config/` 这一个目录里：`alert-dispatch.env`（权限 0600）、`rules.json`、`aggregates.json`、`templates/`。安装和升级从不覆盖其中的文件；迁移部署时拷走这个目录即可，里面不含绝对路径。
- sudo 只用于第 2 步，其他命令都以部署用户执行。

## 1. 服务器要求

Linux x86_64 或 aarch64；systemd ≥ 240 且有用户级 systemd；`/var/log` 在本地文件系统上（不能是 NFS/CIFS）；有 `flock`（util-linux）和 `sha256sum`；用 git 部署时还要有 `git`。安装不需要外网，发送告警时需要能访问所用渠道。

检查（以部署用户直接 SSH 登录后执行，不要经 `su`/`sudo -u` 切换）：

```sh
whoami; uname -sm; systemctl --version | head -1
systemctl --user is-system-running      # running 或 degraded
command -v flock sha256sum
df -T /var/log | tail -1
```

## 2. 一次性 root 操作

```sh
sudo install -d -o "$(id -un)" -g "$(id -gn)" -m 0755 /var/log/alerts
sudo loginctl enable-linger "$(id -un)"
```

第一条建告警目录并交给部署用户。第二条让部署用户的 systemd 服务在无人登录时和开机后照常运行。

可以跳过：第 4 步的 `setup.sh` 发现缺了会自己调用 sudo。sudo 要密码时，在终端里会提示输入；没有终端时脚本停下并打印 `FAIL need: sudo ...`，交给有权限的人执行后重跑即可。

## 3. 获取发布包

从 [Releases](https://github.com/symbol23441/standeside-alert/releases) 下载与服务器架构对应的 `tar.gz` 和 `SHA256SUMS`，放到开发机当前目录下的 `dist/`，直接进入第 4 步，不需要 Go。

要用未发布的代码时，自己打包：在源码仓库里，工作区干净时执行：

```sh
sh deploy/package.sh
```

需要 Go 1.22+。产物在 `dist/`：

| 文件 | 用途 |
| ---- | ---- |
| `standeside-alert-<版本>-linux-amd64.tar.gz` | x86_64 服务器 |
| `standeside-alert-<版本>-linux-arm64.tar.gz` | aarch64 服务器 |
| `SHA256SUMS` | 校验和 |

`<版本>` 是 `git describe` 的结果。包解开是一个 `standeside-alert/` 目录，内容：`bin/`（`alert-dispatch`、`alert`）、`deploy/` 下的 systemd 单元、env 模板、`setup.sh`、`install.sh`，`trigger/` 下的 `alert.sh`、`alert-emit` 和 exit-alert，以及 `VERSION`。

## 4. 安装或升级

首次安装和升级是同一套命令。`<包>` 换成与服务器架构对应的文件名。

开发机：

```sh
scp dist/<包> dist/SHA256SUMS <user>@<host>:
```

服务器：

```sh
grep ' <包>$' SHA256SUMS | sha256sum -c -              # 必须输出 OK
rm -rf ~/pkg && mkdir ~/pkg && tar -xzf <包> -C ~/pkg
SELFTEST=1 sh ~/pkg/standeside-alert/deploy/install.sh
rm -rf ~/pkg <包> SHA256SUMS
```

`install.sh` 先把包里的每个文件以改名方式替换到 `~/standeside-alert`，定时器正好运行也不会读到半个文件；再执行 `deploy/setup.sh`，它是幂等的，已满足的项打印 `ok`，补做的项打印 `done`：

1. 前置检查。
2. 告警目录和 linger，缺了才调用 sudo。
3. 核对二进制版本与包一致。
4. 建 `deploy/config/`；`alert-dispatch.env` 不存在时从模板创建（0600），`rules.json` 不存在时建空规则文件 `[]`。systemd 单元用 `ALERT_CONFIG_DIR` 指向这个目录，env 文件里不用写路径。旧版本把这些文件放在 `deploy/` 下：发现旧文件而新目录里没有时，`setup.sh` 报错停下，手动把 `alert-dispatch.env`、`rules.json`、`templates/` 移进 `deploy/config/` 并删掉 env 里的 `ALERT_RULES` 行后重跑。
5. 把三个 systemd 单元链接到 `~/.config/systemd/user`，`daemon-reload`。
6. 跑一次发送方，确认告警文件为 0666、游标到达文件末尾。`SELFTEST=1` 时先追加一条 `"kind":"selftest"` 告警。
7. 启用 `alert-dispatch.timer`。

成功时没有 `FAIL`。`WARN ALERT_CHANNEL is empty` 表示还没配渠道，见第 5 步。`WARN cursor ... != file size` 或 `WARN lines waiting for retry` 表示安装已完成但渠道发送失败，见第 9 节。

升级不需要重启任何服务，下一分钟起使用新程序。升级时不必加 `SELFTEST=1`。

### 另一种方式：git 部署

不打包，跳过第 3 步。在开发机的源码仓库里，工作区干净时执行：

```sh
SELFTEST=1 sh deploy/push.sh <user>@<host>
```

主机、端口、密钥照常写在 `~/.ssh/config` 里，不要写成 `<host>:22`。首次部署和升级是同一条命令，脚本依次：

1. 在服务器上建好 `~/standeside-alert` 仓库并开启 `updateInstead`，把当前提交用 `git push` 推成它的 `main`，工作区随之更新。
2. 在开发机交叉编译，把与服务器架构对应的二进制上传到 `bin/`，校验 sha256 后以改名方式替换；服务器上已是同一版本时不上传。
3. 在服务器上执行同一个 `deploy/setup.sh`，结果的判断方法同上。

注意：

- 不要在服务器上修改被 git 跟踪的文件，否则下一次推送被拒绝。`alert-dispatch.env`、`rules.json`、`templates/` 和 `bin/` 不被跟踪，可以改。
- 不要在服务器上用 `git pull` 升级：二进制不在 git 里，只更新源码不会换程序。
- 从 git 部署改用发布包：先删掉服务器上的 `~/standeside-alert/.git`，再按第 4 步安装，配置保留。不删的话，发布包改动了被跟踪的文件，之后的推送会被拒绝。

## 5. 配置渠道

模板不带任何渠道：`ALERT_CHANNEL` 为空时告警只留在告警文件里，不发往任何地方，游标照常前移，之后加的渠道不会补发旧告警；安装时 `setup.sh` 对此打印一条 `WARN`。配置改动在下一分钟生效，无需重新安装。

**用配置网页（推荐）。** 网页只监听服务器的 `127.0.0.1:8099`，在自己电脑上执行：

```sh
ssh -t -L 8099:127.0.0.1:8099 <user>@<host> \
  'ALERT_CONFIG_DIR=$HOME/standeside-alert/deploy/config exec $HOME/standeside-alert/bin/alert-dispatch --web'
```

浏览器打开 `http://127.0.0.1:8099`，在渠道区新增渠道、填写变量、点「发测试消息」确认能收到。配完在该终端按 Ctrl-C，网页和转发一起关闭。本机 8099 被占用时把第一个 `8099` 换成别的端口。`-t` 不能省，否则服务器上的网页进程可能不会退出。

**手动编辑 env。** 变量见 `docs/CHANNELS.md`。值后面不能写注释：systemd 只把行首的 `#` 当注释。

检查：

```sh
(set -a; . ~/standeside-alert/deploy/config/alert-dispatch.env; ~/standeside-alert/bin/alert-dispatch --test)
```

`--test` 只读进程环境，所以先载入 env；它向每个渠道发一条测试消息。

## 6. 核对

```sh
loginctl show-user "$(id -un)" -p Linger                # Linger=yes
systemctl --user is-enabled alert-dispatch.timer        # enabled
systemctl --user is-active alert-dispatch.timer         # active
~/standeside-alert/bin/alert-dispatch --version         # 与包的版本一致
stat -c '%U %a %n' /var/log/alerts /var/log/alerts/alerts.ndjson ~/standeside-alert/deploy/config/alert-dispatch.env
cat /var/log/alerts/.alert-dispatch.state; echo         # offset 等于告警文件字节数，无 "retry"
```

## 7. 监控服务异常退出

`exit-alert@.service` 在被监控的服务失败时写一行 `"kind":"unit_failed"` 告警。

**部署用户自己的用户级服务**：在其单元的 `[Unit]` 段加 `OnFailure=exit-alert@%n.service`，然后 `systemctl --user daemon-reload`。

**系统级服务**：系统级单元只能触发系统级单元，需要注册一份系统级副本：

```sh
mkdir -p ~/standeside-alert/deploy/generated
sed -e "s|%h/standeside-alert|$HOME/standeside-alert|g" -e '/SYSTEMCTL_SCOPE/d' \
    ~/standeside-alert/trigger/systemd-exit-alert/exit-alert@.service \
    > ~/standeside-alert/deploy/generated/exit-alert@.service
sudo systemctl link ~/standeside-alert/deploy/generated/exit-alert@.service
sudo systemctl daemon-reload
```

再在该系统级服务的单元里加 `OnFailure=exit-alert@%n.service`。注意：系统级副本以 root 运行部署用户目录里的脚本，能登录部署用户的人借此能以 root 执行代码；`/home` 单独挂载时，开机早期的失败可能不会告警。升级后若 `exit-alert@.service` 有变化，重做这段命令。

配了 `Restart=` 的服务崩溃后先被重启，不进入失败状态；重启次数超过 `StartLimitBurst` 后才触发告警。

## 8. 回滚与卸载

**回滚**：按第 4 步安装旧版本的包。用 git 部署时，切到旧提交后加 `FORCE=1` 执行：`git checkout <旧提交> && FORCE=1 sh deploy/push.sh <user>@<host>; git checkout main`。配置、告警文件和游标不受影响。

**卸载**（`alert-dispatch.env` 含凭据，删目录前确认是否保留）：

```sh
systemctl --user disable --now alert-dispatch.timer
rm -f ~/.config/systemd/user/alert-dispatch.service ~/.config/systemd/user/alert-dispatch.timer ~/.config/systemd/user/exit-alert@.service
systemctl --user daemon-reload
rm -rf ~/standeside-alert
```

注册过系统级 exit-alert 时，再执行 `sudo rm -f /etc/systemd/system/exit-alert@.service && sudo systemctl daemon-reload`，并删掉各服务里的 `OnFailure=exit-alert@%n.service`。告警目录 `/var/log/alerts` 和 linger 默认保留，需要时用 `sudo rm -rf /var/log/alerts`、`sudo loginctl disable-linger <用户>` 撤销。

## 9. 故障排查

```sh
systemctl --user status alert-dispatch.service --no-pager
journalctl --user -u alert-dispatch.service -n 50 --no-pager
```

`journalctl --user` 没有日志时用 `sudo journalctl _SYSTEMD_USER_UNIT=alert-dispatch.service -n 50`。

| 现象 | 处理 |
| ---- | ---- |
| `Failed to connect to bus` | 以部署用户直接 SSH 登录，不要经 `su`/`sudo -u` 切换 |
| `FAIL need: sudo ...` | 请有权限的人执行打印出的命令，再重跑 `install.sh` 或 `push.sh` |
| `push.sh: working tree has uncommitted changes` | 开发机上有未提交的改动，提交或 stash 后重跑 |
| `git push` 报 `Working directory has unstaged changes` | 服务器上有人改了被跟踪的文件；`git -C ~/standeside-alert status` 找出来，确认后用 `git checkout -- <文件>` 还原 |
| `git push` 报 `non-fast-forward` | 推的提交不是服务器上版本的后继（回滚或改写过历史）；确认后加 `FORCE=1` |
| 退出登录后定时器停止 | linger 未开启，见第 2 步 |
| `status=203/EXEC` 或 `Exec format error` | 包的架构与服务器不符，或安装目录不叫 `~/standeside-alert` |
| `ALERT_xxx is required for channel` | 渠道变量未填，见第 5 步 |
| `dial tcp` / `i/o timeout` | 服务器出不了网；在 env 里加 `HTTPS_PROXY=...` |
| `x509: certificate signed by unknown authority` | 安装系统 `ca-certificates`；代理的根证书用 `SSL_CERT_FILE=<路径>` 写进 env |
| `feishu rejected` 含 `19021` 或 `sign match fail` | 签名密钥错误，或服务器时钟偏差超过 1 小时 |
| 写入方 `Permission denied` | 告警文件不是 0666：执行一次 `systemctl --user start alert-dispatch.service` 修复 |
| 告警文件属于 root | `sudo chown "$(id -un)" /var/log/alerts/alerts.ndjson`，再手动跑一次发送方 |
| 反复失败后 `giving up on a line` | 渠道拒收该行，常见于消息过长；调小 `ALERT_MAX_MSG_BYTES` |
| `.alert-dispatch.state` 被删 | 从告警文件开头重发一遍，无需处理 |
