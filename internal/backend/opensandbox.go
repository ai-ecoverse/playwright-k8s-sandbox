package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
)

var openSandboxGVR = schema.GroupVersionResource{
	Group: "sandbox.opensandbox.io", Version: "v1alpha1", Resource: "batchsandboxes",
}

const openSandboxEndpointsAnnotation = "sandbox.opensandbox.io/endpoints"

// OpenSandbox provisions a single-replica BatchSandbox directly through the
// Kubernetes controller, without the OpenSandbox lifecycle server or gateway.
type OpenSandbox struct {
	client               dynamic.NamespaceableResourceInterface
	namespace            string
	image                string
	runtimeClass         string
	port                 int
	mcpPort              int
	playwrightIDLabelKey string
}

func NewOpenSandbox(dc dynamic.Interface, namespace, image, runtimeClass string, port, mcpPort int, labelKey string) *OpenSandbox {
	return &OpenSandbox{
		client: dc.Resource(openSandboxGVR), namespace: namespace,
		image: image, runtimeClass: runtimeClass,
		port: port, mcpPort: mcpPort, playwrightIDLabelKey: labelKey,
	}
}

func openSandboxName(id string) string {
	if name := "pw-" + id; len(validation.IsDNS1123Label(name)) == 0 {
		return name
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("pw-%x", sum[:30])
}

func (b *OpenSandbox) checkOwnership(obj *unstructured.Unstructured, id string) error {
	labels := obj.GetLabels()
	if labels[managedByLabel] != "true" || labels[b.playwrightIDLabelKey] != id {
		return fmt.Errorf("BatchSandbox %s is not managed by this proxy for identity %q", obj.GetName(), id)
	}
	return nil
}

func (b *OpenSandbox) Ensure(ctx context.Context, id string) (Endpoint, error) {
	name := openSandboxName(id)
	client := b.client.Namespace(b.namespace)
	if _, err := client.Get(ctx, name, metav1.GetOptions{}); err != nil {
		if !isNotFound(err) {
			return Endpoint{}, fmt.Errorf("get BatchSandbox %s: %w", name, err)
		}
		if _, err := client.Create(ctx, b.buildCR(name, id), metav1.CreateOptions{}); err != nil && !isAlreadyExists(err) {
			return Endpoint{}, fmt.Errorf("create BatchSandbox %s: %w", name, err)
		}
	}

	var ip string
	err := wait.PollUntilContextCancel(ctx, 500*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		obj, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if err := b.checkOwnership(obj, id); err != nil {
			return false, err
		}
		ip, err = openSandboxIP(obj)
		return ip != "", err
	})
	if err != nil {
		return Endpoint{}, fmt.Errorf("BatchSandbox %s not ready: %w", name, err)
	}
	return Endpoint{Host: ip, Port: b.port, MCPPort: b.mcpPort}, nil
}

func openSandboxIP(obj *unstructured.Unstructured) (string, error) {
	if obj.GetDeletionTimestamp() != nil {
		return "", fmt.Errorf("sandbox is terminating")
	}
	replicas, _, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if err != nil {
		return "", err
	}
	if replicas != 1 {
		return "", fmt.Errorf("expected exactly one replica, got %d", replicas)
	}
	var state struct {
		Status struct {
			ObservedGeneration int64  `json:"observedGeneration"`
			Phase              string `json:"phase"`
			Ready              int64  `json:"ready"`
			Conditions         []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &state); err != nil {
		return "", fmt.Errorf("decode sandbox status: %w", err)
	}
	status := state.Status
	if status.ObservedGeneration < obj.GetGeneration() {
		return "", nil
	}
	switch status.Phase {
	case "Failed", "Completed", "Pausing", "Paused":
		return "", fmt.Errorf("sandbox phase is %s: %v", status.Phase, status.Conditions)
	}
	if status.Phase != "Succeed" || status.Ready != 1 {
		return "", nil
	}
	ready := false
	for _, condition := range status.Conditions {
		if condition.Type == "PodFailed" && condition.Status == "True" {
			return "", fmt.Errorf("sandbox pod failed: %s: %s", condition.Reason, condition.Message)
		}
		if condition.Type == "Ready" && condition.Status == "True" {
			ready = true
		}
	}
	if !ready {
		return "", nil
	}
	// The controller patches endpoints after status, so Ready can appear before
	// the annotation. It encodes pod IPs as a JSON string array, not host:port.
	raw := obj.GetAnnotations()[openSandboxEndpointsAnnotation]
	if raw == "" {
		return "", nil
	}
	var ips []string
	if err := json.Unmarshal([]byte(raw), &ips); err != nil {
		return "", fmt.Errorf("decode endpoints annotation: %w", err)
	}
	if len(ips) == 0 || len(ips) == 1 && ips[0] == "" {
		return "", nil
	}
	if len(ips) != 1 || net.ParseIP(ips[0]) == nil {
		return "", fmt.Errorf("expected one pod IP in endpoints annotation, got %q", ips)
	}
	return ips[0], nil
}

func (b *OpenSandbox) Delete(ctx context.Context, id string) error {
	client := b.client.Namespace(b.namespace)
	obj, err := client.Get(ctx, openSandboxName(id), metav1.GetOptions{})
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get BatchSandbox for deletion: %w", err)
	}
	if err := b.checkOwnership(obj, id); err != nil {
		return err
	}
	uid := obj.GetUID()
	err = client.Delete(ctx, obj.GetName(), metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("delete BatchSandbox %s: %w", obj.GetName(), err)
	}
	return nil
}

func (b *OpenSandbox) List(ctx context.Context) ([]string, error) {
	list, err := b.client.Namespace(b.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: managedByLabel + "=true",
	})
	if err != nil {
		return nil, fmt.Errorf("list BatchSandboxes: %w", err)
	}
	ids := make([]string, 0, len(list.Items))
	for _, obj := range list.Items {
		if id := obj.GetLabels()[b.playwrightIDLabelKey]; id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (b *OpenSandbox) buildCR(name, id string) *unstructured.Unstructured {
	env := []any{
		map[string]any{"name": "PORT", "value": fmt.Sprint(b.port)},
		map[string]any{"name": "NODE_PATH", "value": "/usr/local/lib/node_modules"},
		map[string]any{"name": "PLAYWRIGHT_BROWSERS_PATH", "value": "/ms-playwright"},
		map[string]any{"name": "CHROMIUM_ARGS", "value": "--no-sandbox,--disable-setuid-sandbox,--disable-dev-shm-usage,--disable-gpu"},
	}
	ports := []any{map[string]any{"name": "playwright", "containerPort": int64(b.port)}}
	if b.mcpPort != 0 {
		env = append(env, map[string]any{"name": "MCP_PORT", "value": fmt.Sprint(b.mcpPort)})
		ports = append(ports, map[string]any{"name": "mcp", "containerPort": int64(b.mcpPort)})
	}
	podSpec := map[string]any{
		"automountServiceAccountToken": false,
		"restartPolicy":                "Always",
		"containers": []any{map[string]any{
			"name": "playwright", "image": b.image,
			"command": []any{"node", "/server.js"},
			"env":     env, "ports": ports,
			"readinessProbe": map[string]any{
				"tcpSocket":     map[string]any{"port": int64(b.port)},
				"periodSeconds": int64(2), "failureThreshold": int64(60),
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "250m", "memory": "512Mi"},
				"limits":   map[string]any{"cpu": "2", "memory": "2Gi"},
			},
			"securityContext": map[string]any{"allowPrivilegeEscalation": false},
		}},
	}
	if b.runtimeClass != "" {
		podSpec["runtimeClassName"] = b.runtimeClass
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox",
		"metadata": map[string]any{
			"name": name, "namespace": b.namespace,
			"labels": map[string]any{managedByLabel: "true", b.playwrightIDLabelKey: id},
		},
		"spec": map[string]any{
			"replicas": int64(1),
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{managedByLabel: "true"},
				},
				"spec": podSpec,
			},
		},
	}}
}
