package deploypolicy

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// monitorService is the subset of a v1 Service that decides whether a
// Prometheus Operator ServiceMonitor can find it: the monitor selects on the
// Service metadata labels, never on the pod template labels.
type monitorService struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Ports []struct {
			Name string `json:"name"`
			Port int    `json:"port"`
		} `json:"ports"`
	} `json:"spec"`
}

// monitorServiceMonitor is the subset of a monitoring.coreos.com/v1
// ServiceMonitor that decides which Services are scraped and on which port.
type monitorServiceMonitor struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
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
			Path string `json:"path"`
		} `json:"endpoints"`
	} `json:"spec"`
}

func readMonitorServices(path string) ([]monitorService, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var services []monitorService
	for _, document := range splitDocuments(string(data)) {
		var service monitorService
		if err := yaml.Unmarshal([]byte(document), &service); err != nil {
			return nil, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
		}
		if service.Kind == "Service" {
			services = append(services, service)
		}
	}
	return services, nil
}

func readServiceMonitors(path string) ([]monitorServiceMonitor, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var monitors []monitorServiceMonitor
	for _, document := range splitDocuments(string(data)) {
		var monitor monitorServiceMonitor
		if err := yaml.Unmarshal([]byte(document), &monitor); err != nil {
			return nil, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
		}
		if monitor.Kind == "ServiceMonitor" {
			monitors = append(monitors, monitor)
		}
	}
	return monitors, nil
}

func deployMonitorServices(repoRoot string) ([]monitorService, error) {
	files, err := filepath.Glob(filepath.Join(repoRoot, "deploy", "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("list deploy manifests: %w", err)
	}
	sort.Strings(files)

	var services []monitorService
	for _, file := range files {
		found, err := readMonitorServices(file)
		if err != nil {
			return nil, err
		}
		services = append(services, found...)
	}
	return services, nil
}

func (service monitorService) exposesPort(name string) bool {
	for _, port := range service.Spec.Ports {
		if port.Name == name {
			return true
		}
	}
	return false
}

// selects reports whether the monitor scrapes the Service. Prometheus Operator
// resolves the target namespace through namespaceSelector and the labels
// through selector.matchLabels, which is why a Service without metadata.labels
// is invisible to its own monitor.
func (monitor monitorServiceMonitor) selects(service monitorService) bool {
	namespaces := monitor.Spec.NamespaceSelector.MatchNames
	if len(namespaces) == 0 {
		namespaces = []string{monitor.Metadata.Namespace}
	}
	inNamespace := false
	for _, namespace := range namespaces {
		if namespace == service.Metadata.Namespace {
			inNamespace = true
			break
		}
	}
	if !inNamespace {
		return false
	}
	for label, want := range monitor.Spec.Selector.MatchLabels {
		if service.Metadata.Labels[label] != want {
			return false
		}
	}
	return true
}

// checkServiceMonitorSelectors reports monitors that scrape no Service and
// monitors whose endpoint port no selected Service exposes, and returns how
// many monitors it inspected so a caller can reject a vacuous check.
func checkServiceMonitorSelectors(repoRoot string) (int, []string, error) {
	services, err := deployMonitorServices(repoRoot)
	if err != nil {
		return 0, nil, err
	}
	monitors, err := readServiceMonitors(filepath.Join(repoRoot, "config", "observability", "service-monitors.yaml"))
	if err != nil {
		return 0, nil, err
	}

	var problems []string
	for _, monitor := range monitors {
		var selected []monitorService
		for _, service := range services {
			if monitor.selects(service) {
				selected = append(selected, service)
			}
		}
		if len(selected) == 0 {
			problems = append(problems, fmt.Sprintf(
				"ServiceMonitor %s selects no Service in deploy/: selector.matchLabels=%v, namespaceSelector.matchNames=%v; "+
					"its metrics are never scraped and its alerts never fire",
				monitor.Metadata.Name, monitor.Spec.Selector.MatchLabels, monitor.Spec.NamespaceSelector.MatchNames,
			))
			continue
		}
		for _, endpoint := range monitor.Spec.Endpoints {
			exposed := false
			for _, service := range selected {
				if service.exposesPort(endpoint.Port) {
					exposed = true
					break
				}
			}
			if !exposed {
				var names []string
				for _, service := range selected {
					names = append(names, service.Metadata.Name)
				}
				sort.Strings(names)
				problems = append(problems, fmt.Sprintf(
					"ServiceMonitor %s scrapes endpoint port %q, but none of the selected Services (%s) exposes that port name",
					monitor.Metadata.Name, endpoint.Port, strings.Join(names, ", "),
				))
			}
		}
	}
	return len(monitors), problems, nil
}

// TestServiceMonitorsSelectDeployServices fails when a ServiceMonitor in
// config/observability selects no Service in deploy/, which is silent at apply
// time: Prometheus simply has no target and the servicer_* alerts never fire.
func TestServiceMonitorsSelectDeployServices(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	checked, problems, err := checkServiceMonitorSelectors(repoRoot)
	if err != nil {
		t.Fatalf("check service monitors: %v", err)
	}
	for _, problem := range problems {
		t.Error(problem)
	}
	if checked == 0 {
		t.Fatal("no ServiceMonitor found in config/observability/service-monitors.yaml; the check would be vacuous")
	}
}

// TestBFFServiceMonitorSelectsBFFService pins the regression where the bff
// Service carried no metadata.labels, so the servicer-bff ServiceMonitor
// matched nothing and the BFF pod port 9090 was never scraped.
func TestBFFServiceMonitorSelectsBFFService(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	services, err := deployMonitorServices(repoRoot)
	if err != nil {
		t.Fatalf("read deploy services: %v", err)
	}
	monitors, err := readServiceMonitors(filepath.Join(repoRoot, "config", "observability", "service-monitors.yaml"))
	if err != nil {
		t.Fatalf("read service monitors: %v", err)
	}

	var monitor *monitorServiceMonitor
	for index := range monitors {
		if monitors[index].Metadata.Name == "servicer-bff" {
			monitor = &monitors[index]
			break
		}
	}
	if monitor == nil {
		t.Fatal("config/observability/service-monitors.yaml is missing the servicer-bff ServiceMonitor")
	}

	var bff *monitorService
	for index := range services {
		if services[index].Metadata.Name == "bff" {
			bff = &services[index]
			break
		}
	}
	if bff == nil {
		t.Fatal("deploy/ is missing the bff Service")
	}
	if !monitor.selects(*bff) {
		t.Fatalf(
			"deploy/bff.yaml Service bff metadata.labels %v do not satisfy servicer-bff selector.matchLabels %v, "+
				"so the servicer-bff ServiceMonitor matches no Service and BFF /metrics on port 9090 is never scraped",
			bff.Metadata.Labels, monitor.Spec.Selector.MatchLabels,
		)
	}
	if !bff.exposesPort("metrics") {
		t.Fatal("deploy/bff.yaml Service bff must expose the metrics port the servicer-bff ServiceMonitor scrapes")
	}
}

// TestCheckServiceMonitorSelectorsRejectsUnlabelledService pins the rule: the
// same Service is scraped once it carries the monitor selector label and
// invisible while the label is absent.
func TestCheckServiceMonitorSelectorsRejectsUnlabelledService(t *testing.T) {
	const monitor = `apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: servicer-bff
  namespace: servicer-system
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: bff
  namespaceSelector:
    matchNames:
      - servicer-system
  endpoints:
    - port: metrics
      path: /metrics
`
	const unlabelledService = `apiVersion: v1
kind: Service
metadata:
  name: bff
  namespace: servicer-system
spec:
  ports:
    - name: http
      port: 8090
    - name: metrics
      port: 9090
`
	const labelledService = `apiVersion: v1
kind: Service
metadata:
  name: bff
  namespace: servicer-system
  labels:
    app.kubernetes.io/name: bff
spec:
  ports:
    - name: http
      port: 8090
    - name: metrics
      port: 9090
`

	tests := []struct {
		name        string
		service     string
		wantProblem string
	}{
		{name: "service without labels is not scraped", service: unlabelledService, wantProblem: "selects no Service"},
		{name: "labelled service is scraped", service: labelledService},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, directory := range []string{filepath.Join(root, "deploy"), filepath.Join(root, "config", "observability")} {
				if err := os.MkdirAll(directory, 0o755); err != nil {
					t.Fatalf("create %s: %v", directory, err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "deploy", "bff.yaml"), []byte(test.service), 0o600); err != nil {
				t.Fatalf("write deploy manifest: %v", err)
			}
			if err := os.WriteFile(filepath.Join(root, "config", "observability", "service-monitors.yaml"), []byte(monitor), 0o600); err != nil {
				t.Fatalf("write service monitor: %v", err)
			}

			checked, problems, err := checkServiceMonitorSelectors(root)
			if err != nil {
				t.Fatalf("checkServiceMonitorSelectors() error = %v", err)
			}
			if checked != 1 {
				t.Fatalf("checked = %d, want 1", checked)
			}
			if test.wantProblem == "" {
				if len(problems) != 0 {
					t.Fatalf("problems = %v, want none", problems)
				}
				return
			}
			if len(problems) != 1 || !strings.Contains(problems[0], test.wantProblem) {
				t.Fatalf("problems = %v, want one containing %q", problems, test.wantProblem)
			}
		})
	}
}
