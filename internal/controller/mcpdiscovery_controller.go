package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/yaml"

	"github.com/praxis-proxy/gateway-controller/internal/mcpdiscovery"
)

const (
	// MCPOutputConfigMapAnnotation opts a ConfigMap into discovery and names its output.
	MCPOutputConfigMapAnnotation = "mcp.praxis.io/output-configmap"
	mcpServersKey                = "servers.yaml"
	mcpSnapshotKey               = "discovery.yaml"
	mcpPraxisKey                 = "praxis.yaml"
	mcpDiscoveryTimeout          = 10 * time.Second
)

// MCPDiscoveryReconciler publishes aggregate MCP catalogs from annotated ConfigMaps.
type MCPDiscoveryReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	HTTPClient *http.Client
	Interval   time.Duration
	CatalogDir string
	Namespaces []string
	Recorder   events.EventRecorder
}

// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *MCPDiscoveryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("name", req.Name, "namespace", req.Namespace)
	ctx = logf.IntoContext(ctx, log)
	log.V(1).Info("reconciling MCP discovery")
	if !slices.Contains(r.Namespaces, req.Namespace) {
		log.Info("ignoring MCP discovery request outside the allowed namespaces")
		return ctrl.Result{}, nil
	}

	result := ctrl.Result{RequeueAfter: r.Interval}

	source := &corev1.ConfigMap{}
	if err := r.Get(ctx, req.NamespacedName, source); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "read MCP discovery source")
		return result, nil
	}
	outputName, selected := source.Annotations[MCPOutputConfigMapAnnotation]
	if !selected || !source.DeletionTimestamp.IsZero() {
		log.V(1).Info("MCP discovery stopped; retaining last output")
		return ctrl.Result{}, nil
	}
	if err := validateMCPSource(source, outputName); err != nil {
		r.reportFailure(ctx, source, "InvalidInput", err)
		return result, nil
	}
	cfg, err := mcpdiscovery.ParseConfig([]byte(source.Data[mcpServersKey]))
	if err != nil {
		r.reportFailure(ctx, source, "InvalidInput", err)
		return result, nil
	}
	r.reconcileMCPOutput(ctx, source, outputName, cfg)
	return result, nil
}

func (r *MCPDiscoveryReconciler) reconcileMCPOutput(
	ctx context.Context, source *corev1.ConfigMap, outputName string, cfg *mcpdiscovery.Config,
) {
	output, exists, err := r.getMCPOutput(ctx, source, outputName)
	if err != nil {
		r.reportFailure(ctx, source, "PublicationFailed", err)
		return
	}
	var previous *mcpdiscovery.Catalog
	if exists {
		previous, err = restoreMCPCatalog(output)
		if err != nil {
			r.reportFailure(ctx, source, "InvalidPreviousState", err)
			return
		}
	}
	log := logf.FromContext(ctx)
	catalog, discoveryErr := mcpdiscovery.Discover(ctx, cfg, mcpdiscovery.ListTools,
		r.HTTPClient, slog.New(logr.ToSlogHandler(log)), previous)
	if discoveryErr != nil {
		r.reportFailure(ctx, source, "DiscoveryFailed", discoveryErr)
		// Never create an empty output on first failure. With previous state,
		// publish removals even when every replacement endpoint is unavailable.
		if previous == nil && len(catalog.Servers) == 0 {
			return
		}
	}
	data, err := renderMCPData(cfg, catalog, r.CatalogDir)
	if err != nil {
		r.reportFailure(ctx, source, "PublicationFailed", err)
		return
	}
	r.publishMCPOutput(ctx, source, output, exists, data, catalog)
}

func (r *MCPDiscoveryReconciler) publishMCPOutput(
	ctx context.Context, source, output *corev1.ConfigMap, exists bool,
	data map[string]string, catalog *mcpdiscovery.Catalog,
) {
	log := logf.FromContext(ctx)
	if exists && maps.Equal(output.Data, data) && len(output.BinaryData) == 0 {
		log.V(1).Info("MCP discovery output unchanged", "output", output.Name)
		return
	}
	output.Data = data
	output.BinaryData = nil
	var err error
	if exists {
		// Update carries the version read before discovery: a concurrent change
		// must conflict rather than replace a newer catalog or ownership decision.
		err = r.Update(ctx, output)
	} else {
		err = r.Create(ctx, output)
	}
	if err != nil {
		r.reportFailure(ctx, source, "PublicationFailed", err)
		return
	}
	log.Info("published MCP discovery output", "output", output.Name,
		"servers", len(catalog.Servers), "tools", catalog.ToolCount())
}

func validateMCPSource(source *corev1.ConfigMap, outputName string) error {
	if metav1.GetControllerOf(source) != nil {
		return errors.New("controller-owned ConfigMaps cannot be discovery sources")
	}
	if problems := validation.IsDNS1123Subdomain(outputName); len(problems) != 0 {
		return fmt.Errorf("output ConfigMap name: %s", strings.Join(problems, "; "))
	}
	if outputName == source.Name {
		return errors.New("output ConfigMap must differ from the source")
	}
	if strings.TrimSpace(source.Data[mcpServersKey]) == "" {
		return fmt.Errorf("data.%s is required", mcpServersKey)
	}
	return nil
}

func (r *MCPDiscoveryReconciler) getMCPOutput(
	ctx context.Context, source *corev1.ConfigMap, name string,
) (*corev1.ConfigMap, bool, error) {
	output := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: source.Namespace, Name: name}
	err := r.Get(ctx, key, output)
	if apierrors.IsNotFound(err) {
		output = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: source.Namespace, Name: name}}
		if err := controllerutil.SetControllerReference(source, output, r.Scheme,
			controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return nil, false, err
		}
		return output, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read output ConfigMap: %w", err)
	}
	if _, selected := output.Annotations[MCPOutputConfigMapAnnotation]; selected {
		return nil, false, errors.New("output ConfigMap is annotated as a discovery source")
	}
	owner := metav1.GetControllerOf(output)
	if owner == nil || owner.UID != source.UID || owner.Name != source.Name ||
		owner.APIVersion != "v1" || owner.Kind != "ConfigMap" {
		return nil, false, errors.New("output ConfigMap is not controlled by this source")
	}
	if !output.DeletionTimestamp.IsZero() {
		return nil, false, errors.New("output ConfigMap is being deleted")
	}
	return output, true, nil
}

func restoreMCPCatalog(output *corev1.ConfigMap) (*mcpdiscovery.Catalog, error) {
	if output.Data[mcpSnapshotKey] == "" || output.Data[mcpPraxisKey] == "" {
		return nil, errors.New("output ConfigMap is missing its source snapshot or Praxis configuration")
	}
	var catalogKey string
	for key := range output.Data {
		if !strings.HasPrefix(key, "catalog-") || !strings.HasSuffix(key, ".json") {
			continue
		}
		if catalogKey != "" {
			return nil, errors.New("output ConfigMap contains multiple catalogs")
		}
		catalogKey = key
	}
	if catalogKey == "" {
		return nil, errors.New("output ConfigMap is missing its catalog")
	}
	cfg, err := mcpdiscovery.ParseConfig([]byte(output.Data[mcpSnapshotKey]))
	if err != nil {
		return nil, fmt.Errorf("restore source snapshot: %w", err)
	}
	catalog, err := mcpdiscovery.Restore(cfg, []byte(output.Data[catalogKey]))
	if err != nil {
		return nil, fmt.Errorf("restore catalog: %w", err)
	}
	return catalog, nil
}

func renderMCPData(cfg *mcpdiscovery.Config, catalog *mcpdiscovery.Catalog, dir string) (map[string]string, error) {
	out, err := mcpdiscovery.Render(cfg, catalog, dir)
	if err != nil {
		return nil, err
	}
	snapshot, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		mcpPraxisKey:    string(out.Praxis),
		out.CatalogName: string(out.Catalog),
		mcpSnapshotKey:  string(snapshot),
	}, nil
}

func (r *MCPDiscoveryReconciler) reportFailure(ctx context.Context, source *corev1.ConfigMap, reason string, err error) {
	logf.FromContext(ctx).Error(err, "MCP discovery reconciliation failed", "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(source, nil, corev1.EventTypeWarning, reason, "Discover", "%s", err.Error())
	}
}

// SetupWithManager reconciles opt-in ConfigMaps inside the scoped cache.
func (r *MCPDiscoveryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if _, err := MCPDiscoveryCacheOptions(r.Namespaces); err != nil {
		return err
	}
	if r.Interval <= 0 {
		return errors.New("MCP discovery interval must be positive")
	}
	if !filepath.IsAbs(r.CatalogDir) {
		return errors.New("MCP catalog directory must be absolute")
	}
	if r.HTTPClient == nil {
		r.HTTPClient = &http.Client{Timeout: mcpDiscoveryTimeout}
	}
	selected := func(obj client.Object) bool {
		if obj == nil {
			return false
		}
		_, ok := obj.GetAnnotations()[MCPOutputConfigMapAnnotation]
		return ok
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("mcp-discovery").
		For(&corev1.ConfigMap{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(evt event.CreateEvent) bool { return selected(evt.Object) },
			UpdateFunc: func(evt event.UpdateEvent) bool {
				return selected(evt.ObjectOld) || selected(evt.ObjectNew)
			},
			DeleteFunc:  func(evt event.DeleteEvent) bool { return selected(evt.Object) },
			GenericFunc: func(evt event.GenericEvent) bool { return selected(evt.Object) },
		})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
