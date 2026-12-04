package backend

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func openSandboxClient(objects ...runtime.Object) *fake.FakeDynamicClient {
	return fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{openSandboxGVR: "BatchSandboxList"}, objects...)
}

func readyOpenSandbox(b *OpenSandbox, id string) *unstructured.Unstructured {
	obj := b.buildCR(openSandboxName(id), id)
	obj.SetGeneration(1)
	obj.SetUID("sandbox-uid")
	obj.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `["10.0.0.9"]`})
	obj.Object["status"] = map[string]any{
		"observedGeneration": int64(1), "phase": "Succeed", "ready": int64(1),
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
	}
	return obj
}

func TestOpenSandboxBuildCR(t *testing.T) {
	for _, mcpPort := range []int{0, 9223} {
		t.Run(strconv.Itoa(mcpPort), func(t *testing.T) {
			b := NewOpenSandbox(openSandboxClient(), "agents", "browser:test", "gvisor", 9222, mcpPort, "custom/identity")
			obj := b.buildCR(openSandboxName("Alpha_01"), "Alpha_01")
			if obj.GetAPIVersion() != "sandbox.opensandbox.io/v1alpha1" || obj.GetKind() != "BatchSandbox" || obj.GetNamespace() != "agents" {
				t.Fatalf("wrong resource: %v", obj)
			}
			if err := b.checkOwnership(obj, "Alpha_01"); err != nil {
				t.Fatal(err)
			}
			replicas, _, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
			if replicas != 1 {
				t.Fatalf("replicas=%d", replicas)
			}
			if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "poolRef"); found {
				t.Fatal("direct mode must not select a pool")
			}
			template, _, _ := unstructured.NestedMap(obj.Object, "spec", "template")
			var pod corev1.PodTemplateSpec
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(template, &pod); err != nil {
				t.Fatal(err)
			}
			container := pod.Spec.Containers[0]
			if *pod.Spec.RuntimeClassName != "gvisor" || *pod.Spec.AutomountServiceAccountToken || container.Image != "browser:test" {
				t.Fatalf("unexpected pod spec: %+v", pod.Spec)
			}
			if strings.Join(container.Command, " ") != "node /server.js" || container.ReadinessProbe.TCPSocket.Port.IntVal != 9222 {
				t.Fatalf("entrypoint/readiness: %+v", container)
			}
			env := make(map[string]string)
			for _, e := range container.Env {
				env[e.Name] = e.Value
			}
			if env["PORT"] != "9222" || env["NODE_PATH"] == "" || env["PLAYWRIGHT_BROWSERS_PATH"] != "/ms-playwright" {
				t.Fatalf("missing server environment: %v", env)
			}
			if mcpPort == 0 {
				if _, exists := env["MCP_PORT"]; exists || len(container.Ports) != 1 {
					t.Fatal("WS-only mode must omit MCP_PORT and its container port")
				}
			} else if env["MCP_PORT"] != "9223" || len(container.Ports) != 2 || container.Ports[1].ContainerPort != 9223 {
				t.Fatalf("missing MCP configuration: %+v", container)
			}
		})
	}
	b := NewOpenSandbox(openSandboxClient(), "agents", "browser:test", "", 9222, 0, "playwright-id")
	obj := b.buildCR("pw-alpha", "alpha")
	if _, found, _ := unstructured.NestedString(obj.Object, "spec", "template", "spec", "runtimeClassName"); found {
		t.Fatal("empty RuntimeClass must use the cluster default")
	}
}

func TestOpenSandboxNames(t *testing.T) {
	seen := make(map[string]bool)
	for _, id := range []string{"alpha", "Alpha_01", "has.dots", strings.Repeat("a", 63), strings.Repeat("b", 63)} {
		name := openSandboxName(id)
		if len(validation.IsDNS1123Label(name)) != 0 || name != openSandboxName(id) || seen[name] {
			t.Fatalf("invalid, unstable or colliding name %q for %q", name, id)
		}
		seen[name] = true
	}
	if openSandboxName("alpha") != "pw-alpha" {
		t.Fatal("simple identities should retain readable names")
	}
}

func TestOpenSandboxReadiness(t *testing.T) {
	b := NewOpenSandbox(openSandboxClient(), "agents", "browser:test", "", 9222, 9223, "playwright-id")
	type testCase struct {
		name   string
		change func(*unstructured.Unstructured)
		wantIP string
		err    string
	}
	tests := []testCase{
		{name: "ready", wantIP: "10.0.0.9"},
		{name: "ipv6", change: func(o *unstructured.Unstructured) {
			o.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `["fd00::9"]`})
		}, wantIP: "fd00::9"},
		{name: "stale status", change: func(o *unstructured.Unstructured) { o.SetGeneration(2) }},
		{name: "no status", change: func(o *unstructured.Unstructured) { delete(o.Object, "status") }},
		{name: "pending", change: func(o *unstructured.Unstructured) {
			o.Object["status"].(map[string]any)["phase"] = "Pending"
		}},
		{name: "not ready", change: func(o *unstructured.Unstructured) {
			o.Object["status"].(map[string]any)["ready"] = int64(0)
		}},
		{name: "missing condition", change: func(o *unstructured.Unstructured) {
			delete(o.Object["status"].(map[string]any), "conditions")
		}},
		{name: "false condition", change: func(o *unstructured.Unstructured) {
			o.Object["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
		}},
		{name: "missing annotation", change: func(o *unstructured.Unstructured) { o.SetAnnotations(nil) }},
		{name: "empty endpoints", change: func(o *unstructured.Unstructured) {
			o.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `[]`})
		}},
		{name: "unassigned IP", change: func(o *unstructured.Unstructured) {
			o.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `[""]`})
		}},
		{name: "malformed annotation", change: func(o *unstructured.Unstructured) {
			o.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `{`})
		}, err: "decode endpoints annotation"},
		{name: "hostname forbidden", change: func(o *unstructured.Unstructured) {
			o.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `["other-service"]`})
		}, err: "expected one pod IP"},
		{name: "multiple endpoints", change: func(o *unstructured.Unstructured) {
			o.SetAnnotations(map[string]string{openSandboxEndpointsAnnotation: `["10.0.0.1","10.0.0.2"]`})
		}, err: "expected one pod IP"},
		{name: "wrong replica count", change: func(o *unstructured.Unstructured) {
			o.Object["spec"].(map[string]any)["replicas"] = int64(2)
		}, err: "expected exactly one replica"},
		{name: "invalid replica type", change: func(o *unstructured.Unstructured) {
			o.Object["spec"].(map[string]any)["replicas"] = "one"
		}, err: "int64"},
		{name: "invalid status", change: func(o *unstructured.Unstructured) {
			o.Object["status"] = "invalid"
		}, err: "decode sandbox status"},
		{name: "terminating", change: func(o *unstructured.Unstructured) {
			now := metav1.Now()
			o.SetDeletionTimestamp(&now)
		}, err: "terminating"},
		{name: "failed pod", change: func(o *unstructured.Unstructured) {
			conditions := o.Object["status"].(map[string]any)["conditions"].([]any)
			o.Object["status"].(map[string]any)["conditions"] = append(conditions, map[string]any{
				"type": "PodFailed", "status": "True", "reason": "ContainerFailed", "message": "browser exited",
			})
		}, err: "ContainerFailed: browser exited"},
	}
	for _, phase := range []string{"Failed", "Completed", "Pausing", "Paused"} {
		tests = append(tests, testCase{
			name: phase,
			change: func(o *unstructured.Unstructured) {
				o.Object["status"].(map[string]any)["phase"] = phase
			},
			err: "phase is " + phase,
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := readyOpenSandbox(b, "alpha")
			if tt.change != nil {
				tt.change(obj)
			}
			ip, err := openSandboxIP(obj)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("ip=%s error=%v, want %q", ip, err, tt.err)
				}
			} else if err != nil || ip != tt.wantIP {
				t.Fatalf("ip=%s error=%v, want %q", ip, err, tt.wantIP)
			}
		})
	}
}

func TestOpenSandboxLifecycle(t *testing.T) {
	client := openSandboxClient()
	b := NewOpenSandbox(client, "agents", "browser:test", "", 9222, 9223, "custom/identity")
	client.PrependReactor("create", "batchsandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured)
		ready := readyOpenSandbox(b, obj.GetLabels()["custom/identity"])
		return true, ready, client.Tracker().Create(openSandboxGVR, ready, "agents")
	})
	for range 2 {
		ep, err := b.Ensure(t.Context(), "Alpha_01")
		if err != nil || ep.Addr() != "10.0.0.9:9222" || ep.MCPAddr() != "10.0.0.9:9223" {
			t.Fatalf("endpoint=%+v error=%v", ep, err)
		}
	}
	var creates int
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("Ensure created %d resources, want 1", creates)
	}
	unmanaged := readyOpenSandbox(b, "unmanaged")
	unmanaged.SetLabels(map[string]string{"custom/identity": "unmanaged"})
	foreign := readyOpenSandbox(b, "foreign")
	foreign.SetNamespace("other")
	if err := client.Tracker().Create(openSandboxGVR, unmanaged, "agents"); err != nil {
		t.Fatal(err)
	}
	if err := client.Tracker().Create(openSandboxGVR, foreign, "other"); err != nil {
		t.Fatal(err)
	}
	ids, err := b.List(t.Context())
	if err != nil || len(ids) != 1 || ids[0] != "Alpha_01" {
		t.Fatalf("ids=%v error=%v", ids, err)
	}
	for range 2 {
		if err := b.Delete(t.Context(), "Alpha_01"); err != nil {
			t.Fatal(err)
		}
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "delete" {
			options := action.(ktesting.DeleteAction).GetDeleteOptions()
			if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != "sandbox-uid" {
				t.Fatalf("delete must be scoped to observed resource UID: %+v", options)
			}
		}
	}
	ids, err = b.List(t.Context())
	if err != nil || len(ids) != 0 {
		t.Fatalf("ids=%v error=%v", ids, err)
	}
}

func TestOpenSandboxCreateRace(t *testing.T) {
	client := openSandboxClient()
	b := NewOpenSandbox(client, "agents", "browser:test", "", 9222, 0, "playwright-id")
	client.PrependReactor("create", "batchsandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := readyOpenSandbox(b, "alpha")
		if err := client.Tracker().Create(openSandboxGVR, obj, "agents"); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewAlreadyExists(openSandboxGVR.GroupResource(), obj.GetName())
	})
	ep, err := b.Ensure(t.Context(), "alpha")
	if err != nil || ep.MCPAddr() != "10.0.0.9:9222" {
		t.Fatalf("endpoint=%+v error=%v", ep, err)
	}
}

func TestOpenSandboxWaitsForStatusAndEndpoint(t *testing.T) {
	client := openSandboxClient()
	b := NewOpenSandbox(client, "agents", "browser:test", "", 9222, 9223, "playwright-id")
	reads := 0
	client.PrependReactor("get", "batchsandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
		reads++
		obj := readyOpenSandbox(b, "alpha")
		switch reads {
		case 1, 2:
			// The initial existence check and first poll see an unready pod.
			delete(obj.Object, "status")
		case 3:
			// Status and annotation are separate controller writes.
			obj.SetAnnotations(nil)
		}
		return true, obj, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ep, err := b.Ensure(ctx, "alpha")
	if err != nil || ep.Host != "10.0.0.9" || reads != 4 {
		t.Fatalf("endpoint=%+v reads=%d error=%v", ep, reads, err)
	}
}

func TestOpenSandboxOwnership(t *testing.T) {
	for _, labels := range []map[string]string{
		{"playwright-id": "alpha"},
		{managedByLabel: "true", "playwright-id": "someone-else"},
	} {
		client := openSandboxClient()
		b := NewOpenSandbox(client, "agents", "browser:test", "", 9222, 0, "playwright-id")
		obj := readyOpenSandbox(b, "alpha")
		obj.SetLabels(labels)
		if err := client.Tracker().Create(openSandboxGVR, obj, "agents"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Ensure(t.Context(), "alpha"); err == nil || !strings.Contains(err.Error(), "not managed") {
			t.Fatalf("Ensure accepted another identity's resource: %v", err)
		}
		if err := b.Delete(t.Context(), "alpha"); err == nil || !strings.Contains(err.Error(), "not managed") {
			t.Fatalf("Delete accepted another identity's resource: %v", err)
		}
		if _, err := client.Resource(openSandboxGVR).Namespace("agents").Get(t.Context(), obj.GetName(), metav1.GetOptions{}); err != nil {
			t.Fatal("conflicting resource was deleted")
		}
	}
}

func TestOpenSandboxCancellation(t *testing.T) {
	client := openSandboxClient()
	b := NewOpenSandbox(client, "agents", "browser:test", "", 9222, 0, "playwright-id")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := b.Ensure(ctx, "pending"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
}

func TestOpenSandboxAPIErrors(t *testing.T) {
	for _, verb := range []string{"get", "create", "list", "delete"} {
		t.Run(verb, func(t *testing.T) {
			client := openSandboxClient()
			b := NewOpenSandbox(client, "agents", "browser:test", "", 9222, 0, "playwright-id")
			if verb == "delete" {
				if err := client.Tracker().Create(openSandboxGVR, readyOpenSandbox(b, "alpha"), "agents"); err != nil {
					t.Fatal(err)
				}
			}
			denied := apierrors.NewForbidden(openSandboxGVR.GroupResource(), "pw-alpha", errors.New("denied"))
			client.PrependReactor(verb, "batchsandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, nil, denied
			})
			var err error
			switch verb {
			case "get", "create":
				_, err = b.Ensure(t.Context(), "alpha")
			case "list":
				_, err = b.List(t.Context())
			case "delete":
				err = b.Delete(t.Context(), "alpha")
			}
			if !apierrors.IsForbidden(err) {
				t.Fatalf("lost API error: %v", err)
			}
		})
	}
}
