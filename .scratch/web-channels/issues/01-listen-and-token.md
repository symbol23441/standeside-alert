# 01: 可配置监听地址与访问令牌

**What to build:** 运维可以用 `ALERT_WEB_LISTEN` 把配置网页开到非本机地址（如 `0.0.0.0:8099`），此时必须设置 `ALERT_WEB_TOKEN`，所有请求都要带令牌。规格见 `../spec.md`"网页自身的配置"。

**Blocked by:** None（can start immediately）

**Status:** resolved

- [x] 监听地址：命令行参数优先，其次 `ALERT_WEB_LISTEN`，默认 `127.0.0.1:8099`
- [x] 设置了 `ALERT_ENV_FILE` 时，`--web` 用到的变量也从该文件读取，进程环境优先；文件不存在或读不了时启动报错
- [x] 回环地址：行为与现在完全相同（检查 Host，不要求令牌）
- [x] 非回环地址未设置 `ALERT_WEB_TOKEN` 时启动报错退出
- [x] 非回环地址：不检查 Host；每个请求都校验令牌，缺失或错误返回 401；常量时间比较
- [x] 页面在收到 401 时提示输入令牌，记在浏览器里并随后续请求发送
- [x] 启动日志在非回环地址时提示"渠道密钥可通过网页读取"
- [x] HTTP 测试覆盖以上各点；文档说明 `ALERT_WEB_LISTEN`、`ALERT_WEB_TOKEN`、`ALERT_ENV_FILE`
