# 部署指南（写给执行部署的 AI）

本文是 standeside-alert 告警器在一台 Linux 服务器上的完整部署步骤。读者是代替人执行部署的 AI agent，所以每一步都给出要执行的命令、成功的判定方法和失败时的处理。按顺序执行，不要跳步。

组件原理见 `docs/DESIGN.md`，调用方怎么写告警见 `trigger/INTEGRATION.md`，这里只讲部署。

## 0. 部署方式与执行规则

**部署方式：**

- 项目是一个 git 仓库，部署在服务器上**部署用户**的家目录：`~/standeside-alert`。目录名固定，systemd 单元里按这个名字找文件。
- 代码通过 `git push` 从开发机推到服务器。服务器端仓库开启 `updateInstead`，推送时直接更新工作区，不需要再拷贝或解压。
- 发送方是一个静态链接的 Go 二进制，在开发机上交叉编译后拷到 `~/standeside-alert/bin/alert-dispatch`。服务器上不需要 Python、Go 或任何运行时。二进制和凭据都在 `~/standeside-alert` 里，并且被 git 忽略。
- 发送方作为部署用户的 **systemd 用户级服务**运行，不需要 root。
- 告警文件在 `/var/log/alerts/alerts.ndjson`，目录属于部署用户。这是项目目录之外唯一的位置。

**部署用户**是 AI 通过 SSH 登录服务器所用的普通用户，不要用 root 部署。下文的 `~` 都指这个用户的家目录。

**必须遵守：**

- **不污染系统环境。** 不要在服务器上安装 Go、Python 或其他运行时，不要改任何 shell profile（`.bashrc`、`.profile` 等）。发送方只有 `~/standeside-alert/bin/alert-dispatch` 这一个文件。
- **sudo 只用在明确写了 sudo 的地方。** 必需的只有第 2 步的两条一次性命令。第 8.2 步的自检和第 9 步的系统级接入是可选的。其他命令都以部署用户身份执行，不要自行加 sudo。
- **不要在服务器上修改被 git 跟踪的文件。** 改了以后下一次 `git push` 会被拒绝。服务器上只有 `deploy/alert-dispatch.env` 可以编辑，它被 git 忽略。
- **每步做完先跑"检查"命令。** 输出与"期望"不符就停下，把命令和输出报告给人，不要自行发挥绕过去。
- **不要回显密钥。** 不要 `cat` 凭据文件，检查时只看变量是否非空。
- **所有步骤可重复执行。** 中途失败后从失败那一步重来即可。

**开始前要从人那里拿到的信息：**

| 信息 | 用途 | 没有时怎么办 |
| ---- | ---- | ---- |
| 服务器地址和部署用户名，能 SSH 登录 | 全部步骤 | 无法部署，停止 |
| 开发机上有 Go 1.22 或更新版本 | 第 4 步编译 | 请人安装 Go（macOS 用 `brew install go`），或者请人提供已编译好的 `dist/` 目录 |
| 部署用户有 sudo 权限，至少在第 2 步可用 | 第 2 步 | 请人代为执行第 2 步的两条命令 |
| 是否使用模板里的默认飞书机器人 | 第 6 步 | 模板已带默认飞书 webhook 和签名密钥，直接使用 |
| 要监控异常退出的服务是系统级还是用户级 | 第 9 步 | 先跳过，部署完再加 |

## 一键部署（推荐）

首次部署和升级用的是同一条命令，在开发机的项目目录里执行。`<user>` 和 `<host>` 换成部署用户和服务器地址，端口、密钥等照常写在 `~/.ssh/config` 里：

```sh
git status --short                                # 应为空，否则脚本拒绝执行
SELFTEST=1 sh deploy/push.sh <user>@<host>        # 首次部署加 SELFTEST=1，会发一条自检告警
```

脚本是**幂等**的：不管服务器当前处于什么状态，跑完都到达同一个目标状态。已经满足的步骤打印 `ok` 并跳过，补做的步骤打印 `done`。重复执行没有副作用，中途失败后修好问题再跑一次即可。

| 脚本做的事 | 对应下文 | 重复执行时 |
| ---- | ---- | ---- |
| 前置检查：非 root、systemd ≥ 240、用户级 systemd 可用、本地文件系统、`git flock sha256sum` 齐全 | 第 1 步 | 每次都查 |
| 建 `/var/log/alerts`、开 linger | 第 2 步 | 已满足就不调用 sudo |
| 服务器仓库开启 `updateInstead`，推送当前提交 | 第 3 步 | 已是最新时 git 不做任何事 |
| 交叉编译，按架构上传二进制，校验 sha256，原子替换 | 第 4、5 步 | 服务器上的二进制相同时不上传 |
| 从模板创建 `alert-dispatch.env`，权限 0600 | 第 6 步 | **已存在就不动**，人改过的配置不会被覆盖 |
| 链接三个 systemd 单元，`daemon-reload` | 第 7 步 | 链接已正确就跳过 |
| 跑一次发送方，确认告警文件 0666、游标到达文件末尾 | 8.1、8.3 | 每次都查 |
| `SELFTEST=1` 时追加一条自检告警并发送 | 8.2 | 只在加了 `SELFTEST=1` 时做 |
| 启用定时器 | 8.4 | 已启用就不变 |
| 删除 Python 版残留的 `.uv`、`.venv` | 第 11 节 | 不存在就跳过 |

服务器端的逻辑在 `deploy/setup.sh`。它随仓库一起推过去，也可以登录服务器后直接运行 `sh ~/standeside-alert/deploy/setup.sh`。

期望：最后一行是 `deployed <版本号> to <user>@<host>`，中间没有 `FAIL`。`SELFTEST=1` 时，渠道里会出现一条 `"kind":"selftest"` 的消息。出现 `WARN cursor ... != file size` 说明渠道发送失败，部署本身已经完成，按第 12 节排查渠道。

**sudo。** 只有第 2 步需要 sudo，并且只在还没做过时才调用。在终端里运行脚本时，sudo 可以提示输入密码；在没有终端的环境里运行（比如 AI agent），sudo 必须免密，否则脚本会停下，打印 `FAIL need: sudo ...`。这时把那两条命令交给人在服务器上执行，然后重跑脚本。

**脚本不做的事**，需要时按下文手动完成：

- 第 6 步：把渠道改成别的飞书机器人或邮件，需要人提供凭据。改完 `alert-dispatch.env` 不需要重新部署，下一分钟发送方就会读到新配置。
- 8.2 里"以另一个用户写入"的权限验证，以及 8.5 的进程退出告警验证。
- 第 9 步：接入写入方，特别是需要人同意的系统级 exit-alert。

下面第 1 到 8 步是脚本内部做的事情的手动版，脚本失败、需要逐步排查时照着做。

## 1. 环境要求与前置检查

要求：Linux，systemd 支持用户级服务，x86_64 或 aarch64，告警目录在本地文件系统上（不能是 NFS）。对发行版和 glibc 版本没有要求，Alpine 也可以。安装过程不需要服务器访问外网，只有运行时发告警需要能访问渠道（飞书等）。

以部署用户身份 SSH 登录服务器，执行：

```sh
whoami
uname -sm
systemctl --version | head -1
systemctl --user is-system-running
command -v git flock sha256sum
df -T /var/log | tail -1
```

期望：

- `whoami` 不是 root。
- `uname` 输出 `Linux x86_64` 或 `Linux aarch64`。
- systemd 版本号 ≥ 240。
- `systemctl --user is-system-running` 输出 `running` 或 `degraded`。如果报 `Failed to connect to bus`，说明当前会话没有用户级 systemd，通常是因为用 `su` 或 `sudo -u` 切换过来，而不是直接 SSH 登录。请直接以部署用户 SSH 登录；实在不行先执行 `export XDG_RUNTIME_DIR=/run/user/$(id -u)` 再试。
- `command -v` 打印出三个路径。缺 `flock` 时它在 `util-linux` 包里，缺 `git` 时装 `git` 包。这两个是系统基础包，可以安装，不算污染。
- `df -T` 的文件系统类型是 ext4、xfs、btrfs 之类的本地文件系统，不能是 nfs / cifs。

## 2. 一次性 root 操作

整个部署必需的 sudo 只有这两条：

```sh
# 告警目录，属于部署用户，其他用户只能读和进入
sudo install -d -o "$(id -un)" -g "$(id -gn)" -m 0755 /var/log/alerts

# 允许部署用户的 systemd 服务在没人登录时运行，并且开机自启
sudo loginctl enable-linger "$(id -un)"
```

权限模型：告警文件 `alerts.ndjson` 由发送方创建并保持 0666，所以本机任何用户都能追加。目录属于部署用户，权限 0755，其他用户不能在里面新建、删除或改名文件，因此没人能删掉或替换告警文件。

不要把目录改成 0777 或 1777。

检查：

```sh
stat -c '%U %a' /var/log/alerts
loginctl show-user "$(id -un)" -p Linger
```

期望：第一条是 `<部署用户名> 755`；第二条是 `Linger=yes`。

## 3. 把代码推到服务器

### 3.1 服务器端：建一个接收推送的仓库

```sh
[ -d ~/standeside-alert/.git ] || git init -q -b main ~/standeside-alert
git -C ~/standeside-alert config receive.denyCurrentBranch updateInstead
```

`updateInstead` 让推送直接更新工作区里的文件。前提是工作区里被跟踪的文件没有被手工改过，见第 0 节的规则。

### 3.2 开发机：推送

在开发机的项目目录里执行，`<user>` 和 `<host>` 换成部署用户和服务器地址：

```sh
git status --short                    # 应为空，未提交的改动不会被推过去
git remote add prod <user>@<host>:standeside-alert 2>/dev/null || git remote set-url prod <user>@<host>:standeside-alert
git push prod main
```

服务器能访问代码仓库时，也可以改成在服务器上 `git clone` 到 `~/standeside-alert`，以后用 `git pull` 更新，效果一样。

检查，在服务器上：

```sh
git -C ~/standeside-alert log -1 --oneline
git -C ~/standeside-alert status --short
ls ~/standeside-alert
```

期望：提交号与开发机上 `git log -1 --oneline` 的一致；`status` 没有输出；能看到 `cmd internal trigger deploy docs go.mod build.sh`。

## 4. 编译并安装发送方

### 4.1 开发机：交叉编译

在开发机的项目目录里执行。`build.sh` 用 Go 交叉编译出两个架构的静态二进制，不需要 Docker：

```sh
git status --short        # 应为空，否则版本号会带 -dirty
sh build.sh
```

期望：最后打印版本号和两行校验和，`dist/` 下有 `alert-dispatch-linux-amd64`、`alert-dispatch-linux-arm64`、`SHA256SUMS`。版本号是 `git describe` 的结果，应与 `git log -1 --oneline` 的提交号对应，不能带 `-dirty`。

### 4.2 开发机：拷到服务器

按第 1 步 `uname -m` 的结果选文件：`x86_64` 用 `amd64`，`aarch64` 用 `arm64`。先传到临时名字，校验后再改名替换，这样定时器正好在运行时也不会读到半个文件：

```sh
ARCH=amd64    # 或 arm64
ssh <user>@<host> 'mkdir -p ~/standeside-alert/bin'
scp dist/alert-dispatch-linux-$ARCH <user>@<host>:standeside-alert/bin/alert-dispatch.new
grep "alert-dispatch-linux-$ARCH\$" dist/SHA256SUMS | cut -d' ' -f1
```

最后一条打印的是期望的校验和，记下来。

### 4.3 服务器：校验并启用

```sh
cd ~/standeside-alert/bin
sha256sum alert-dispatch.new | cut -d' ' -f1
```

输出必须与 4.2 记下的校验和完全一致，不一致就删掉 `alert-dispatch.new` 并停止。一致时：

```sh
chmod 0755 alert-dispatch.new
./alert-dispatch.new --version
mv -f alert-dispatch.new alert-dispatch
cd ~
```

`--version` 失败并报 `Exec format error` 时，说明架构选错了，回到 4.2 换另一个文件。

## 5. 检查安装

```sh
~/standeside-alert/bin/alert-dispatch --version
git -C ~/standeside-alert status --short
```

期望：

- 打印 `alert-dispatch <版本号>`，与 4.1 的版本号一致。
- `git status` 没有输出，说明 `bin/` 被 git 忽略了。

## 6. 配置渠道

配置文件是 `~/standeside-alert/deploy/alert-dispatch.env`，模板是同目录下的 `alert-dispatch.env.example`。配置文件被 git 忽略，推送不会覆盖它。第一次部署先复制模板：

```sh
cd ~/standeside-alert/deploy
[ -e alert-dispatch.env ] || install -m 0600 alert-dispatch.env.example alert-dispatch.env
```

已存在时不要覆盖，里面可能已经有人配好的凭据。

模板默认渠道就是飞书，并且已经填好了默认的飞书群机器人 webhook 和签名密钥。复制后不需要修改就能发送。

人另外给了别的飞书机器人时，编辑 `alert-dispatch.env`，替换这两行：

```sh
ALERT_FEISHU_WEBHOOK=<人给的 webhook 地址>
ALERT_FEISHU_SECRET=<人给的签名密钥，机器人没开签名校验就留空>
```

不要在值的后面写注释。systemd 只把行首的 `#` 当注释，同一行里值后面的 `# ...` 会变成值的一部分。

改用邮件时把 `ALERT_CHANNEL` 改成 `email`，并填 `ALERT_SMTP_*` 和 `ALERT_EMAIL_TO`。想先只验证链路、不发到任何群时，把 `ALERT_CHANNEL` 临时改成 `file`，消息会写到 `/var/log/alerts/alerts-sent.log`。

`ALERTS_FILE` 不要改，所有写入方的默认值和 systemd 单元里都是 `/var/log/alerts/alerts.ndjson`。

检查，只看变量是否有值，不打印内容：

```sh
stat -c '%a' ~/standeside-alert/deploy/alert-dispatch.env
grep -E '^ALERT_CHANNEL=' ~/standeside-alert/deploy/alert-dispatch.env
grep -cE '^ALERT_FEISHU_WEBHOOK=.+' ~/standeside-alert/deploy/alert-dispatch.env
```

期望：权限 `600`；渠道是预期的值，默认 `ALERT_CHANNEL=feishu`；用飞书时第三条输出 `1`。

## 7. 注册 systemd 用户级单元

用 `systemctl --user link` 注册。单元文件留在项目里，`~/.config/systemd/user` 下只生成指向它们的符号链接。以后推送新代码，单元文件随之更新，`daemon-reload` 即可生效。

```sh
systemctl --user link ~/standeside-alert/deploy/alert-dispatch.service
systemctl --user link ~/standeside-alert/deploy/alert-dispatch.timer
systemctl --user link ~/standeside-alert/trigger/systemd-exit-alert/exit-alert@.service
systemctl --user daemon-reload
```

重复执行时 `link` 会提示链接已存在，可以忽略。

| 单元 | 作用 | 是否 enable |
| ---- | ---- | ---- |
| `alert-dispatch.service` | 跑一次发送方，oneshot | 否，由 timer 触发 |
| `alert-dispatch.timer` | 每分钟触发上面的 service | 是，第 8 步再启用 |
| `exit-alert@.service` | 部署用户的其他用户级服务失败时写一行告警 | 否，由那些服务的 `OnFailure=` 触发 |

检查：

```sh
systemd-analyze --user verify ~/standeside-alert/deploy/alert-dispatch.service ~/standeside-alert/deploy/alert-dispatch.timer
ls -l ~/.config/systemd/user/alert-dispatch.service ~/.config/systemd/user/alert-dispatch.timer ~/.config/systemd/user/exit-alert@.service
```

期望：`verify` 没有输出，或者只有与本服务无关的警告。`ls` 显示三个都是指向 `~/standeside-alert/...` 的符号链接。

## 8. 启用并验证

### 8.1 手动跑一次发送方

先空跑一次，让发送方创建告警文件并设为 0666：

```sh
systemctl --user start alert-dispatch.service
stat -c '%U %a' /var/log/alerts/alerts.ndjson
```

期望：`<部署用户名> 666`。

### 8.2 以另一个用户写一条，确认任何用户都能追加

```sh
sudo -u nobody sh -c 'printf "%s\n" "{\"ts\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\",\"src\":\"deploy\",\"kind\":\"selftest\",\"msg\":\"部署自检 $(hostname)\"}" >> /var/log/alerts/alerts.ndjson'
systemctl --user start alert-dispatch.service
systemctl --user status alert-dispatch.service --no-pager | tail -5
```

这里直接用 `printf` 追加，而不是引用 `trigger/alert.sh`，因为部署用户的家目录对 nobody 通常不可读。没有 sudo 时，去掉 `sudo -u nobody`，以部署用户自己追加这一行。

期望：状态输出里有 `alert-dispatch: sent 1 line(s)`。飞书渠道下群里出现一条 `"kind":"selftest"` 的消息；file 渠道下 `/var/log/alerts/alerts-sent.log` 最后一行是这条 JSON。

出现 `send failed` 时，后面跟着的是渠道返回的错误，对照第 12 节处理。

### 8.3 确认游标

```sh
ls -la /var/log/alerts
cat /var/log/alerts/.alert-dispatch.state; echo
```

期望：状态文件里的 `offset` 等于 `alerts.ndjson` 的字节数，`consecutive_failures` 是 0。

### 8.4 启用定时器

```sh
systemctl --user enable --now alert-dispatch.timer
systemctl --user list-timers alert-dispatch.timer --no-pager
```

期望：`NEXT` 列是一分钟以内的某个时间。

### 8.5 验证进程退出告警

在用户级的运行时目录放一个临时的、必然失败的单元。这个目录在内存里，重启后自动消失：

```sh
D="$XDG_RUNTIME_DIR/systemd/user"
mkdir -p "$D"
cat > "$D/alert-selftest-fail.service" <<'EOF'
[Unit]
Description=alert selftest, always fails
OnFailure=exit-alert@%n.service

[Service]
Type=oneshot
ExecStart=/bin/false
EOF
systemctl --user daemon-reload
systemctl --user start alert-selftest-fail.service || true
sleep 2
tail -1 /var/log/alerts/alerts.ndjson
```

期望：`systemctl start` 报告单元失败，这是预期的。最后一行是 `"kind":"unit_failed"`、`"unit":"alert-selftest-fail.service"` 的 JSON，`exit_status` 是 `1`。一分钟内它会被发到渠道。

清理：

```sh
rm "$XDG_RUNTIME_DIR/systemd/user/alert-selftest-fail.service"
systemctl --user reset-failed alert-selftest-fail.service 2>/dev/null || true
systemctl --user daemon-reload
```

## 9. 接入写入方

告警文件是 0666，本机任何用户、任何进程都能直接追加，不需要配置权限。各语言的写法见 `trigger/INTEGRATION.md`。部署后需要处理的只有下面三种情况。

**其他用户的 shell 脚本想用 `alert.sh`。** 部署用户的家目录通常是 0700 或 0750，其他用户读不到 `~/standeside-alert/trigger/alert.sh`。把这个文件复制到对方能读的地方，或者让对方按 INTEGRATION 文档直接用 `printf` 写一行。不要为此放开家目录的权限。

**监控部署用户自己的用户级服务。** 在那个服务的单元文件 `[Unit]` 段加 `OnFailure=exit-alert@%n.service`，然后 `systemctl --user daemon-reload`。第 7 步已经注册了 exit-alert。

**监控系统级服务。** 系统级单元的 `OnFailure=` 只能触发系统级单元，所以要生成一份系统级的 exit-alert，并用 sudo 注册：

```sh
mkdir -p ~/standeside-alert/deploy/generated
sed -e "s|%h/standeside-alert|$HOME/standeside-alert|g" -e '/SYSTEMCTL_SCOPE/d' \
    ~/standeside-alert/trigger/systemd-exit-alert/exit-alert@.service \
    > ~/standeside-alert/deploy/generated/exit-alert@.service
sudo systemctl link ~/standeside-alert/deploy/generated/exit-alert@.service
sudo systemctl daemon-reload
```

然后在那个系统级服务的单元里加 `OnFailure=exit-alert@%n.service`。`deploy/generated/` 被 git 忽略。

做这一步之前，先把以下两点告诉人并得到同意：

- 系统级的 exit-alert 以 root 身份运行部署用户家目录里的脚本。能登录部署用户的人，就能借此以 root 身份执行代码。
- 如果 `/home` 是单独挂载的分区，开机早期它可能还没挂上，这时系统级服务失败不会触发告警。用 `findmnt -n -o TARGET -T ~` 检查，输出 `/` 就没有这个问题。

配了 `Restart=` 的服务崩溃后会先被自动重启，不进入 failed 状态，因此不会触发 `OnFailure=`。只有重启次数超过 `StartLimitBurst` 后才会触发。

## 10. 部署后状态核对

全部完成后执行一遍，作为交付前的最终检查：

```sh
loginctl show-user "$(id -un)" -p Linger                # Linger=yes
systemctl --user is-enabled alert-dispatch.timer        # enabled
systemctl --user is-active  alert-dispatch.timer        # active
~/standeside-alert/bin/alert-dispatch --version         # 与开发机 git describe 一致
stat -c '%U %a' /var/log/alerts /var/log/alerts/alerts.ndjson ~/standeside-alert/deploy/alert-dispatch.env
git -C ~/standeside-alert log -1 --oneline
```

向人报告时给出：部署的提交号、渠道类型、自检消息是否已在渠道里看到、定时器下次触发时间、第 9 步接入了哪些服务或者还没接入。不要在报告里贴凭据。

## 11. 升级与回滚

**升级。** 在开发机上提交后执行：

```sh
sh deploy/push.sh <user>@<host>
```

和首次部署是同一条命令，见"一键部署"。没改 Go 代码时也用这条命令，保证二进制版本与仓库一致。手动方式是 `git push prod main`、重做第 4 步，再在服务器上 `systemctl --user daemon-reload`。

不需要重启任何服务，下一分钟定时器触发时就用新的二进制。告警文件、游标、归档和 `deploy/alert-dispatch.env` 都不受影响。

生成过系统级 exit-alert，并且这次改了 `exit-alert@.service` 时，重做第 9 步那段 `sed` 和 `sudo systemctl daemon-reload`。

`deploy/alert-dispatch.env.example` 里出现了新变量时，把需要的那几行手动加到 `alert-dispatch.env`，不要用模板覆盖。

升级后再做一次 8.2 和第 10 节。

**从 Python 版升级。** 旧版本的发送方是 `src/alert-dispatch.py`，跑在 uv 管理的 `.venv` 里。照常执行上面的升级命令即可。单元文件会改成运行 `bin/alert-dispatch`，游标文件格式没变，不会重发也不会漏发。脚本最后会删掉不再使用的 `.uv` 和 `.venv`。

**回滚。** 在开发机上切到之前的提交，强制部署：

```sh
git checkout <之前的提交号>
FORCE=1 sh deploy/push.sh <user>@<host>
git checkout main
```

不加 `FORCE=1` 时，git 会以 `non-fast-forward` 拒绝推送，脚本随即停止，服务器不受影响。回滚只是临时措施，问题修好后正常提交并部署即可。

## 12. 故障排查

查看最近几次运行：

```sh
systemctl --user status alert-dispatch.service --no-pager
journalctl --user -u alert-dispatch.service -n 50 --no-pager
```

`journalctl --user` 提示没有日志文件时，说明系统没有为普通用户单独保存日志，改用 `sudo journalctl _SYSTEMD_USER_UNIT=alert-dispatch.service -n 50` 查看。

| 现象 | 原因 | 处理 |
| ---- | ---- | ---- |
| `systemctl --user` 报 `Failed to connect to bus` | 当前会话不是直接 SSH 登录 | 见第 1 节 |
| `FAIL need: sudo ...` | 第 2 步需要 sudo，但 sudo 要密码而当前没有终端 | 请人在服务器上执行打印出的命令，然后重跑 `deploy/push.sh` |
| `push.sh: working tree has uncommitted changes` | 开发机上有未提交的改动 | 提交或 stash 后重跑 |
| 退出登录后定时器不再运行 | 没开 linger | 第 2 步 |
| `git push` 报 `Working directory has unstaged changes` | 服务器上有人改了被跟踪的文件 | 在服务器上 `git -C ~/standeside-alert status` 看是哪个文件，报告给人，确认后用 `git checkout -- <文件>` 还原 |
| `git push` 报 `refusing to update checked out branch` | 第 3.1 步的 `updateInstead` 没配 | 重做 3.1 |
| `feishu rejected: {... 19021 ...}` 或 `sign match fail` | 签名密钥错误，或服务器时钟偏差超过 1 小时 | 核对 `ALERT_FEISHU_SECRET`；`timedatectl` 确认时间已同步 |
| `feishu rejected` 且提示 keyword | 机器人用的是关键词安全设置 | 让人把机器人改成签名校验 |
| `send failed ... dial tcp` / `i/o timeout` / `Client.Timeout exceeded` | 服务器出不了网，或需要代理 | 在 `alert-dispatch.env` 里加 `HTTPS_PROXY=...` |
| `x509: certificate signed by unknown authority` | 服务器缺 CA 证书包，或经过 HTTPS 代理 | 装系统的 `ca-certificates` 包；代理的根证书用 `SSL_CERT_FILE=<证书路径>` 写进 `alert-dispatch.env` |
| `ALERT_xxx is required for channel` | 渠道变量没填 | 第 6 步 |
| `status=203/EXEC` | `bin/alert-dispatch` 不存在、不可执行或架构不对，或项目目录不叫 `~/standeside-alert` | 第 4 步；确认目录名 |
| 写入方 `Permission denied` | 告警文件不是 0666，或写入方开了 systemd 沙箱 | `systemctl --user start alert-dispatch.service` 修复权限；沙箱见 INTEGRATION 文档 |
| 告警文件属于 root 且不是 0666 | 有 root 进程在发送方之前创建了它 | `sudo chown "$(id -un)" /var/log/alerts/alerts.ndjson`，再手动跑一次发送方 |
| 一直重发同一条并失败 | 渠道拒收这一行，例如消息过长 | 调小 `ALERT_MAX_MSG_BYTES`；看日志中的具体错误 |
| `.alert-dispatch.state` 被误删 | 游标丢失 | 会从当前告警文件开头重发一遍，无需处理 |

## 13. 卸载

凭据 `deploy/alert-dispatch.env` 在 `~/standeside-alert` 里，删除这个目录会一起删掉。执行前先问人是否要保留；要保留就先拷到人指定的位置。

```sh
systemctl --user disable --now alert-dispatch.timer
rm -f ~/.config/systemd/user/alert-dispatch.service ~/.config/systemd/user/alert-dispatch.timer ~/.config/systemd/user/exit-alert@.service
systemctl --user daemon-reload
```

生成过系统级 exit-alert 时，再执行：

```sh
sudo rm -f /etc/systemd/system/exit-alert@.service
sudo systemctl daemon-reload
```

最后删除项目目录：

```sh
rm -rf ~/standeside-alert
```

业务单元里的 `OnFailure=exit-alert@%n.service` 要一并删除，否则它们失败时会报找不到单元。

以下内容默认保留，由人决定是否处理：

- 告警记录 `/var/log/alerts`，删除需要 sudo。
- linger 设置。部署用户的其他用户级服务可能也依赖它，确认没有后再 `sudo loginctl disable-linger <用户名>`。
- 开发机上名为 `prod` 的 git remote。
