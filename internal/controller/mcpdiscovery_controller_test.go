package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/praxis-proxy/gateway-controller/internal/mcpdiscovery"
)

type mcpTestTransport struct {
	calls     int
	responses map[string]string
}

func (transport *mcpTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	transport.calls++
	body, ok := transport.responses[req.URL.String()]
	if !ok {
		return nil, errors.New("upstream unavailable")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func mcpTestConfig(t *testing.T, servers ...mcpdiscovery.ServerConfig) string {
	t.Helper()
	if servers == nil {
		servers = []mcpdiscovery.ServerConfig{}
	}
	raw, err := json.Marshal(mcpdiscovery.Config{
		Policy:  mcpdiscovery.PolicyConfig{ConfigPath: "/policy/ppe.yaml"},
		Servers: servers,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mcpTestSource(t *testing.T, servers ...mcpdiscovery.ServerConfig) *corev1.ConfigMap {
	t.Helper()
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "source", Namespace: "team-a", UID: "source-uid",
			Annotations: map[string]string{MCPOutputConfigMapAnnotation: "rendered"},
		},
		Data: map[string]string{mcpServersKey: mcpTestConfig(t, servers...)},
	}
}

func mcpTestReconciler(t *testing.T, transport *mcpTestTransport, objects ...client.Object) *MCPDiscoveryReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &MCPDiscoveryReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
		Scheme: scheme, HTTPClient: &http.Client{Transport: transport, Timeout: time.Second},
		Interval: time.Minute, CatalogDir: "/rendered", Namespaces: []string{"team-a"}, Recorder: events.NewFakeRecorder(100),
	}
}

func TestMCPDiscoveryIgnoresUntrustedNamespaces(t *testing.T) {
	source := mcpTestSource(t, mcpdiscovery.ServerConfig{
		Name: "one", URL: "https://one.example/mcp", Prefix: "one_",
	})
	source.Namespace = "team-b"
	transport := &mcpTestTransport{responses: map[string]string{
		"https://one.example/mcp": `{"result":{"tools":[]}}`,
	}}
	reconciler := mcpTestReconciler(t, transport, source)
	reconciler.Namespaces = []string{"team-a"}

	reconcileMCP(t, reconciler, source)
	if transport.calls != 0 {
		t.Fatalf("untrusted namespace triggered %d discovery requests", transport.calls)
	}
	output := &corev1.ConfigMap{}
	err := reconciler.Get(t.Context(), client.ObjectKey{Namespace: source.Namespace, Name: "rendered"}, output)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("untrusted namespace output lookup error = %v, want not found", err)
	}
}

func TestMCPDiscoveryParsesAllowedNamespaces(t *testing.T) {
	namespaces, err := ParseMCPDiscoveryNamespaces(" team-a,team-b ")
	if err != nil || !slices.Equal(namespaces, []string{"team-a", "team-b"}) {
		t.Fatalf("ParseMCPDiscoveryNamespaces() = %v, %v", namespaces, err)
	}
	for _, input := range []string{"", "team-a,,team-b", "team-a,team-a", "Bad_Name"} {
		if _, err := ParseMCPDiscoveryNamespaces(input); err == nil {
			t.Errorf("ParseMCPDiscoveryNamespaces(%q) succeeded", input)
		}
	}
}

func TestMCPDiscoveryCacheIsNamespaceScoped(t *testing.T) {
	options, err := MCPDiscoveryCacheOptions([]string{"team-a", "team-b"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for object, byObject := range options.ByObject {
		if _, isConfigMap := object.(*corev1.ConfigMap); !isConfigMap {
			continue
		}
		found = true
		if len(byObject.Namespaces) != 2 {
			t.Fatalf("ConfigMap cache namespaces = %v, want only team-a and team-b", byObject.Namespaces)
		}
		if _, ok := byObject.Namespaces["team-a"]; !ok {
			t.Fatal("ConfigMap cache omits team-a")
		}
		if _, ok := byObject.Namespaces["team-b"]; !ok {
			t.Fatal("ConfigMap cache omits team-b")
		}
		if _, ok := byObject.Namespaces[""]; ok {
			t.Fatal("ConfigMap cache includes all namespaces")
		}
	}
	if !found {
		t.Fatal("ConfigMap cache scope is missing")
	}
}

func reconcileMCP(t *testing.T, reconciler *MCPDiscoveryReconciler, source *corev1.ConfigMap) ctrl.Result {
	t.Helper()
	result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(source)})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func getMCPTestOutput(t *testing.T, reconciler *MCPDiscoveryReconciler, source *corev1.ConfigMap) *corev1.ConfigMap {
	t.Helper()
	output := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: source.Namespace, Name: "rendered"}
	if err := reconciler.Get(t.Context(), key, output); err != nil {
		t.Fatal(err)
	}
	return output
}

func readMCPTestCatalog(t *testing.T, output *corev1.ConfigMap) *mcpdiscovery.Catalog {
	t.Helper()
	catalog, err := restoreMCPCatalog(output)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func assertMCPEvent(t *testing.T, reconciler *MCPDiscoveryReconciler, reason string) {
	t.Helper()
	select {
	case message := <-reconciler.Recorder.(*events.FakeRecorder).Events:
		if !strings.Contains(message, reason) {
			t.Fatalf("event = %q, want reason %s", message, reason)
		}
	default:
		t.Fatalf("missing %s event", reason)
	}
}

func TestMCPDiscoveryRejectsUnsafeInputsBeforePolling(t *testing.T) {
	server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	cases := []struct {
		name   string
		change func(*corev1.ConfigMap, *corev1.ConfigMap)
		reason string
	}{
		{"missing servers.yaml", func(source, _ *corev1.ConfigMap) { source.Data = nil }, "InvalidInput"},
		{"malformed input", func(source, _ *corev1.ConfigMap) { source.Data[mcpServersKey] = "servers: [" }, "InvalidInput"},
		{"credentialed URL", func(source, _ *corev1.ConfigMap) {
			bad := server
			bad.URL = "https://user:secret@one.example/mcp"
			source.Data[mcpServersKey] = mcpTestConfig(t, bad)
		}, "InvalidInput"},
		{"empty target", func(source, _ *corev1.ConfigMap) { source.Annotations[MCPOutputConfigMapAnnotation] = "" }, "InvalidInput"},
		{"invalid target", func(source, _ *corev1.ConfigMap) { source.Annotations[MCPOutputConfigMapAnnotation] = "Bad_Name" }, "InvalidInput"},
		{"self target", func(source, _ *corev1.ConfigMap) { source.Annotations[MCPOutputConfigMapAnnotation] = source.Name }, "InvalidInput"},
		{"controlled source", func(source, _ *corev1.ConfigMap) {
			source.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "parent", UID: "parent-uid"}},
				corev1.SchemeGroupVersion.WithKind("ConfigMap"))}
		}, "InvalidInput"},
		{"unowned output", func(_, _ *corev1.ConfigMap) {}, "PublicationFailed"},
		{"other owner", func(_, output *corev1.ConfigMap) {
			output.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "source", UID: "replaced-source-uid"}},
				corev1.SchemeGroupVersion.WithKind("ConfigMap"))}
		}, "PublicationFailed"},
		{"output is another source", func(source, output *corev1.ConfigMap) {
			output.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(source, corev1.SchemeGroupVersion.WithKind("ConfigMap"))}
			output.Annotations = map[string]string{MCPOutputConfigMapAnnotation: "another-output"}
		}, "PublicationFailed"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			source := mcpTestSource(t, server)
			output := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "rendered", Namespace: source.Namespace},
				Data:       map[string]string{"existing": "must survive"},
			}
			testCase.change(source, output)
			transport := &mcpTestTransport{}
			reconciler := mcpTestReconciler(t, transport, source, output)
			before := getMCPTestOutput(t, reconciler, source)
			result := reconcileMCP(t, reconciler, source)
			if transport.calls != 0 || result.RequeueAfter != reconciler.Interval {
				t.Fatalf("rejected input polled %d times or lost periodic retry: %+v", transport.calls, result)
			}
			after := getMCPTestOutput(t, reconciler, source)
			if !maps.Equal(before.Data, after.Data) || before.ResourceVersion != after.ResourceVersion {
				t.Fatal("rejected input changed existing output")
			}
			assertMCPEvent(t, reconciler, testCase.reason)
		})
	}
}

func TestMCPDiscoveryPublishesWithoutRewritingOrCrossingNamespaces(t *testing.T) {
	server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	source := mcpTestSource(t, server)
	other := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "rendered", Namespace: "team-b"},
		Data:       map[string]string{"existing": "unrelated"},
	}
	transport := &mcpTestTransport{responses: map[string]string{
		server.URL: `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"lookup","inputSchema":{"type":"object"}}]}}`,
	}}
	reconciler := mcpTestReconciler(t, transport, source, other)
	reconcileMCP(t, reconciler, source)
	first := getMCPTestOutput(t, reconciler, source)
	catalog := readMCPTestCatalog(t, first)
	if len(catalog.Servers) != 1 || catalog.Servers[0].Tools[0].Name != "lookup" ||
		!metav1.IsControlledBy(first, source) || !strings.Contains(first.Data[mcpPraxisKey], "/rendered/catalog-") {
		t.Fatalf("published output does not expose the expected catalog: %+v", first)
	}
	reconcileMCP(t, reconciler, source)
	second := getMCPTestOutput(t, reconciler, source)
	if second.ResourceVersion != first.ResourceVersion || !maps.Equal(second.Data, first.Data) {
		t.Fatal("identical discovery rewrote the output")
	}
	unchanged := &corev1.ConfigMap{}
	if err := reconciler.Get(t.Context(), client.ObjectKeyFromObject(source), unchanged); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(unchanged.Data, source.Data) || !maps.Equal(unchanged.Annotations, source.Annotations) {
		t.Fatal("reconciliation changed its source")
	}
	if err := reconciler.Get(t.Context(), client.ObjectKeyFromObject(other), unchanged); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(unchanged.Data, other.Data) {
		t.Fatal("reconciliation changed an output in another namespace")
	}
}

func TestMCPDiscoveryRestartsRetainOnlyMatchingServerURLs(t *testing.T) {
	one := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	two := mcpdiscovery.ServerConfig{Name: "two", URL: "https://two.example/mcp", Prefix: "two_"}
	source := mcpTestSource(t, one, two)
	transport := &mcpTestTransport{responses: map[string]string{
		one.URL: `{"result":{"tools":[{"name":"first","inputSchema":{}}]}}`,
		two.URL: `{"result":{"tools":[{"name":"second","inputSchema":{}}]}}`,
	}}
	reconciler := mcpTestReconciler(t, transport, source)
	reconcileMCP(t, reconciler, source)
	delete(transport.responses, one.URL)
	transport.responses[two.URL] = `{"result":{"tools":[{"name":"updated","inputSchema":{}}]}}`
	// Only Kubernetes objects survive the restart, not reconciler memory.
	restarted := mcpTestReconciler(t, transport, source, getMCPTestOutput(t, reconciler, source))
	reconcileMCP(t, restarted, source)
	catalog := readMCPTestCatalog(t, getMCPTestOutput(t, restarted, source))
	if len(catalog.Servers) != 2 || catalog.Servers[0].Tools[0].Name != "first" ||
		catalog.Servers[1].Tools[0].Name != "updated" {
		t.Fatalf("restart lost the unavailable server or fresh tools: %+v", catalog)
	}
	assertMCPEvent(t, restarted, "DiscoveryFailed")
	beforeOutage := getMCPTestOutput(t, restarted, source)
	delete(transport.responses, two.URL)
	reconcileMCP(t, restarted, source)
	if after := getMCPTestOutput(t, restarted, source); after.ResourceVersion != beforeOutage.ResourceVersion {
		t.Fatal("total outage rewrote the retained catalog")
	}
	transport.responses[two.URL] = `{"result":{"tools":[{"name":"updated","inputSchema":{}}]}}`

	current := &corev1.ConfigMap{}
	if err := restarted.Get(t.Context(), client.ObjectKeyFromObject(source), current); err != nil {
		t.Fatal(err)
	}
	one.Prefix = "changed_"
	current.Data[mcpServersKey] = mcpTestConfig(t, one, two)
	if err := restarted.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	reconcileMCP(t, restarted, source)
	catalog = readMCPTestCatalog(t, getMCPTestOutput(t, restarted, source))
	if catalog.Servers[0].Server.Prefix != "changed_" || catalog.Servers[0].Tools[0].Name != "first" {
		t.Fatal("cached tools did not adopt the current prefix")
	}
	one.URL = "https://replacement.example/mcp"
	current.Data[mcpServersKey] = mcpTestConfig(t, one, two)
	if err := restarted.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	reconcileMCP(t, restarted, source)
	catalog = readMCPTestCatalog(t, getMCPTestOutput(t, restarted, source))
	if len(catalog.Servers) != 1 || catalog.Servers[0].Server.Name != "two" {
		t.Fatalf("changed URL reused the old endpoint's tools: %+v", catalog)
	}
}

func TestMCPDiscoveryEmptySourceDiffersFromUnavailableServers(t *testing.T) {
	server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	source := mcpTestSource(t, server)
	reconciler := mcpTestReconciler(t, &mcpTestTransport{}, source)
	reconcileMCP(t, reconciler, source)
	output := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: source.Namespace, Name: "rendered"}
	if err := reconciler.Get(t.Context(), key, output); !apierrors.IsNotFound(err) {
		t.Fatalf("all-failed first discovery published output: %v", err)
	}
	assertMCPEvent(t, reconciler, "DiscoveryFailed")
	current := &corev1.ConfigMap{}
	if err := reconciler.Get(t.Context(), client.ObjectKeyFromObject(source), current); err != nil {
		t.Fatal(err)
	}
	current.Data[mcpServersKey] = mcpTestConfig(t)
	if err := reconciler.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	reconcileMCP(t, reconciler, source)
	catalog := readMCPTestCatalog(t, getMCPTestOutput(t, reconciler, source))
	if len(catalog.Servers) != 0 {
		t.Fatal("explicit empty source did not publish an empty catalog")
	}
}

func TestMCPDiscoveryRejectsBrokenSavedState(t *testing.T) {
	cases := []struct {
		name   string
		change func(map[string]string)
	}{
		{"missing snapshot", func(data map[string]string) { delete(data, mcpSnapshotKey) }},
		{"ambiguous catalog", func(data map[string]string) { data["catalog-extra.json"] = "{}" }},
		{"malformed catalog", func(data map[string]string) {
			for key := range data {
				if strings.HasPrefix(key, "catalog-") {
					data[key] = "not json"
				}
			}
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
			source := mcpTestSource(t, server)
			transport := &mcpTestTransport{responses: map[string]string{server.URL: `{"result":{"tools":[]}}`}}
			reconciler := mcpTestReconciler(t, transport, source)
			reconcileMCP(t, reconciler, source)
			output := getMCPTestOutput(t, reconciler, source)
			testCase.change(output.Data)
			if err := reconciler.Update(t.Context(), output); err != nil {
				t.Fatal(err)
			}
			beforeCalls := transport.calls
			reconcileMCP(t, reconciler, source)
			after := getMCPTestOutput(t, reconciler, source)
			if output.ResourceVersion != after.ResourceVersion || !maps.Equal(output.Data, after.Data) || transport.calls != beforeCalls {
				t.Fatal("broken saved state was polled or overwritten")
			}
			assertMCPEvent(t, reconciler, "InvalidPreviousState")
		})
	}
}

func TestMCPDiscoveryPublicationConflictPreservesConcurrentChanges(t *testing.T) {
	server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	source := mcpTestSource(t, server)
	transport := &mcpTestTransport{responses: map[string]string{server.URL: `{"result":{"tools":[]}}`}}
	reconciler := mcpTestReconciler(t, transport, source)
	reconcileMCP(t, reconciler, source)
	before := getMCPTestOutput(t, reconciler, source)
	transport.responses[server.URL] = `{"result":{"tools":[{"name":"new","inputSchema":{}}]}}`
	reconciler.Client = interceptor.NewClient(reconciler.Client.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			concurrent := &corev1.ConfigMap{}
			if err := base.Get(ctx, client.ObjectKeyFromObject(obj), concurrent); err != nil {
				return err
			}
			concurrent.Annotations = map[string]string{"operator-change": "preserved"}
			if err := base.Update(ctx, concurrent); err != nil {
				return err
			}
			return base.Update(ctx, obj, opts...)
		},
	})
	result := reconcileMCP(t, reconciler, source)
	after := getMCPTestOutput(t, reconciler, source)
	if !maps.Equal(before.Data, after.Data) || after.Annotations["operator-change"] != "preserved" ||
		result.RequeueAfter != reconciler.Interval {
		t.Fatal("publication conflict overwrote the previous catalog or concurrent metadata")
	}
	assertMCPEvent(t, reconciler, "PublicationFailed")
}

func TestMCPDiscoveryOptOutRetainsOutputAndStopsPolling(t *testing.T) {
	source := mcpTestSource(t)
	transport := &mcpTestTransport{}
	reconciler := mcpTestReconciler(t, transport, source)
	reconcileMCP(t, reconciler, source)
	before := getMCPTestOutput(t, reconciler, source)
	current := &corev1.ConfigMap{}
	if err := reconciler.Get(t.Context(), client.ObjectKeyFromObject(source), current); err != nil {
		t.Fatal(err)
	}
	delete(current.Annotations, MCPOutputConfigMapAnnotation)
	if err := reconciler.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	result := reconcileMCP(t, reconciler, source)
	after := getMCPTestOutput(t, reconciler, source)
	if result.RequeueAfter != 0 || transport.calls != 0 || before.ResourceVersion != after.ResourceVersion {
		t.Fatal("opt-out continued polling or changed the last-good output")
	}
	missing := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: source.Namespace, UID: types.UID("missing")}}
	if result := reconcileMCP(t, reconciler, missing); result.RequeueAfter != 0 {
		t.Fatal("missing source kept polling")
	}
}

func TestMCPDiscoveryUnavailableReplacementRevokesOldEndpoint(t *testing.T) {
	server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	source := mcpTestSource(t, server)
	transport := &mcpTestTransport{responses: map[string]string{
		server.URL: `{"result":{"tools":[{"name":"old","inputSchema":{}}]}}`,
	}}
	reconciler := mcpTestReconciler(t, transport, source)
	reconcileMCP(t, reconciler, source)
	before := getMCPTestOutput(t, reconciler, source)
	current := &corev1.ConfigMap{}
	if err := reconciler.Get(t.Context(), client.ObjectKeyFromObject(source), current); err != nil {
		t.Fatal(err)
	}
	server.URL = "https://replacement.example/mcp"
	current.Data[mcpServersKey] = mcpTestConfig(t, server)
	if err := reconciler.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	reconcileMCP(t, reconciler, source)
	after := getMCPTestOutput(t, reconciler, source)
	if len(readMCPTestCatalog(t, after).Servers) != 0 || after.ResourceVersion == before.ResourceVersion {
		t.Fatal("unavailable replacement left the old endpoint advertised")
	}
	if strings.Contains(after.Data[mcpPraxisKey], "one.example") {
		t.Fatal("unavailable replacement left the old endpoint routable")
	}
	assertMCPEvent(t, reconciler, "DiscoveryFailed")
}

func TestMCPDiscoverySourcesDoNotShareRetainedCatalogs(t *testing.T) {
	server := mcpdiscovery.ServerConfig{Name: "one", URL: "https://one.example/mcp", Prefix: "one_"}
	source := mcpTestSource(t, server)
	second := mcpTestSource(t, server)
	second.Name, second.UID = "second", "second-uid"
	second.Annotations[MCPOutputConfigMapAnnotation] = "second-output"
	transport := &mcpTestTransport{responses: map[string]string{
		server.URL: `{"result":{"tools":[{"name":"private","inputSchema":{}}]}}`,
	}}
	reconciler := mcpTestReconciler(t, transport, source, second)
	reconcileMCP(t, reconciler, source)
	delete(transport.responses, server.URL)
	reconcileMCP(t, reconciler, second)
	err := reconciler.Get(t.Context(), client.ObjectKey{
		Namespace: second.Namespace, Name: "second-output",
	}, &corev1.ConfigMap{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("new source reused another source's retained catalog: %v", err)
	}
}
