package integration

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/praxis-proxy/gateway-controller/internal/controller"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

var (
	k8sClient             client.Client
	mgrClient             client.Client
	mcpDiscoveryNamespace = "mcp-discovery-integration"
)

func TestIntegration(t *testing.T) {
	RegisterFailHandler(Fail)

	var cfg *rest.Config
	k8sClient, cfg = utils.StartEnvtest(t)
	if err := k8sClient.Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: mcpDiscoveryNamespace},
	}); err != nil {
		t.Fatalf("create MCP discovery namespace: %v", err)
	}
	cacheOptions, err := controller.MCPDiscoveryCacheOptions([]string{mcpDiscoveryNamespace})
	if err != nil {
		t.Fatalf("create MCP discovery cache options: %v", err)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  utils.NewScheme(t),
		Cache:   cacheOptions,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	if err := controller.SetupIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		t.Fatalf("setup indexes: %v", err)
	}

	if err := (&controller.ProxyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		t.Fatalf("setup proxy reconciler: %v", err)
	}

	if err := (&controller.TenantReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		t.Fatalf("setup tenant reconciler: %v", err)
	}

	if err := (&controller.AIGatewayReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		t.Fatalf("setup aigateway reconciler: %v", err)
	}

	if err := (&controller.MCPDiscoveryReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		Interval:   200 * time.Millisecond,
		CatalogDir: "/rendered",
		Namespaces: []string{mcpDiscoveryNamespace},
		Recorder:   mgr.GetEventRecorder("mcp-discovery"),
	}).SetupWithManager(mgr); err != nil {
		t.Fatalf("setup MCP discovery reconciler: %v", err)
	}

	go func() {
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("start manager: %v", err)
		}
	}()

	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache sync failed")
	}

	mgrClient = mgr.GetClient()

	RunSpecs(t, "Integration Suite")
}
