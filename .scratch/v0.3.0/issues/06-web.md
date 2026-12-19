# 06 实现本地 Web 与 SSH 转发

Status: ready-for-agent

Blocked by: 02、03

## 范围

实现独立 Web 和服务内 Web、回环地址限制、来源检查、端口参数、浏览器打开和退出清理。

## 验收

验证 IPv4/IPv6 回环、通配地址拒绝、跨站请求拒绝、三种端口覆盖及冲突提示。独立 Web 不消费告警。

[需求规格](../spec.md) · [实施计划](../plan.md)
