package controller

import (
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ParseMCPDiscoveryNamespaces parses the fail-closed namespace allowlist.
func ParseMCPDiscoveryNamespaces(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("at least one MCP discovery namespace is required")
	}

	namespaces := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(namespaces))
	for index := range namespaces {
		namespaces[index] = strings.TrimSpace(namespaces[index])
		if problems := validation.IsDNS1123Label(namespaces[index]); len(problems) != 0 {
			return nil, fmt.Errorf("invalid MCP discovery namespace %q: %s", namespaces[index], strings.Join(problems, "; "))
		}
		if _, ok := seen[namespaces[index]]; ok {
			return nil, fmt.Errorf("duplicate MCP discovery namespace %q", namespaces[index])
		}
		seen[namespaces[index]] = struct{}{}
	}
	return namespaces, nil
}

// MCPDiscoveryCacheOptions limits the ConfigMap cache to trusted namespaces.
func MCPDiscoveryCacheOptions(namespaces []string) (cache.Options, error) {
	if len(namespaces) == 0 {
		return cache.Options{}, errors.New("at least one MCP discovery namespace is required")
	}
	byNamespace := make(map[string]cache.Config, len(namespaces))
	for _, namespace := range namespaces {
		if problems := validation.IsDNS1123Label(namespace); len(problems) != 0 {
			return cache.Options{}, fmt.Errorf("invalid MCP discovery namespace %q: %s", namespace, strings.Join(problems, "; "))
		}
		if _, duplicate := byNamespace[namespace]; duplicate {
			return cache.Options{}, fmt.Errorf("duplicate MCP discovery namespace %q", namespace)
		}
		byNamespace[namespace] = cache.Config{}
	}
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&corev1.ConfigMap{}: {Namespaces: byNamespace},
	}}, nil
}
