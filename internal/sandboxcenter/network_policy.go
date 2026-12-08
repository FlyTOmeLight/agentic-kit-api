package sandboxcenter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// NetworkPolicyConfig defines the namespace-wide egress allowances for managed sandboxes.
type NetworkPolicyConfig struct {
	Enabled         bool
	DNS             NetworkPolicyDNSConfig
	BrowserProxy    NetworkPolicyBrowserProxyConfig
	AllowedServices []NetworkPolicyAllowedService
	AllowedCIDRs    []NetworkPolicyAllowedCIDR
}

type NetworkPolicyDNSConfig struct {
	Enabled     bool
	Namespace   string
	PodLabels   map[string]string
	ServerCIDRs []string
}

type NetworkPolicyBrowserProxyConfig struct {
	Namespace string
	PodLabels map[string]string
	CIDRs     []string
	Port      int
}

type NetworkPolicyAllowedService struct {
	Namespace string
	PodLabels map[string]string
	Port      int
	Protocol  string
}

type NetworkPolicyAllowedCIDR struct {
	CIDR   string
	Except []string
	Ports  []NetworkPolicyPort
}

type NetworkPolicyPort struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

const (
	managedByLabel       = "app.kubernetes.io/managed-by"
	componentLabel       = "app.kubernetes.io/component"
	browserLabel         = "sandbox-center/browser"
	sandboxCenterManager = "sandbox-center"
	sandboxComponent     = "sandbox"
)

var (
	dnsLabelPattern     = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$`)
	dnsSubdomainPattern = regexp.MustCompile(
		`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9](?:[-a-z0-9]*[a-z0-9])?)*$`,
	)
	labelNamePattern = regexp.MustCompile(`^[A-Za-z0-9](?:[-_.A-Za-z0-9]*[A-Za-z0-9])?$`)
)

func (c NetworkPolicyConfig) valid(namespace string) error {
	if !c.Enabled {
		return nil
	}
	if !validNetworkPolicyNamespace(namespace) {
		return fmt.Errorf("invalid sandbox namespace %q", namespace)
	}
	if c.DNS.Namespace != "" && !validNetworkPolicyNamespace(c.DNS.Namespace) {
		return fmt.Errorf("DNS: invalid namespace %q", c.DNS.Namespace)
	}
	if err := validateNetworkPolicyLabels(c.DNS.PodLabels); err != nil {
		return fmt.Errorf("DNS: %w", err)
	}
	if err := validateNetworkPolicyHosts(c.DNS.ServerCIDRs); err != nil {
		return fmt.Errorf("DNS.ServerCIDRs: %w", err)
	}
	if err := c.BrowserProxy.valid(); err != nil {
		return fmt.Errorf("BrowserProxy: %w", err)
	}
	if c.DNS.Enabled && c.BrowserProxy.overlapsDNS(c.DNS) {
		return fmt.Errorf(
			"DNS: must not overlap BrowserProxy target on TCP port %d",
			c.BrowserProxy.Port,
		)
	}
	for i, service := range c.AllowedServices {
		if err := validateNetworkPolicyPodPeer(service.Namespace, service.PodLabels); err != nil {
			return fmt.Errorf("AllowedServices[%d]: %w", i, err)
		}
		if err := (NetworkPolicyPort{Port: service.Port, Protocol: service.Protocol}).valid(); err != nil {
			return fmt.Errorf("AllowedServices[%d]: %w", i, err)
		}
		if c.BrowserProxy.overlapsService(service) {
			return fmt.Errorf(
				"AllowedServices[%d]: must not overlap BrowserProxy target on TCP port %d",
				i,
				c.BrowserProxy.Port,
			)
		}
	}
	for i, cidr := range c.AllowedCIDRs {
		if err := cidr.valid(); err != nil {
			return fmt.Errorf("AllowedCIDRs[%d]: %w", i, err)
		}
		if c.BrowserProxy.overlapsCIDR(cidr) {
			return fmt.Errorf(
				"AllowedCIDRs[%d]: must not overlap BrowserProxy CIDR on TCP port %d",
				i,
				c.BrowserProxy.Port,
			)
		}
	}
	return nil
}

func (c NetworkPolicyBrowserProxyConfig) overlapsService(service NetworkPolicyAllowedService) bool {
	if c.Port == 0 || c.Namespace == "" || len(c.PodLabels) == 0 {
		return false
	}
	if service.Namespace != c.Namespace || service.Port != c.Port ||
		networkPolicyProtocol(service.Protocol) != "TCP" {
		return false
	}
	return labelsCanCoexist(service.PodLabels, c.PodLabels)
}

func (c NetworkPolicyBrowserProxyConfig) overlapsDNS(dns NetworkPolicyDNSConfig) bool {
	if c.Port != 53 && c.Port != 5353 {
		return false
	}
	dnsNS := dns.Namespace
	if dnsNS == "" {
		dnsNS = "kube-system"
	}
	dnsLabels := dns.PodLabels
	if len(dns.ServerCIDRs) == 0 && len(dnsLabels) == 0 {
		dnsLabels = map[string]string{"k8s-app": "kube-dns"}
	}
	if c.Namespace != "" && len(c.PodLabels) > 0 && len(dnsLabels) > 0 &&
		c.Namespace == dnsNS && labelsCanCoexist(dnsLabels, c.PodLabels) {
		return true
	}
	for _, proxyCIDR := range c.CIDRs {
		if slices.Contains(dns.ServerCIDRs, proxyCIDR) {
			return true
		}
	}
	return false
}

func (c NetworkPolicyBrowserProxyConfig) overlapsCIDR(block NetworkPolicyAllowedCIDR) bool {
	if c.Port == 0 || len(c.CIDRs) == 0 {
		return false
	}
	allowsProxyPort := len(block.Ports) == 0
	for _, p := range block.Ports {
		if p.Port == c.Port && networkPolicyProtocol(p.Protocol) == "TCP" {
			allowsProxyPort = true
			break
		}
	}
	if !allowsProxyPort {
		return false
	}
	allowedPrefix, err := parseNetworkPolicyCIDR(block.CIDR)
	if err != nil {
		return false
	}
	exceptPrefixes := make([]netip.Prefix, 0, len(block.Except))
	for _, ex := range block.Except {
		if p, pErr := parseNetworkPolicyCIDR(ex); pErr == nil {
			exceptPrefixes = append(exceptPrefixes, p)
		}
	}
	for _, proxyCIDR := range c.CIDRs {
		proxyPrefix, pErr := parseNetworkPolicyCIDR(proxyCIDR)
		if pErr != nil || !allowedPrefix.Contains(proxyPrefix.Addr()) {
			continue
		}
		excluded := false
		for _, ex := range exceptPrefixes {
			if ex.Contains(proxyPrefix.Addr()) {
				excluded = true
				break
			}
		}
		if !excluded {
			return true
		}
	}
	return false
}

// labelsCanCoexist reports whether two Kubernetes matchLabels selectors can
// match the same Pod (i.e. they have no conflicting value on any shared key).
func labelsCanCoexist(a, b map[string]string) bool {
	for k, va := range a {
		if vb, ok := b[k]; ok && va != vb {
			return false
		}
	}
	return true
}

func (c NetworkPolicyBrowserProxyConfig) valid() error {
	hasPodPeer := c.Namespace != "" || len(c.PodLabels) != 0
	if hasPodPeer {
		if err := validateNetworkPolicyPodPeer(c.Namespace, c.PodLabels); err != nil {
			return err
		}
	}
	if err := validateNetworkPolicyHosts(c.CIDRs); err != nil {
		return err
	}
	if !hasPodPeer && len(c.CIDRs) == 0 {
		if c.Port != 0 {
			return errors.New("port requires a namespace and pod labels or at least one CIDR")
		}
		return nil
	}
	return (NetworkPolicyPort{Port: c.Port}).valid()
}

func (c NetworkPolicyAllowedCIDR) valid() error {
	prefix, err := parseNetworkPolicyCIDR(c.CIDR)
	if err != nil {
		return err
	}
	for _, excluded := range c.Except {
		exception, err := parseNetworkPolicyCIDR(excluded)
		if err != nil {
			return fmt.Errorf("except: %w", err)
		}
		if prefix.Bits() >= exception.Bits() || !prefix.Contains(exception.Addr()) {
			return fmt.Errorf("except CIDR %q must be strictly contained in %q", excluded, c.CIDR)
		}
	}
	for _, port := range c.Ports {
		if err := port.valid(); err != nil {
			return err
		}
	}
	return nil
}

func (p NetworkPolicyPort) valid() error {
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("port %d must be between 1 and 65535", p.Port)
	}
	switch p.Protocol {
	case "", "TCP", "UDP":
		return nil
	default:
		return fmt.Errorf("protocol %q must be TCP or UDP", p.Protocol)
	}
}

func parseNetworkPolicyCIDR(value string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(value)
	if err != nil || !prefix.Addr().Is4() || prefix.Masked() != prefix || prefix.String() != value {
		return netip.Prefix{}, fmt.Errorf("CIDR %q must be a canonical IPv4 prefix", value)
	}
	return prefix, nil
}

func validateNetworkPolicyHosts(cidrs []string) error {
	for _, cidr := range cidrs {
		prefix, err := parseNetworkPolicyCIDR(cidr)
		if err != nil {
			return err
		}
		if prefix.Bits() != 32 {
			return fmt.Errorf("CIDR %q must be an IPv4 /32", cidr)
		}
	}
	return nil
}

func validNetworkPolicyNamespace(namespace string) bool {
	return len(namespace) <= 63 && dnsLabelPattern.MatchString(namespace)
}

func validateNetworkPolicyPodPeer(namespace string, labels map[string]string) error {
	if !validNetworkPolicyNamespace(namespace) {
		return fmt.Errorf("invalid namespace %q", namespace)
	}
	if len(labels) == 0 {
		return errors.New("pod labels are required")
	}
	return validateNetworkPolicyLabels(labels)
}

func validateNetworkPolicyLabels(labels map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		prefix, name, qualified := strings.Cut(key, "/")
		if !qualified {
			name = prefix
		}
		if qualified && (len(prefix) > 253 || !dnsSubdomainPattern.MatchString(prefix)) ||
			len(name) > 63 || !labelNamePattern.MatchString(name) {
			return fmt.Errorf("invalid pod label key %q", key)
		}
		value := labels[key]
		if value != "" && (len(value) > 63 || !labelNamePattern.MatchString(value)) {
			return fmt.Errorf("invalid pod label value for %q", key)
		}
	}
	return nil
}

type networkPolicyManifest struct {
	APIVersion string                `json:"apiVersion"`
	Kind       string                `json:"kind"`
	Metadata   networkPolicyMetadata `json:"metadata"`
	Spec       networkPolicySpec     `json:"spec"`
}

type networkPolicyMetadata struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels"`
}

type networkPolicySpec struct {
	PodSelector networkPolicySelector     `json:"podSelector"`
	PolicyTypes []string                  `json:"policyTypes"`
	Ingress     *[]struct{}               `json:"ingress,omitempty"`
	Egress      []networkPolicyEgressRule `json:"egress"`
}

type networkPolicySelector struct {
	MatchLabels map[string]string `json:"matchLabels"`
}

type networkPolicyEgressRule struct {
	To    []networkPolicyPeer `json:"to"`
	Ports []NetworkPolicyPort `json:"ports,omitempty"`
}

type networkPolicyPeer struct {
	NamespaceSelector *networkPolicySelector `json:"namespaceSelector,omitempty"`
	PodSelector       *networkPolicySelector `json:"podSelector,omitempty"`
	IPBlock           *networkPolicyIPBlock  `json:"ipBlock,omitempty"`
}

type networkPolicyIPBlock struct {
	CIDR   string   `json:"cidr"`
	Except []string `json:"except,omitempty"`
}

func (c NetworkPolicyConfig) manifests(namespace string) []networkPolicyManifest {
	newPolicy := func(name string, labels map[string]string, egress []networkPolicyEgressRule) networkPolicyManifest {
		labels[managedByLabel] = sandboxCenterManager
		return networkPolicyManifest{
			APIVersion: "networking.k8s.io/v1",
			Kind:       "NetworkPolicy",
			Metadata: networkPolicyMetadata{
				Name:      name,
				Namespace: namespace,
				Labels: map[string]string{
					managedByLabel:              sandboxCenterManager,
					"app.kubernetes.io/part-of": "agentic-sandbox",
				},
			},
			Spec: networkPolicySpec{
				PodSelector: networkPolicySelector{MatchLabels: labels},
				PolicyTypes: []string{"Egress"},
				Egress:      egress,
			},
		}
	}
	deny := newPolicy("sandbox-center-default-deny", map[string]string{}, []networkPolicyEgressRule{})
	deny.Spec.PolicyTypes = []string{"Ingress", "Egress"}
	deny.Spec.Ingress = &[]struct{}{}

	return []networkPolicyManifest{
		deny,
		newPolicy(
			"sandbox-center-egress-allow",
			map[string]string{componentLabel: sandboxComponent},
			c.sandboxEgress(),
		),
		newPolicy("sandbox-center-browser-egress", map[string]string{
			componentLabel: sandboxComponent,
			browserLabel:   "true",
		}, c.BrowserProxy.egress()),
	}
}

func (c NetworkPolicyConfig) sandboxEgress() []networkPolicyEgressRule {
	rules := make([]networkPolicyEgressRule, 0, 1+len(c.AllowedServices)+len(c.AllowedCIDRs))
	if c.DNS.Enabled {
		rules = append(rules, c.DNS.egress())
	}
	services := slices.Clone(c.AllowedServices)
	slices.SortFunc(services, func(a, b NetworkPolicyAllowedService) int {
		if order := cmp.Compare(a.Namespace, b.Namespace); order != 0 {
			return order
		}
		if order := compareNetworkPolicyLabels(a.PodLabels, b.PodLabels); order != 0 {
			return order
		}
		return compareNetworkPolicyPorts(
			NetworkPolicyPort{Port: a.Port, Protocol: a.Protocol},
			NetworkPolicyPort{Port: b.Port, Protocol: b.Protocol},
		)
	})
	for _, service := range services {
		rules = append(rules, networkPolicyEgressRule{
			To: []networkPolicyPeer{networkPolicyPodPeer(service.Namespace, service.PodLabels)},
			Ports: []NetworkPolicyPort{
				{Port: service.Port, Protocol: networkPolicyProtocol(service.Protocol)},
			},
		})
	}
	cidrRules := make([]networkPolicyEgressRule, 0, len(c.AllowedCIDRs))
	for _, block := range c.AllowedCIDRs {
		ports := slices.Clone(block.Ports)
		for i := range ports {
			ports[i].Protocol = networkPolicyProtocol(ports[i].Protocol)
		}
		slices.SortFunc(ports, compareNetworkPolicyPorts)
		cidrRules = append(cidrRules, networkPolicyEgressRule{
			To: []networkPolicyPeer{{IPBlock: &networkPolicyIPBlock{
				CIDR:   block.CIDR,
				Except: sortedNetworkPolicyCIDRs(block.Except),
			}}},
			Ports: ports,
		})
	}
	slices.SortFunc(cidrRules, func(a, b networkPolicyEgressRule) int {
		left, right := a.To[0].IPBlock, b.To[0].IPBlock
		if order := cmp.Compare(left.CIDR, right.CIDR); order != 0 {
			return order
		}
		if order := slices.Compare(left.Except, right.Except); order != 0 {
			return order
		}
		return slices.CompareFunc(a.Ports, b.Ports, compareNetworkPolicyPorts)
	})
	return append(rules, cidrRules...)
}

func (c NetworkPolicyDNSConfig) egress() networkPolicyEgressRule {
	if c.Namespace == "" {
		c.Namespace = "kube-system"
	}
	if len(c.ServerCIDRs) == 0 && len(c.PodLabels) == 0 {
		c.PodLabels = map[string]string{"k8s-app": "kube-dns"}
	}
	return networkPolicyEgressRule{
		To: networkPolicyPeers(c.Namespace, c.PodLabels, c.ServerCIDRs),
		Ports: []NetworkPolicyPort{
			{Port: 53, Protocol: "UDP"},
			{Port: 53, Protocol: "TCP"},
			{Port: 5353, Protocol: "UDP"},
			{Port: 5353, Protocol: "TCP"},
		},
	}
}

func (c NetworkPolicyBrowserProxyConfig) egress() []networkPolicyEgressRule {
	if c.Port == 0 {
		return []networkPolicyEgressRule{}
	}
	return []networkPolicyEgressRule{{
		To:    networkPolicyPeers(c.Namespace, c.PodLabels, c.CIDRs),
		Ports: []NetworkPolicyPort{{Port: c.Port, Protocol: "TCP"}},
	}}
}

func networkPolicyPeers(namespace string, labels map[string]string, cidrs []string) []networkPolicyPeer {
	peers := make([]networkPolicyPeer, 0, 1+len(cidrs))
	if len(labels) != 0 {
		peers = append(peers, networkPolicyPodPeer(namespace, labels))
	}
	for _, cidr := range sortedNetworkPolicyCIDRs(cidrs) {
		peers = append(peers, networkPolicyPeer{IPBlock: &networkPolicyIPBlock{CIDR: cidr}})
	}
	return peers
}

func networkPolicyPodPeer(namespace string, labels map[string]string) networkPolicyPeer {
	return networkPolicyPeer{
		NamespaceSelector: &networkPolicySelector{MatchLabels: map[string]string{
			"kubernetes.io/metadata.name": namespace,
		}},
		PodSelector: &networkPolicySelector{MatchLabels: labels},
	}
}

func sortedNetworkPolicyCIDRs(cidrs []string) []string {
	sorted := slices.Clone(cidrs)
	slices.Sort(sorted)
	return sorted
}

func compareNetworkPolicyLabels(a, b map[string]string) int {
	left, right := slices.Sorted(maps.Keys(a)), slices.Sorted(maps.Keys(b))
	if order := slices.Compare(left, right); order != 0 {
		return order
	}
	for _, key := range left {
		if order := cmp.Compare(a[key], b[key]); order != 0 {
			return order
		}
	}
	return 0
}

func compareNetworkPolicyPorts(a, b NetworkPolicyPort) int {
	return cmp.Or(
		cmp.Compare(a.Port, b.Port),
		cmp.Compare(networkPolicyProtocol(a.Protocol), networkPolicyProtocol(b.Protocol)),
	)
}

func networkPolicyProtocol(protocol string) string {
	if protocol == "" {
		return "TCP"
	}
	return protocol
}

type networkPolicyApply struct {
	name string
	body []byte
}

// WithCheckpoints copies the Provider config. The copies share the policies
// and their synchronization state because they target the same namespace.
type networkPolicyState struct {
	networkPolicies     []networkPolicyApply
	netPolicyMu         sync.Mutex
	allowPoliciesSynced bool
}

// compileNetworkPolicies snapshots validated config as manifests for this provider.
func (c NetworkPolicyConfig) compileNetworkPolicies(namespace string) (*networkPolicyState, error) {
	if !c.Enabled {
		return nil, nil
	}
	manifests := c.manifests(namespace)
	policies := make([]networkPolicyApply, 0, len(manifests))
	for _, manifest := range manifests {
		body, err := json.Marshal(manifest)
		if err != nil {
			return nil, err
		}
		policies = append(policies, networkPolicyApply{name: manifest.Metadata.Name, body: body})
	}
	return &networkPolicyState{networkPolicies: policies}, nil
}

// EnsureNetworkPolicies reapplies all managed policies in deny-before-allow order.
func (p *Provider) EnsureNetworkPolicies(ctx context.Context) error {
	return p.applyNetworkPolicies(ctx, true)
}

// EnsureDefaultDenyNetworkPolicy reapplies the config-invariant default-deny policy
// before creating checkpoint/saver/verifier Pods without overwriting allow policies
// that a newer rolling replica may have tightened.
func (p *Provider) EnsureDefaultDenyNetworkPolicy(ctx context.Context) error {
	if !p.cfg.NetworkPolicy.Enabled {
		return nil
	}
	if p.networkPolicyState == nil || len(p.networkPolicies) == 0 {
		return errors.New("sandbox network policies are not initialized")
	}
	p.netPolicyMu.Lock()
	defer p.netPolicyMu.Unlock()
	deny := p.networkPolicies[0]
	if _, err := p.kubectl(ctx, deny.body, "apply", "-f", "-"); err != nil {
		return fmt.Errorf("apply NetworkPolicy %s: %w", deny.name, err)
	}
	return nil
}

// ensureNetworkPoliciesForProvision always reapplies the config-invariant
// default-deny policy before every Pod creation (protecting against deleted or
// recreated namespaces) while only applying allow policies on initial sync so
// draining old replicas cannot re-open revoked rules during rolling updates.
func (p *Provider) ensureNetworkPoliciesForProvision(ctx context.Context) error {
	return p.applyNetworkPolicies(ctx, false)
}

func (p *Provider) applyNetworkPolicies(ctx context.Context, forceAllow bool) error {
	if !p.cfg.NetworkPolicy.Enabled {
		return nil
	}
	if p.networkPolicyState == nil || len(p.networkPolicies) == 0 {
		return errors.New("sandbox network policies are not initialized")
	}
	p.netPolicyMu.Lock()
	defer p.netPolicyMu.Unlock()
	applyAll := forceAllow || !p.allowPoliciesSynced
	count := 1
	if applyAll {
		count = len(p.networkPolicies)
	}
	for _, policy := range p.networkPolicies[:count] {
		if _, err := p.kubectl(ctx, policy.body, "apply", "-f", "-"); err != nil {
			return fmt.Errorf("apply NetworkPolicy %s: %w", policy.name, err)
		}
	}
	if applyAll {
		p.allowPoliciesSynced = true
	}
	return nil
}
