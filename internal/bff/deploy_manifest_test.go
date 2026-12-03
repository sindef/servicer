package bff

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// serviceMonitor is the subset of the Prometheus Operator ServiceMonitor
// resource that the shipped deploy manifests rely on.
type serviceMonitor struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		NamespaceSelector struct {
			MatchNames []string `json:"matchNames"`
		} `json:"namespaceSelector"`
		Endpoints []struct {
			Port string `json:"port"`
		} `json:"endpoints"`
	} `json:"spec"`
}

// findDocument returns the raw YAML document of the given kind and name.
func findDocument(t *testing.T, path, kind, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, doc := range strings.Split(string(data), "\n---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var header struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &header); err != nil {
			t.Fatalf("parse %s document: %v", path, err)
		}
		if header.Kind == kind && header.Metadata.Name == name {
			return []byte(doc)
		}
	}
	t.Fatalf("%s does not define %s/%s", path, kind, name)
	return nil
}

// TestBFFServiceMonitorSelectsBFFService guards the monitoring contract: the
// servicer-bff ServiceMonitor can only scrape the BFF metrics port when the
// rendered bff Service carries the labels, namespace and port name the monitor
// selects on. A Service without metadata.labels silently matches nothing and
// every servicer_bff_* alert stays dead.
func TestBFFServiceMonitorSelectsBFFService(t *testing.T) {
	var service corev1.Service
	if err := yaml.Unmarshal(
		findDocument(t, filepath.Join("..", "..", "deploy", "bff.yaml"), "Service", "bff"),
		&service,
	); err != nil {
		t.Fatalf("parse bff Service: %v", err)
	}

	var monitor serviceMonitor
	if err := yaml.Unmarshal(
		findDocument(t, filepath.Join("..", "..", "config", "observability", "service-monitors.yaml"), "ServiceMonitor", "servicer-bff"),
		&monitor,
	); err != nil {
		t.Fatalf("parse servicer-bff ServiceMonitor: %v", err)
	}

	if len(monitor.Spec.Selector.MatchLabels) == 0 {
		t.Fatalf("servicer-bff ServiceMonitor has no spec.selector.matchLabels")
	}
	for key, want := range monitor.Spec.Selector.MatchLabels {
		got, ok := service.Labels[key]
		if !ok {
			t.Fatalf("bff Service metadata.labels missing %q; servicer-bff ServiceMonitor matches no Service", key)
		}
		if got != want {
			t.Fatalf("bff Service metadata.labels[%q] = %q, want %q to match servicer-bff ServiceMonitor", key, got, want)
		}
	}

	namespaces := monitor.Spec.NamespaceSelector.MatchNames
	if len(namespaces) > 0 {
		matched := false
		for _, namespace := range namespaces {
			if namespace == service.Namespace {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("bff Service namespace %q is not in servicer-bff namespaceSelector.matchNames %v", service.Namespace, namespaces)
		}
	}

	if len(monitor.Spec.Endpoints) == 0 {
		t.Fatalf("servicer-bff ServiceMonitor has no endpoints")
	}
	for _, endpoint := range monitor.Spec.Endpoints {
		if endpoint.Port == "" {
			continue
		}
		found := false
		for _, port := range service.Spec.Ports {
			if port.Name == endpoint.Port {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("bff Service has no port named %q for the servicer-bff ServiceMonitor endpoint", endpoint.Port)
		}
	}
}
