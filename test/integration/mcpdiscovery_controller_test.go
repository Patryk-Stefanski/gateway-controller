package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/praxis-proxy/gateway-controller/internal/controller"
	"github.com/praxis-proxy/gateway-controller/internal/mcpdiscovery"
)

type discoveryEndpoint struct {
	mu       sync.Mutex
	tool     string
	failed   bool
	requests int
}

func (endpoint *discoveryEndpoint) ServeHTTP(writer http.ResponseWriter, _ *http.Request) {
	endpoint.mu.Lock()
	defer endpoint.mu.Unlock()
	endpoint.requests++
	if endpoint.failed {
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	response := map[string]any{
		"jsonrpc": "2.0", "id": 1,
		"result": map[string]any{"tools": []map[string]any{
			{"name": endpoint.tool, "inputSchema": map[string]any{"type": "object"}},
		}},
	}
	if err := json.NewEncoder(writer).Encode(response); err != nil {
		GinkgoWriter.Printf("write tools/list response: %v\n", err)
	}
}

func (endpoint *discoveryEndpoint) set(tool string, failed bool) {
	endpoint.mu.Lock()
	defer endpoint.mu.Unlock()
	endpoint.tool, endpoint.failed = tool, failed
}

func (endpoint *discoveryEndpoint) count() int {
	endpoint.mu.Lock()
	defer endpoint.mu.Unlock()
	return endpoint.requests
}

func discoverySourceData(servers ...mcpdiscovery.ServerConfig) string {
	if servers == nil {
		servers = []mcpdiscovery.ServerConfig{}
	}
	raw, err := json.Marshal(mcpdiscovery.Config{
		Policy: mcpdiscovery.PolicyConfig{ConfigPath: "/policy/ppe.yaml"}, Servers: servers,
	})
	Expect(err).NotTo(HaveOccurred())
	return string(raw)
}

func discoveredTools(output *corev1.ConfigMap) (map[string][]string, error) {
	var document struct {
		Servers []struct {
			Name   string `json:"name"`
			Prefix string `json:"tool_prefix"`
			Tools  []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"servers"`
	}
	var raw string
	for name, data := range output.Data {
		if strings.HasPrefix(name, "catalog-") && strings.HasSuffix(name, ".json") {
			raw = data
		}
	}
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		return nil, err
	}
	tools := make(map[string][]string, len(document.Servers))
	for _, server := range document.Servers {
		tools[server.Name] = []string{}
		for _, tool := range server.Tools {
			tools[server.Name] = append(tools[server.Name], server.Prefix+tool.Name)
		}
	}
	return tools, nil
}

var _ = Describe("MCP discovery controller", func() {
	It("watches input, polls tools, retains failures and avoids output churn", func(ctx context.Context) {
		namespace := mcpDiscoveryNamespace
		first := &discoveryEndpoint{tool: "lookup"}
		second := &discoveryEndpoint{tool: "search"}
		firstHTTP := httptest.NewServer(first)
		secondHTTP := httptest.NewServer(second)
		DeferCleanup(firstHTTP.Close)
		DeferCleanup(secondHTTP.Close)
		one := mcpdiscovery.ServerConfig{Name: "one", URL: firstHTTP.URL + "/mcp", Prefix: "one_"}
		two := mcpdiscovery.ServerConfig{Name: "two", URL: secondHTTP.URL + "/mcp", Prefix: "two_"}
		source := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "discovery-source", Namespace: namespace},
			Data:       map[string]string{"servers.yaml": discoverySourceData(one, two)},
		}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, source))
		})
		outputKey := client.ObjectKey{Namespace: namespace, Name: "discovery-output"}
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: outputKey.Name, Namespace: outputKey.Namespace},
			}))
		})

		Consistently(first.count).WithContext(ctx).WithTimeout(400 * time.Millisecond).Should(BeZero())
		source.Annotations = map[string]string{controller.MCPOutputConfigMapAnnotation: outputKey.Name}
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		assertTools := func(want map[string][]string) *corev1.ConfigMap {
			output := &corev1.ConfigMap{}
			Eventually(func(gom Gomega, ctx context.Context) {
				gom.Expect(k8sClient.Get(ctx, outputKey, output)).To(Succeed())
				tools, err := discoveredTools(output)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(tools).To(Equal(want))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
			return output
		}
		output := assertTools(map[string][]string{"one": {"one_lookup"}, "two": {"two_search"}})
		Expect(metav1.IsControlledBy(output, source)).To(BeTrue())
		Expect(output.Data["praxis.yaml"]).To(ContainSubstring("/rendered/catalog-"))
		Expect(output.Data["discovery.yaml"]).To(ContainSubstring(firstHTTP.URL))
		version := output.ResourceVersion
		initialRequests := first.count()
		Consistently(func(gom Gomega, ctx context.Context) {
			current := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, outputKey, current)).To(Succeed())
			gom.Expect(current.ResourceVersion).To(Equal(version))
		}).WithContext(ctx).WithTimeout(time.Second).Should(Succeed())
		Expect(first.count()).To(BeNumerically(">", initialRequests), "unchanged catalogs must still be polled")

		first.set("refresh", false)
		assertTools(map[string][]string{"one": {"one_refresh"}, "two": {"two_search"}})
		second.set("search", true)
		first.set("next", false)
		assertTools(map[string][]string{"one": {"one_next"}, "two": {"two_search"}})

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), source)).To(Succeed())
		one.Prefix = "new_"
		source.Data["servers.yaml"] = discoverySourceData(one)
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		output = assertTools(map[string][]string{"one": {"new_next"}})
		version = output.ResourceVersion
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), source)).To(Succeed())
		delete(source.Annotations, controller.MCPOutputConfigMapAnnotation)
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		Eventually(func(gom Gomega, ctx context.Context) {
			cached := &corev1.ConfigMap{}
			gom.Expect(mgrClient.Get(ctx, client.ObjectKeyFromObject(source), cached)).To(Succeed())
			gom.Expect(cached.Annotations).NotTo(HaveKey(controller.MCPOutputConfigMapAnnotation))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		// Cache observation alone does not drain a reconcile that already read
		// the annotated source. Another publication is a single-worker barrier.
		barrier := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: "opt-out-barrier", Namespace: namespace,
				Annotations: map[string]string{
					controller.MCPOutputConfigMapAnnotation: "opt-out-barrier-output",
				},
			},
			Data: map[string]string{"servers.yaml": discoverySourceData()},
		}
		Expect(k8sClient.Create(ctx, barrier)).To(Succeed())
		barrierOutput := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: "opt-out-barrier-output", Namespace: namespace,
		}}
		DeferCleanup(func(ctx context.Context) error {
			if err := client.IgnoreNotFound(k8sClient.Delete(ctx, barrier)); err != nil {
				return err
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, barrierOutput))
		})
		Eventually(func(ctx context.Context) error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(barrierOutput), barrierOutput)
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		requestsAtOptOut := first.count()
		first.set("must-not-publish", false)
		Consistently(func(gom Gomega, ctx context.Context) {
			current := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, outputKey, current)).To(Succeed())
			gom.Expect(current.ResourceVersion).To(Equal(version))
			gom.Expect(first.count()).To(Equal(requestsAtOptOut))
		}).WithContext(ctx).WithTimeout(time.Second).Should(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), source)).To(Succeed())
		source.Annotations = map[string]string{controller.MCPOutputConfigMapAnnotation: outputKey.Name}
		source.Data["servers.yaml"] = discoverySourceData()
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		assertTools(map[string][]string{})
	})
	It("does not cache or reconcile an annotated ConfigMap outside the allowlist", func(ctx context.Context) {
		untrustedNamespace := newTestNamespace(ctx)
		endpoint := &discoveryEndpoint{tool: "never-requested"}
		upstream := httptest.NewServer(endpoint)
		DeferCleanup(upstream.Close)
		source := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: "untrusted-discovery-source", Namespace: untrustedNamespace,
				Annotations: map[string]string{controller.MCPOutputConfigMapAnnotation: "untrusted-discovery-output"},
			},
			Data: map[string]string{"servers.yaml": discoverySourceData(
				mcpdiscovery.ServerConfig{Name: "one", URL: upstream.URL + "/mcp", Prefix: "one_"},
			)},
		}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		apiObserved := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(source), apiObserved)).To(Succeed())
		cached := &corev1.ConfigMap{}
		cacheErr := mgrClient.Get(ctx, client.ObjectKeyFromObject(source), cached)
		Expect(cacheErr).To(HaveOccurred(), "the manager cache must exclude this namespace")
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, source))
		})

		Consistently(endpoint.count).WithContext(ctx).WithTimeout(500 * time.Millisecond).Should(BeZero())
		output := &corev1.ConfigMap{}
		err := k8sClient.Get(ctx, client.ObjectKey{
			Namespace: untrustedNamespace, Name: "untrusted-discovery-output",
		}, output)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "untrusted namespace output should not exist")
	})
})
