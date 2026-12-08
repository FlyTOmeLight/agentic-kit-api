package sandboxcenter

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
)

func TestNetworkPolicyConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		change  func(*K8sConfig)
		wantErr string
	}{
		{name: "all rules", change: func(*K8sConfig) {}},
		{name: "disabled skips network validation", change: func(c *K8sConfig) {
			c.NetworkPolicy.Enabled = false
			c.NetworkPolicy.AllowedCIDRs[0].CIDR = "invalid"
		}},
		{name: "empty base rules", change: func(c *K8sConfig) {
			c.NetworkPolicy = NetworkPolicyConfig{Enabled: true}
		}},
		{name: "dns defaults", change: func(c *K8sConfig) {
			c.NetworkPolicy.DNS = NetworkPolicyDNSConfig{Enabled: true}
		}},
		{name: "dns host only", change: func(c *K8sConfig) { c.NetworkPolicy.DNS.PodLabels = nil }},
		{name: "proxy host only", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy.Namespace = ""
			c.NetworkPolicy.BrowserProxy.PodLabels = nil
		}},
		{name: "proxy pod only on max port", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy.CIDRs = nil
			c.NetworkPolicy.BrowserProxy.Port = 65535
		}},
		{name: "valid qualified label with empty value and minimum port", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].PodLabels = map[string]string{"example.test/Role_1.A": ""}
			c.NetworkPolicy.AllowedServices[0].Port = 1
		}},
		{
			name: "invalid sandbox namespace", change: func(c *K8sConfig) { c.Namespace = "sandbox.test" },
			wantErr: "sandbox namespace",
		},
		{
			name:    "invalid dns namespace",
			change:  func(c *K8sConfig) { c.NetworkPolicy.DNS.Namespace = "Kube_System" },
			wantErr: "namespace",
		},
		{name: "dns not host CIDR", change: func(c *K8sConfig) {
			c.NetworkPolicy.DNS.ServerCIDRs = []string{"169.254.20.0/24"}
		}, wantErr: "/32"},
		{name: "dns IPv6 host", change: func(c *K8sConfig) {
			c.NetworkPolicy.DNS.ServerCIDRs = []string{"::1/128"}
		}, wantErr: "canonical IPv4"},
		{name: "dns invalid label", change: func(c *K8sConfig) {
			c.NetworkPolicy.DNS.PodLabels = map[string]string{"": ""}
		}, wantErr: "label key"},
		{name: "proxy namespace without labels", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy.PodLabels = nil
		}, wantErr: "pod labels"},
		{name: "proxy labels without namespace", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy.Namespace = ""
		}, wantErr: "namespace"},
		{name: "proxy port without peer", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy = NetworkPolicyBrowserProxyConfig{Port: 8080}
		}, wantErr: "requires"},
		{name: "proxy peer without port", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy.Port = 0
		}, wantErr: "port"},
		{
			name:    "proxy negative port",
			change:  func(c *K8sConfig) { c.NetworkPolicy.BrowserProxy.Port = -1 },
			wantErr: "port",
		},
		{name: "proxy not host CIDR", change: func(c *K8sConfig) {
			c.NetworkPolicy.BrowserProxy.CIDRs = []string{"192.0.2.0/24"}
		}, wantErr: "/32"},
		{name: "invalid service namespace", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].Namespace = strings.Repeat("a", 64)
		}, wantErr: "namespace"},
		{name: "empty service labels", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].PodLabels = map[string]string{}
		}, wantErr: "pod labels"},
		{name: "invalid label prefix", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].PodLabels = map[string]string{"EXAMPLE.test/role": "good"}
		}, wantErr: "label key"},
		{name: "invalid label name", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].PodLabels = map[string]string{
				"example.test/role/more": "good",
			}
		}, wantErr: "label key"},
		{name: "invalid label value", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].PodLabels = map[string]string{"example.test/role": "bad."}
		}, wantErr: "label value"},
		{name: "service port above maximum", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].Port = 65536
		}, wantErr: "port"},
		{name: "service protocol must be uppercase", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedServices[0].Protocol = "tcp"
		}, wantErr: "protocol"},
		{
			name:    "CIDR with host bits",
			change:  func(c *K8sConfig) { c.NetworkPolicy.AllowedCIDRs[0].CIDR = "192.0.2.1/24" },
			wantErr: "canonical IPv4",
		},
		{name: "CIDR with IPv4 mapped IPv6", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedCIDRs[0].CIDR = "::ffff:192.0.2.1/128"
		}, wantErr: "canonical IPv4"},
		{name: "exception with host bits", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedCIDRs[0].Except = []string{"192.0.2.129/25"}
		}, wantErr: "canonical IPv4"},
		{name: "exception outside CIDR", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedCIDRs[0].Except = []string{"198.51.100.0/25"}
		}, wantErr: "strictly contained"},
		{name: "exception equals CIDR", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedCIDRs[0].Except = []string{c.NetworkPolicy.AllowedCIDRs[0].CIDR}
		}, wantErr: "strictly contained"},
		{name: "exception covers CIDR", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedCIDRs[0].Except = []string{"192.0.0.0/16"}
		}, wantErr: "strictly contained"},
		{
			name:    "invalid block port",
			change:  func(c *K8sConfig) { c.NetworkPolicy.AllowedCIDRs[0].Ports[0].Port = 0 },
			wantErr: "port",
		},
		{name: "invalid block protocol", change: func(c *K8sConfig) {
			c.NetworkPolicy.AllowedCIDRs[0].Ports[0].Protocol = "SCTP"
		}, wantErr: "protocol"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := networkPolicyTestConfig()
			tt.change(&cfg)
			_, err := NewProvider(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewProvider error = %v, want ErrInvalidInput containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNetworkPolicyManifests(t *testing.T) {
	cfg := networkPolicyTestConfig()
	provider, err := NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	policies := provider.networkPolicies
	if len(policies) != 3 {
		t.Fatalf("got %d policies, want 3", len(policies))
	}
	wantSpecs := []string{
		`{"podSelector":{"matchLabels":{"app.kubernetes.io/managed-by":"sandbox-center"}},
		"policyTypes":["Ingress","Egress"],"ingress":[],"egress":[]}`,
		`{"podSelector":{"matchLabels":{"app.kubernetes.io/managed-by":"sandbox-center","app.kubernetes.io/component":"sandbox"}},
		"policyTypes":["Egress"],"egress":[
			{"to":[
				{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},
				"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}},
				{"ipBlock":{"cidr":"169.254.20.10/32"}},{"ipBlock":{"cidr":"169.254.20.11/32"}}
			],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53},
				{"protocol":"UDP","port":5353},{"protocol":"TCP","port":5353}]},
			{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"a-services"}},
				"podSelector":{"matchLabels":{"app":"mirror"}}}],"ports":[{"protocol":"TCP","port":443}]},
			{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"z-services"}},
				"podSelector":{"matchLabels":{"app":"cache"}}}],"ports":[{"protocol":"UDP","port":11211}]},
			{"to":[{"ipBlock":{"cidr":"192.0.2.0/24","except":["192.0.2.128/26","192.0.2.192/26"]}}],
				"ports":[{"protocol":"TCP","port":443},{"protocol":"UDP","port":5353}]},
			{"to":[{"ipBlock":{"cidr":"198.51.100.0/24"}}]}
		]}`,
		`{"podSelector":{"matchLabels":{"app.kubernetes.io/managed-by":"sandbox-center",
			"app.kubernetes.io/component":"sandbox","sandbox-center/browser":"true"}},
		"policyTypes":["Egress"],"egress":[{"to":[
			{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"egress"}},
			"podSelector":{"matchLabels":{"app":"proxy"}}},
			{"ipBlock":{"cidr":"192.0.2.10/32"}},{"ipBlock":{"cidr":"192.0.2.11/32"}}
		],"ports":[{"protocol":"TCP","port":8080}]}]}`,
	}
	for i, name := range []string{"sandbox-center-default-deny", "sandbox-center-egress-allow", "sandbox-center-browser-egress"} {
		want := `{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"` + name +
			`","namespace":"sandbox-test","labels":{"app.kubernetes.io/managed-by":"sandbox-center",
			"app.kubernetes.io/part-of":"agentic-sandbox"}},"spec":` + wantSpecs[i] + `}`
		assertNetworkPolicyJSON(t, policies[i].body, want)
	}

	// Permuting each list must leave the exact apply payloads unchanged.
	slices.Reverse(cfg.NetworkPolicy.DNS.ServerCIDRs)
	slices.Reverse(cfg.NetworkPolicy.BrowserProxy.CIDRs)
	slices.Reverse(cfg.NetworkPolicy.AllowedServices)
	slices.Reverse(cfg.NetworkPolicy.AllowedCIDRs[0].Except)
	slices.Reverse(cfg.NetworkPolicy.AllowedCIDRs[0].Ports)
	slices.Reverse(cfg.NetworkPolicy.AllowedCIDRs)
	reordered, err := NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(policies, reordered.networkPolicies) {
		t.Fatal("manifest bytes depend on the order of equivalent allowlists")
	}

	// The existing checkpoint roles match default deny, and neither matches an allow selector.
	for _, pod := range []struct {
		labels map[string]string
		want   [3]bool
	}{
		{labels: podLabelsForTest(provider.podManifest(Sandbox{ID: "code"}, admissionRequest{})), want: [3]bool{true, true, false}},
		{labels: podLabelsForTest(provider.podManifest(Sandbox{ID: "browser", BrowserEnabled: true}, admissionRequest{})), want: [3]bool{true, true, true}},
		{labels: saverPodManifest(Sandbox{ID: "code"}, CheckpointConfig{})["metadata"].(map[string]any)["labels"].(map[string]string), want: [3]bool{true}},
		{labels: checkpointVerifierManifest(Sandbox{ID: "code"}, CheckpointConfig{}, "")["metadata"].(map[string]any)["labels"].(map[string]string), want: [3]bool{true}},
		{labels: map[string]string{"app.kubernetes.io/component": "sandbox"}, want: [3]bool{}},
	} {
		manifests := cfg.NetworkPolicy.manifests(cfg.Namespace)
		for i, manifest := range manifests {
			matches := true
			for key, value := range manifest.Spec.PodSelector.MatchLabels {
				matches = matches && pod.labels[key] == value
			}
			if matches != pod.want[i] {
				t.Errorf(
					"labels %v match %s = %t, want %t",
					pod.labels,
					manifest.Metadata.Name,
					matches,
					pod.want[i],
				)
			}
		}
	}
	disabledProvider := newNetworkPolicyTestProvider(t, false)
	if labels := podLabelsForTest(
		disabledProvider.podManifest(Sandbox{ID: "plain"}, admissionRequest{}),
	); labels[componentLabel] != "" {
		t.Fatalf("disabled NetworkPolicy must not add %s label: %v", componentLabel, labels)
	}
}

func TestNetworkPolicyEmptyRulesAndDNSDefaults(t *testing.T) {
	for _, tt := range []struct {
		name    string
		dns     NetworkPolicyDNSConfig
		wantDNS string
	}{
		{name: "empty", wantDNS: "[]"},
		{
			name: "default DNS", dns: NetworkPolicyDNSConfig{Enabled: true},
			wantDNS: `[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},
			"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],
			"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53},
			{"protocol":"UDP","port":5353},{"protocol":"TCP","port":5353}]}]`,
		},
		{name: "DNS only uses requested host", dns: NetworkPolicyDNSConfig{
			Enabled: true, ServerCIDRs: []string{"169.254.20.10/32"},
		}, wantDNS: `[{"to":[{"ipBlock":{"cidr":"169.254.20.10/32"}}],
			"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53},
			{"protocol":"UDP","port":5353},{"protocol":"TCP","port":5353}]}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := networkPolicyTestConfig()
			cfg.NetworkPolicy = NetworkPolicyConfig{Enabled: true, DNS: tt.dns}
			p, err := NewProvider(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range []string{"[]", tt.wantDNS, "[]"} {
				var body struct {
					Spec struct {
						Egress json.RawMessage
					}
				}
				if err := json.Unmarshal(p.networkPolicies[i].body, &body); err != nil {
					t.Fatal(err)
				}
				assertNetworkPolicyJSON(t, body.Spec.Egress, want)
			}
		})
	}
}

func TestNetworkPolicyTOMLConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.toml")
	data := `AppName = "agentic-kit-api"
AppCode = 100
RunMode = "release"
[DB]
Driver = "PostgreSQL"
DSN = "postgres://test:test@localhost/test"

[Sandbox.NetworkPolicy]
Enabled = true

[Sandbox.NetworkPolicy.DNS]
Enabled = true
ServerCIDRs = ["169.254.20.10/32"]

[Sandbox.NetworkPolicy.BrowserProxy]
Namespace = "egress"
PodLabels = [{ Key = "example.test/ProxyRole", Value = "Browser" }]
Port = 8080

[[Sandbox.NetworkPolicy.AllowedServices]]
Namespace = "services"
PodLabels = [{ Key = "role", Value = "mirror" }]
Port = 443
Protocol = "TCP"

[[Sandbox.NetworkPolicy.AllowedCIDRs]]
CIDR = "192.0.2.0/24"
Except = ["192.0.2.128/25"]
Ports = [{ Port = 53, Protocol = "UDP" }]
`
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	want := config.SandboxNetworkPolicyConfig{
		Enabled: true,
		DNS: config.SandboxNetworkPolicyDNSConfig{
			Enabled: true, ServerCIDRs: []string{"169.254.20.10/32"},
		},
		BrowserProxy: config.SandboxNetworkPolicyBrowserProxyConfig{
			Namespace: "egress",
			Port:      8080,
			PodLabels: []config.SandboxNetworkPolicyPodLabel{
				{Key: "example.test/ProxyRole", Value: "Browser"},
			},
		},
		AllowedServices: []config.SandboxNetworkPolicyAllowedService{{
			Namespace: "services", Port: 443, Protocol: "TCP",
			PodLabels: []config.SandboxNetworkPolicyPodLabel{{Key: "role", Value: "mirror"}},
		}},
		AllowedCIDRs: []config.SandboxNetworkPolicyAllowedCIDR{{
			CIDR: "192.0.2.0/24", Except: []string{"192.0.2.128/25"},
			Ports: []config.SandboxNetworkPolicyPort{{Port: 53, Protocol: "UDP"}},
		}},
	}
	if !reflect.DeepEqual(cfg.Sandbox.NetworkPolicy, want) {
		t.Fatalf("decoded Sandbox.NetworkPolicy = %#v, want %#v", cfg.Sandbox.NetworkPolicy, want)
	}

	// Singular Port/Protocol on AllowedCIDRs must fail closed instead of silently creating an all-ports rule.
	// Singular Port/Protocol on AllowedCIDRs (including explicit zero/empty values)
	// must fail closed instead of silently creating an all-ports rule.
	for _, snippet := range []string{
		"Port = 443",
		"Port = 0",
		`Protocol = ""`,
		`Protocol = "TCP"`,
	} {
		badPath := filepath.Join(t.TempDir(), "bad.toml")
		badTOML := `
AppName = "agentic-kit-api"
AppCode = 100
RunMode = "test"

[DB]
Driver = "PostgreSQL"
DSN = "postgres://example/test"

[Sandbox.NetworkPolicy]
Enabled = true

[[Sandbox.NetworkPolicy.AllowedCIDRs]]
CIDR = "192.0.2.0/24"
` + snippet + "\n"
		if err := os.WriteFile(badPath, []byte(badTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(
			badPath,
		); err == nil ||
			!strings.Contains(err.Error(), "singular Port/Protocol") {
			t.Fatalf("snippet %q: expected singular Port/Protocol rejection, got %v", snippet, err)
		}
	}
}

func TestNetworkPolicyRejectsBrowserProxyOverlap(t *testing.T) {
	t.Run("AllowedServices overlapping BrowserProxy exact labels", func(t *testing.T) {
		cfg := networkPolicyTestConfig()
		cfg.NetworkPolicy.AllowedServices = append(
			cfg.NetworkPolicy.AllowedServices,
			NetworkPolicyAllowedService{
				Namespace: "egress",
				PodLabels: map[string]string{"app": "proxy"},
				Port:      8080,
			},
		)
		if _, err := NewProvider(cfg); err == nil || !strings.Contains(err.Error(), "overlap BrowserProxy") {
			t.Fatalf("expected BrowserProxy service overlap rejection, got %v", err)
		}
	})
	t.Run("AllowedServices coexisting labels with extra key", func(t *testing.T) {
		cfg := networkPolicyTestConfig()
		cfg.NetworkPolicy.AllowedServices = append(
			cfg.NetworkPolicy.AllowedServices,
			NetworkPolicyAllowedService{
				Namespace: "egress",
				PodLabels: map[string]string{"app": "proxy", "track": "stable"},
				Port:      8080,
			},
		)
		if _, err := NewProvider(cfg); err == nil || !strings.Contains(err.Error(), "overlap BrowserProxy") {
			t.Fatalf("expected BrowserProxy coexisting label overlap rejection, got %v", err)
		}
	})
	t.Run("AllowedServices disjoint label value is permitted", func(t *testing.T) {
		cfg := networkPolicyTestConfig()
		cfg.NetworkPolicy.AllowedServices = append(
			cfg.NetworkPolicy.AllowedServices,
			NetworkPolicyAllowedService{
				Namespace: "egress",
				PodLabels: map[string]string{"app": "other-service"},
				Port:      8080,
			},
		)
		if _, err := NewProvider(cfg); err != nil {
			t.Fatalf("expected disjoint label value to pass, got %v", err)
		}
	})
	t.Run("DNS overlapping BrowserProxy on TCP 5353", func(t *testing.T) {
		cfg := networkPolicyTestConfig()
		cfg.NetworkPolicy.BrowserProxy = NetworkPolicyBrowserProxyConfig{
			CIDRs: []string{"169.254.20.10/32"},
			Port:  5353,
		}
		if _, err := NewProvider(cfg); err == nil || !strings.Contains(err.Error(), "overlap BrowserProxy") {
			t.Fatalf("expected DNS/BrowserProxy TCP 5353 overlap rejection, got %v", err)
		}
	})
	t.Run("AllowedCIDRs all-ports overlapping BrowserProxy CIDR", func(t *testing.T) {
		cfg := networkPolicyTestConfig()
		cfg.NetworkPolicy.AllowedCIDRs = append(cfg.NetworkPolicy.AllowedCIDRs, NetworkPolicyAllowedCIDR{
			CIDR: "192.0.2.0/24",
		})
		if _, err := NewProvider(cfg); err == nil || !strings.Contains(err.Error(), "overlap BrowserProxy") {
			t.Fatalf("expected BrowserProxy CIDR overlap rejection, got %v", err)
		}
	})
	t.Run("AllowedCIDRs excluding BrowserProxy CIDR is permitted", func(t *testing.T) {
		cfg := networkPolicyTestConfig()
		cfg.NetworkPolicy.AllowedCIDRs = []NetworkPolicyAllowedCIDR{{
			CIDR:   "192.0.2.0/24",
			Except: []string{"192.0.2.10/32", "192.0.2.11/32"},
		}}
		if _, err := NewProvider(cfg); err != nil {
			t.Fatalf("expected excluded BrowserProxy CIDR to pass, got %v", err)
		}
	})
}

func TestNetworkPolicyProvision(t *testing.T) {
	policyNames := []string{
		"sandbox-center-default-deny",
		"sandbox-center-egress-allow",
		"sandbox-center-browser-egress",
	}
	provision := func(t *testing.T, p *Provider, id string) {
		t.Helper()
		uid, err := p.Provision(t.Context(), Sandbox{ID: id}, admissionRequest{}, CheckpointConfig{})
		if err != nil || uid != "fake-uid" {
			t.Fatalf("Provision = %q, %v", uid, err)
		}
	}
	t.Run("reapplies default-deny before every pod without overwriting allow rules", func(t *testing.T) {
		log := fakeNetworkPolicyKubectl(t)
		p := newNetworkPolicyTestProvider(t, true)
		provision(t, p, "first")
		provision(t, p, "second")
		want := append(
			slices.Clone(policyNames),
			"sandbox-first",
			"sandbox-center-default-deny",
			"sandbox-second",
		)
		assertNetworkPolicyCalls(t, log, want)

		// Even after prior success, a subsequent default-deny failure (e.g. recreated namespace/RBAC loss)
		// must fail closed before creating the Pod.
		t.Setenv("FAIL_NETWORK_POLICY", "sandbox-center-default-deny")
		uid, err := p.Provision(t.Context(), Sandbox{ID: "third"}, admissionRequest{}, CheckpointConfig{})
		if uid != "" || err == nil ||
			!strings.Contains(err.Error(), "apply NetworkPolicy sandbox-center-default-deny") {
			t.Fatalf("expected fail-closed on later policy failure, got %q, %v", uid, err)
		}
		want = append(want, "sandbox-center-default-deny")
		assertNetworkPolicyCalls(t, log, want)
	})
	t.Run("checkpoint pod creation enforces default-deny fail-closed", func(t *testing.T) {
		log := fakeNetworkPolicyKubectl(t)
		p := newNetworkPolicyTestProvider(t, true)
		t.Setenv("FAIL_NETWORK_POLICY", "sandbox-center-default-deny")
		if err := p.createCheckpointPod(
			t.Context(),
			saverPodManifest(Sandbox{ID: "chk"}, CheckpointConfig{}),
		); err == nil ||
			!strings.Contains(err.Error(), "apply NetworkPolicy sandbox-center-default-deny") {
			t.Fatalf("expected createCheckpointPod fail-closed, got %v", err)
		}
		assertNetworkPolicyCalls(t, log, []string{"sandbox-center-default-deny"})
	})
	for _, failed := range []int{0, 1, 2} {
		t.Run("retry after "+policyNames[failed]+" fails", func(t *testing.T) {
			log := fakeNetworkPolicyKubectl(t)
			p := newNetworkPolicyTestProvider(t, true)
			t.Setenv("FAIL_NETWORK_POLICY", policyNames[failed])
			uid, err := p.Provision(
				t.Context(),
				Sandbox{ID: "first"},
				admissionRequest{},
				CheckpointConfig{},
			)
			if uid != "" || err == nil ||
				!strings.Contains(err.Error(), "apply NetworkPolicy "+policyNames[failed]) {
				t.Fatalf("Provision must fail closed, got %q, %v", uid, err)
			}
			assertNetworkPolicyCalls(t, log, policyNames[:failed+1])
			t.Setenv("FAIL_NETWORK_POLICY", "")
			provision(t, p, "retry")
			want := append(slices.Clone(policyNames[:failed+1]), policyNames...)
			assertNetworkPolicyCalls(t, log, append(want, "sandbox-retry"))
		})
	}
	t.Run("disabled is a no-op", func(t *testing.T) {
		log := fakeNetworkPolicyKubectl(t)
		p := newNetworkPolicyTestProvider(t, false)
		if err := p.EnsureNetworkPolicies(t.Context()); err != nil {
			t.Fatal(err)
		}
		provision(t, p, "disabled")
		assertNetworkPolicyCalls(t, log, []string{"sandbox-disabled"})
	})
	t.Run("concurrent provisions serialize policy sync cleanly", func(t *testing.T) {
		log := fakeNetworkPolicyKubectl(t)
		p := newNetworkPolicyTestProvider(t, true)
		ids := []string{"one", "two", "three", "four", "five", "six"}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, id := range ids {
			wg.Go(func() {
				<-start
				uid, err := p.Provision(
					t.Context(),
					Sandbox{ID: id},
					admissionRequest{},
					CheckpointConfig{},
				)
				if err != nil || uid != "fake-uid" {
					t.Errorf("Provision %s = %q, %v", id, uid, err)
				}
			})
		}
		close(start)
		wg.Wait()
		got := networkPolicyCalls(t, log)
		// First provision applies all 3 policies; remaining 5 reapply default-deny only; plus 6 Pods.
		wantTotal := len(policyNames) + (len(ids) - 1) + len(ids)
		if len(got) != wantTotal {
			t.Fatalf("call count = %d, want %d (%v)", len(got), wantTotal, got)
		}
		if !slices.Equal(got[:len(policyNames)], policyNames) {
			t.Fatalf("first calls must be deny-before-allow policies, got %v", got[:len(policyNames)])
		}
		var pods []string
		for _, name := range got {
			if strings.HasPrefix(name, "sandbox-") && !slices.Contains(policyNames, name) {
				pods = append(pods, name)
			}
		}
		wantPods := []string{
			"sandbox-five",
			"sandbox-four",
			"sandbox-one",
			"sandbox-six",
			"sandbox-three",
			"sandbox-two",
		}
		if !slices.Equal(slices.Sorted(slices.Values(pods)), wantPods) {
			t.Fatalf("unexpected pods: %v", pods)
		}
	})
	t.Run("explicit sync and checkpoint provider share state", func(t *testing.T) {
		log := fakeNetworkPolicyKubectl(t)
		p := newNetworkPolicyTestProvider(t, true)
		checkpointProvider := NewService(nil, p).WithCheckpoints(CheckpointConfig{Image: "saver:test"}).provider
		if err := p.EnsureNetworkPolicies(t.Context()); err != nil {
			t.Fatal(err)
		}
		provision(t, checkpointProvider, "synced")
		want := append(slices.Clone(policyNames), "sandbox-center-default-deny", "sandbox-synced")
		assertNetworkPolicyCalls(t, log, want)
	})
}

func networkPolicyTestConfig() K8sConfig {
	return K8sConfig{
		Context: "fixed", Namespace: "sandbox-test", GuardImage: "guard:test",
		NetworkPolicy: NetworkPolicyConfig{
			Enabled: true,
			DNS: NetworkPolicyDNSConfig{
				Enabled: true, PodLabels: map[string]string{"k8s-app": "kube-dns"},
				ServerCIDRs: []string{"169.254.20.11/32", "169.254.20.10/32"},
			},
			BrowserProxy: NetworkPolicyBrowserProxyConfig{
				Namespace: "egress", PodLabels: map[string]string{"app": "proxy"},
				CIDRs: []string{"192.0.2.11/32", "192.0.2.10/32"}, Port: 8080,
			},
			AllowedServices: []NetworkPolicyAllowedService{
				{
					Namespace: "z-services",
					PodLabels: map[string]string{"app": "cache"},
					Port:      11211,
					Protocol:  "UDP",
				},
				{Namespace: "a-services", PodLabels: map[string]string{"app": "mirror"}, Port: 443},
			},
			AllowedCIDRs: []NetworkPolicyAllowedCIDR{
				{
					CIDR: "192.0.2.0/24", Except: []string{"192.0.2.192/26", "192.0.2.128/26"},
					Ports: []NetworkPolicyPort{{Port: 5353, Protocol: "UDP"}, {Port: 443}},
				},
				{CIDR: "198.51.100.0/24"},
			},
		},
	}
}

func newNetworkPolicyTestProvider(t *testing.T, enabled bool) *Provider {
	t.Helper()
	cfg := networkPolicyTestConfig()
	cfg.NetworkPolicy.Enabled = enabled
	provider, err := NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func podLabelsForTest(pod map[string]any) map[string]string {
	labels := map[string]string{}
	for key, value := range pod["metadata"].(map[string]any)["labels"].(map[string]any) {
		labels[key] = value.(string)
	}
	return labels
}

func assertNetworkPolicyJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var actual, expected any
	if err := json.Unmarshal(got, &actual); err != nil {
		t.Fatalf("decode actual JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("actual JSON:\n%s\nexpected JSON:\n%s", got, want)
	}
}

func fakeNetworkPolicyKubectl(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := `#!/bin/sh
set -eu
body=$(cat)
lock="$NETWORK_POLICY_CALLS.lock"
while ! mkdir "$lock" 2>/dev/null; do
  :
done
trap 'rmdir "$lock" 2>/dev/null || true' EXIT
printf '%s\t%s\n' "$*" "$body" >> "$NETWORK_POLICY_CALLS"
rmdir "$lock"
trap - EXIT
case "$body" in
  *'"kind":"NetworkPolicy"'*)
    if [ -n "${FAIL_NETWORK_POLICY:-}" ]; then
      case "$body" in
        *"\"name\":\"$FAIL_NETWORK_POLICY\""*) echo "test policy rejection" >&2; exit 1;;
      esac
    fi
    ;;
  *'"kind":"Pod"'*) printf '%s' '{"metadata":{"uid":"fake-uid"}}';;
  *) exit 99;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NETWORK_POLICY_CALLS", log)
	t.Setenv("FAIL_NETWORK_POLICY", "")
	return log
}

func assertNetworkPolicyCalls(t *testing.T, log string, want []string) {
	t.Helper()
	if got := networkPolicyCalls(t, log); !slices.Equal(got, want) {
		t.Fatalf("kubectl calls = %v, want %v", got, want)
	}
}

func networkPolicyCalls(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		args, body, _ := strings.Cut(line, "\t")
		var object struct {
			Kind     string
			Metadata struct {
				Name string
			}
		}
		if err := json.Unmarshal([]byte(body), &object); err != nil {
			t.Fatalf("malformed kubectl call: %q: %v", line, err)
		}
		wantArgs := "--context fixed -n sandbox-test --request-timeout=30s apply -f -"
		if object.Kind == "Pod" {
			wantArgs += " -o json"
		}
		if args != wantArgs {
			t.Errorf("kubectl %s args = %q, want %q", object.Metadata.Name, args, wantArgs)
		}
		calls = append(calls, object.Metadata.Name)
	}
	return calls
}
