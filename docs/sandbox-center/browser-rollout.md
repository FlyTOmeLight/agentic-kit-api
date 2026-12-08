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
4. 部署并验证出口策略。可以启用下文的 Sandbox Center 自动管理，也可以由集群运维负责策略。使用新的普通与浏览器 Pod 实测同 Pod shell 无法直连公网、元数据服务或未认证的出口代理，浏览器只能通过认证代理访问允许域，租约结束后连接立即失效。目标 CNI 需要实际执行策略，再进入下一步。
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

## Sandbox Center 自动管理 NetworkPolicy

`[Sandbox.NetworkPolicy]` 默认关闭。开启后，API 启动保存协调器前先按顺序下发全部三个策略（先默认拒绝、再放行）；运行期每次创建 Sandbox Pod 前会确保初始同步已完成并重新应用 `sandbox-center-default-deny`，每次创建 Saver / Verifier Pod 前也会重新应用 `sandbox-center-default-deny`，策略下发失败即拒绝创建 Pod，且不会在滚动更新期间由旧副本回写已被新副本收紧的放行规则。

| 策略 | 生效范围 |
| --- | --- |
| `sandbox-center-default-deny` | 禁止所有受管 Sandbox、Saver 和 Verifier Pod 的入站和出站 |
| `sandbox-center-egress-allow` | 允许普通和浏览器沙箱访问显式配置的 DNS、服务和 CIDR |
| `sandbox-center-browser-egress` | 额外允许浏览器沙箱访问指定出口代理 |

在目标 Sandbox namespace 的 Role 中加入以下最小权限，再通过同 namespace 的 RoleBinding 授给 Center 的 kubectl 身份。

```yaml
- apiGroups: ["networking.k8s.io"]
  resources: ["networkpolicies"]
  verbs: ["get", "list", "create", "patch", "update"]
```

按实际部署选择所需的放行项。下例中的服务和地址是配置示例，启用时只保留可信目的地。使用代理 Pod 选择器时，`Port` 填目标 Pod 的 TCP 端口，也可以使用 `CIDRs` 指定代理地址。若代理 URL 使用主机名，需确保沙箱能访问解析该名称的 DNS。

```toml
[Sandbox.NetworkPolicy]
Enabled = true

[Sandbox.NetworkPolicy.DNS]
Enabled = true
Namespace = "kube-system"
PodLabels = [{ Key = "k8s-app", Value = "kube-dns" }]
# 使用 NodeLocal DNS 时可指定其实际地址，按需保留上面的 PodLabels。
# ServerCIDRs = ["169.254.20.10/32"]

[Sandbox.NetworkPolicy.BrowserProxy]
Namespace = "sandbox-egress"
PodLabels = [{ Key = "app.kubernetes.io/name", Value = "browser-egress-proxy" }]
Port = 8080
# CIDRs = ["192.0.2.10/32"]

[[Sandbox.NetworkPolicy.AllowedServices]]
Namespace = "sandbox-services"
PodLabels = [{ Key = "app.kubernetes.io/name", Value = "package-mirror" }]
Port = 443
Protocol = "TCP"

[[Sandbox.NetworkPolicy.AllowedCIDRs]]
CIDR = "192.0.2.0/24"
Except = ["192.0.2.128/25"]
Ports = [{ Port = 443, Protocol = "TCP" }]
```

使用 `Key`、`Value` 条目填写标签，配置加载时会保留标签键的大小写。DNS 命名空间默认为 `kube-system`，未设置 `PodLabels` 和 `ServerCIDRs` 时使用 `k8s-app=kube-dns` 匹配 DNS Pod。仅配置 `ServerCIDRs` 时只放行指定地址。DNS 放行 TCP 和 UDP 的 53、5353 端口。DNS 和代理的 CIDR 只接受 IPv4 `/32`。服务和 CIDR 端口的协议省略时使用 TCP，CIDR 省略整个 `Ports` 列表时放行该网段的所有端口。

静态校验会拦截 `AllowedServices`、`AllowedCIDRs`、`DNS` 与 `BrowserProxy` 在同种定位方式（标签或 CIDR）及端口上的重叠，但无法离线映射跨命名空间 Pod 标签与 Pod IP 的对应关系；因此当 `BrowserProxy` 仅用 `CIDRs`（或仅用 `PodLabels`）指定时，运维需确认另一类通用放行项未指向同一代理 Pod。

删除或收紧放行项后，滚动更新 API 会通过新副本启动重新下发策略（空列表会清除该策略此前配置的放行项）。多副本滚动期间若旧配置副本发生重启，其启动钩子可能短暂回写旧放行规则；收紧放行项时应等待旧副本全部退出并核对集群中 `sandbox-center-egress-allow` 与 `sandbox-center-browser-egress` 清单（若期间发生旧副本重启，待旧副本清零后重启任一新副本即可覆盖为最新策略；强变更审计场景也可改由集群运维/GitOps 统一托管）。

旧沙箱 Pod 缺少 `component=sandbox` 标签，开启前按滚动步骤排空并重建。首次下发后，继续暂停租户任务入口，直到验证 CNI 已执行策略。Kubernetes API 接受策略后，CNI 仍可能在同步。上线前还需验证 Service DNAT 与 Endpoint 的匹配，并检查目标 namespace 中已有策略，因为 Kubernetes 会合并覆盖同一 Pod 的策略允许规则。[Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/#pod-lifecycle)

代理 namespace 应独立配置入站与出站规则，入站仅允许带浏览器标签的沙箱。代理可访问提供公网解析的可信 DNS 及公网 80、443，仍由代理执行 IP 检查。

由集群运维管理策略时，可参考以下浏览器代理放行规则，并同时部署受管 Pod 的默认拒绝策略。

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

关闭 `Sandbox.NetworkPolicy.Enabled` 会停止自动同步，集群中已下发的策略仍继续生效。需要移除或替换这些策略时，由集群运维在流量切换时处理。
