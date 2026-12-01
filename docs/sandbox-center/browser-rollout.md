# Sandbox 浏览器升级与开闸

Wave 1 提供浏览器运行时、API、Guard 协议与 Go SDK。默认 `Browser.Enabled = false`。按以下顺序升级，再选择具备新版 Worker、Guard 和出口代理的环境做验证。

## 存量库升级

在 API 滚动前对 Sandbox Center 使用的 PostgreSQL 执行同等迁移。新增列兼容原有记录，普通申请使用原有摘要。浏览器申请的摘要另外绑定浏览器能力和 `runtime_image`。

```sql
BEGIN;
ALTER TABLE sandbox
    ADD COLUMN IF NOT EXISTS browser_enabled boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS runtime_image text NOT NULL DEFAULT '';
COMMIT;
```

核对存量沙箱为 `browser_enabled = false` 且 `runtime_image = ''`，抽查一个仍保留的普通申请键可返回原回执。两列可随功能关闭继续保留。具备工作区持久化需求的会话启用 `requiredSave`，并确认 Saver、Verifier 和恢复路径可用。能力或浏览器镜像发生变化时，中心回收旧实例，必要保存完成后新实例可自动从检查点恢复。

## 滚动顺序

1. 构建并分发普通 Guard 镜像和浏览器 Guard 镜像。普通镜像使用 [`build-image.sh`](probes/guard-execd/build-image.sh)，浏览器镜像使用 [`build-browser-image.sh`](probes/guard-execd/build-browser-image.sh)。使用匹配节点架构的镜像摘要配置 `GuardImage` 与 `BrowserImage`。浏览器镜像固定 Playwright 版本。构建会校验并应用 Chromium 网络拦截补丁。
2. 暂停接收需要沙箱的任务，排空旧 Worker 和旧沙箱。先让活跃租约完成或按既有流程迁移，再回收空闲实例。需要保存的实例等到检查点验证完成。新版 Center 使用 `kubectl exec -i` 将 JSON 送入 Guard 的 stdin，旧运行时需要先退出调度范围。
3. 执行数据库迁移，滚动更新 API，保持功能关闭。验证普通申请、执行、续租和工作区恢复能使用新版 Guard，检查旧申请键可重放。部署支持新协议的 Worker，确认它在申请时发送 `browserEnabled`，对冷、热实例都发送 `leaseId` 与 `generation`。
4. 部署并验证出口策略。使用新的普通与浏览器 Pod 实测同 Pod shell 无法直连公网、元数据服务或未认证的出口代理，浏览器只能通过认证代理访问允许域，租约结束后连接立即失效。目标 CNI 需要实际执行策略，再进入下一步。
5. 在小范围开启 `[Browser].Enabled = true`。核对 `browser-only` Run 的 `/operations` 返回 403、AllowedDomains 生效、长动作可跨续租、截图发布到工作区的受保护挂载，以及切换镜像后工作区可恢复。通过后扩大范围。

```toml
[Browser]
Enabled = true

[Sandbox]
BrowserImage = "registry.example.com/agentic-guard-browser@sha256:<digest>"
BrowserCPULimit = "2"
BrowserMemoryLimit = "1Gi"
BrowserTmpSizeLimit = "256Mi"
# 代理地址使用不含账号密码的 HTTP(S) URL。
BrowserExternalProxyURL = "https://proxy.example.com:8443"
BrowserExternalProxySecretName = "browser-egress-auth"
BrowserExternalProxySecretKey = "proxy-auth" # 默认值，可省略
```

## 独立出口代理

浏览器租约代理在 Guard 内启动，校验随机凭据、冻结域名规则和明文 HTTP URL。默认内嵌模式会自行解析和拨号。独立模式把校验后的目的地转给 `cmd/browser-egress-proxy`，由出口 Pod 校验 DNS 的全部结果并拨已验证的地址。独立代理使用 `BROWSER_PROXY_USERNAME` 和 `BROWSER_PROXY_PASSWORD` 开启认证，`-max-timeout-sec` 默认 120 秒，对应 135 秒响应头超时。若任何冻结策略允许 HTTP，代理进程也需启用 `-allow-http`。使用可信 TLS 代理入口时通过 `https://` 配置，代理端需有相应的 TLS 终止层。

在沙箱 Pod 所在命名空间创建 Secret，将与独立代理一致的 `username:password` 写入所选键。下例从部署系统提供的凭据文件创建 Secret，文件包含一行凭据且末尾无换行。

```sh
kubectl -n sandbox-center create secret generic browser-egress-auth \
  --from-file=proxy-auth=/path/to/browser-proxy-auth
```

Pod 的 Guard 容器通过 `secretKeyRef` 读取凭据。Guard 在内存中配置独立代理认证，Chromium 只收到本代内嵌代理的随机凭据。代理从明文 HTTP 上游响应剥离 `X-Agentic-Browser-Proxy-Error`。浏览器仅在最终明文 HTTP 响应中检查该头，HTTPS 隧道失败由 Chromium 网络错误报告。

新建和恢复 Pod 都从 workspace 卷独立挂载 `/workspace/.browser-screenshots`。Guard 在发布前核验 `/workspace` 和截图目录的挂载。截图目录为 `0:65534`、`0750`，文件为 `0:65534`、`0640`，工作负载可读取，LayerFS saver 可从同一 workspace 卷归档。绑定子目录时，Guard 可另行写入供展示的副本，并在成功时返回 `displayPath`。

下面的 NetworkPolicy 只放行浏览器沙箱到隔离代理 Pod 的 TCP 8080 出口。示例使用部署时配置的稳定代理地址，以便沙箱无需访问 DNS；生产需验证 CNI 对 Service DNAT 和 Endpoint 的匹配。若同命名空间已有覆盖这些 Pod 的宽松出站策略，需要同步收紧，Kubernetes 会将各策略的允许规则合并。代理命名空间应独立配置入站与出站规则，入站仅允许带浏览器标签的沙箱。代理可访问提供公网解析的可信 DNS 及公网 80、443，仍由代理执行 IP 检查。

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: browser-egress-only
  namespace: sandbox-center
spec:
  podSelector:
    matchLabels:
      sandbox-center/browser: "true"
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: sandbox-egress
          podSelector:
            matchLabels:
              app.kubernetes.io/name: browser-egress-proxy
      ports:
        - protocol: TCP
          port: 8080
```

## 回滚

暂停浏览器任务入口并将 `Browser.Enabled` 设为 `false`。新申请与新动作随即被拒绝。对已有浏览器租约完成交还或回收，等必要保存确认，再移除运行时和代理。回退到旧 Center 时同时核对 Guard 协议版本并排空不兼容实例。保留新增列、历史回执和检查点，以便后续审计和重新启用。
