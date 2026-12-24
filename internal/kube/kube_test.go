package kube

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/naming"
)

func TestSyncExtractionKeepsUnchangedFilesAndRefreshesChangedMtime(t *testing.T) {
	destination := t.TempDir()
	path := filepath.Join(destination, "App.tsx")
	old := time.Unix(100, 0)
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	for _, contents := range []string{"old", "new", "NEW"} {
		var archive bytes.Buffer
		tw := tar.NewWriter(&archive)
		if err := tw.WriteHeader(&tar.Header{Name: "App.tsx", Mode: 0600, Size: 3, ModTime: old}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", syncExtractScript, "test", destination, "App.tsx")
		cmd.Stdin = &archive
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("extract: %v: %s", err, output)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != contents {
			t.Fatalf("contents=%q err=%v", data, err)
		}
		if unchanged := after.ModTime().Equal(before.ModTime()); unchanged != (contents == "old") {
			t.Fatalf("contents=%q: unexpected mtime before=%v after=%v", contents, before.ModTime(), after.ModTime())
		}
	}
}

type captureRunner struct{ payload []byte }

type delayedPodRunner struct {
	captureRunner
	created, running bool
	creationError    error
}

func (r *delayedPodRunner) Run(ctx context.Context, name string, args []string, in io.Reader) ([]byte, error) {
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--for=create") {
		if r.creationError != nil {
			return nil, r.creationError
		}
		r.created = true
		return nil, nil
	}
	if strings.Contains(joined, "--for=jsonpath={.status.phase}=Running") {
		if !r.created {
			return nil, errors.New("error: no matching resources found")
		}
		r.running = true
	}
	return r.captureRunner.Run(ctx, name, args, in)
}

func TestFrontendWaitsForDeploymentToCreatePod(t *testing.T) {
	for _, creationError := range []error{nil, context.DeadlineExceeded, context.Canceled} {
		r := &delayedPodRunner{creationError: creationError}
		c := Client{Run: r, Context: "dev", Namespace: "apps"}
		d := config.Deployable{Name: "web", Kind: "frontend", Port: 3000, ReadinessPath: "/"}
		err := c.ApplyOverlay(context.Background(), config.Config{Namespace: "apps"}, d, "image", "alice", "branch", "rev", "main", "base", "route", time.Now().Add(time.Hour))
		if !errors.Is(err, creationError) {
			t.Fatalf("creation error=%v: ApplyOverlay returned %v", creationError, err)
		}
		if r.running != (creationError == nil) {
			t.Fatalf("creation error=%v: running wait reached=%v", creationError, r.running)
		}
	}
}

func (r *captureRunner) Run(_ context.Context, name string, args []string, in io.Reader) ([]byte, error) {
	if in != nil {
		r.payload, _ = io.ReadAll(in)
	}
	return nil, nil
}

type ownershipRunner struct {
	owned   bool
	writes  []string
	payload []byte
}

func (r *ownershipRunner) Run(_ context.Context, _ string, args []string, in io.Reader) ([]byte, error) {
	if in != nil {
		r.payload, _ = io.ReadAll(in)
		r.writes = append(r.writes, args[4])
	}
	if args[4] != "get" || strings.Contains(strings.Join(args, " "), "jsonpath") {
		return nil, nil
	}
	labels := map[string]string{ManagedLabel: "other"}
	if r.owned {
		labels = map[string]string{ManagedLabel: "dev-cli", OwnerLabel: "alice", RouteLabel: "route"}
	}
	kind, name := args[5], args[6]
	object := map[string]any{"metadata": map[string]any{"name": name, "resourceVersion": "7", "labels": labels}}
	if kind == "service" {
		object["spec"] = map[string]any{"clusterIP": "10.0.0.1", "clusterIPs": []string{"10.0.0.1"}}
	}
	b, _ := json.Marshal(object)
	return b, nil
}
func (*ownershipRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}

func TestOverlayWritesUseOwnershipCAS(t *testing.T) {
	d := config.Deployable{Name: "web", Kind: "frontend", Port: 3000, ReadinessPath: "/ready"}
	cfg := config.Config{Namespace: "apps"}
	for _, owned := range []bool{false, true} {
		r := &ownershipRunner{owned: owned}
		err := (Client{Run: r, Context: "dev", Namespace: "apps"}).ApplyOverlay(context.Background(), cfg, d, "image", "alice", "branch", "rev", "base", "base-rev", "route", time.Now().Add(time.Hour))
		if !owned && (err == nil || len(r.writes) != 0) {
			t.Fatalf("unowned collision err=%v writes=%v", err, r.writes)
		}
		if owned {
			if err != nil {
				t.Fatal(err)
			}
			if len(r.writes) != 1 || r.writes[0] != "replace" || !strings.Contains(string(r.payload), `"resourceVersion":"7"`) || !strings.Contains(string(r.payload), `"clusterIP":"10.0.0.1"`) {
				t.Fatalf("non-CAS update writes=%v payload=%s", r.writes, r.payload)
			}
		}
	}
}

func TestSyncDeletionIsLimitedToPreviousManifest(t *testing.T) {
	removed, err := removedSyncPaths("src/old.ts\nsrc/keep.ts\n", []string{"src/keep.ts", "src/new.ts"})
	if err != nil || !reflect.DeepEqual(removed, []string{"src/old.ts"}) {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	for _, bad := range []string{"../outside", "/etc/passwd", "src/../../outside", ".", "src\\other"} {
		if _, err := removedSyncPaths(bad+"\n", nil); err == nil {
			t.Fatalf("accepted unsafe prior path %q", bad)
		}
		if _, err := removedSyncPaths("", []string{bad}); err == nil {
			t.Fatalf("accepted unsafe current path %q", bad)
		}
	}
}

type uploadRunner struct {
	captureRunner
	fail, same, compareFail bool
	upload, activation      string
}

func (r *uploadRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
	joined := strings.Join(args, " ")
	if len(args) > 4 && args[4] == "cp" {
		r.upload = args[6]
		if r.fail {
			return nil, errors.New("interrupted copy")
		}
	}
	if strings.Contains(joined, "cmp -s") {
		if r.compareFail {
			return nil, errors.New("comparison failed")
		}
		if r.same {
			return []byte("same\n"), nil
		}
		return []byte("different\n"), nil
	}
	if strings.Contains(joined, "&& mv ") {
		r.activation = joined
	}
	return []byte("1"), nil
}

func TestBinaryUploadIsPublishedOnlyAfterSuccessfulCopy(t *testing.T) {
	for _, tc := range []struct{ fail, same, compareFail bool }{{fail: true}, {same: true}, {compareFail: true}, {}} {
		r := &uploadRunner{fail: tc.fail, same: tc.same, compareFail: tc.compareFail}
		c := Client{Run: r, Context: "dev", Namespace: "ns"}
		err := c.SyncBinary(context.Background(), "pod", "app", "/local/binary", "api", "http://localhost:8080/readyz")
		if (err != nil) != (tc.fail || tc.compareFail) {
			t.Fatalf("case=%+v: %v", tc, err)
		}
		if !strings.HasPrefix(r.upload, "pod:/work/upload-") {
			t.Fatalf("unsafe upload: %q", r.upload)
		}
		if (tc.fail || tc.same || tc.compareFail) && r.activation != "" {
			t.Fatalf("unchanged or failed upload was activated: %+v", tc)
		}
		if !tc.fail && !tc.same && !tc.compareFail && !strings.Contains(r.activation, " /work/next && kill -TERM ") {
			t.Fatal("completed upload not atomically published before restart")
		}
	}
}
func (r *captureRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}
func TestOverlayOwnershipAndIsolation(t *testing.T) {
	r := &captureRunner{}
	c := Client{Run: r, Context: "dev", Namespace: "ns"}
	d := config.Deployable{Name: "hello-api", Kind: "backend", Port: 8081, ReadinessPath: "/readyz", ContainerPath: "/app/hello-api"}
	if err := c.ApplyOverlay(context.Background(), config.Config{Namespace: "ns"}, d, "registry/image@sha256:abc", "alice@example.com", "feature/x", "head", "origin/main", "base", "alice-feature-12345678", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	items := list["items"].([]any)
	if len(items) != 3 || items[0].(map[string]any)["kind"] != "ConfigMap" {
		t.Fatalf("backend resources %#v", items)
	}
	metadata := items[1].(map[string]any)["metadata"].(map[string]any)
	labels := metadata["labels"].(map[string]any)
	if labels[ManagedLabel] != "dev-cli" || labels[RouteLabel] != "alice-feature-12345678" {
		t.Fatalf("labels %#v", labels)
	}
	annotations := metadata["annotations"].(map[string]any)
	if annotations["dev-cli.io/branch-original"] != "feature/x" {
		t.Fatalf("annotations %#v", annotations)
	}
	containers := items[1].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	if len(containers) != 1 || containers[0].(map[string]any)["image"] != "registry/image@sha256:abc" {
		t.Fatalf("containers %#v", containers)
	}
}

func TestWorkerOverlayHasNoServiceOrHTTPProbe(t *testing.T) {
	r := &captureRunner{}
	c := Client{Run: r, Context: "dev", Namespace: "ns"}
	d := config.Deployable{Name: "worker", Kind: "worker", ContainerPath: "/app/worker"}
	if err := c.ApplyOverlay(context.Background(), config.Config{Namespace: "ns"}, d, "registry/worker@sha256:abc", "alice", "feature", "head", "main", "base", "route", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || list.Items[0]["kind"] != "ConfigMap" || list.Items[1]["kind"] != "Deployment" {
		t.Fatalf("unexpected worker resources: %+v", list.Items)
	}
	spec := list.Items[1]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	app := spec["containers"].([]any)[0].(map[string]any)
	if app["ports"] != nil || app["readinessProbe"] == nil {
		t.Fatalf("worker port or readiness: %+v", app)
	}
	probe := app["readinessProbe"].(map[string]any)
	if probe["exec"] == nil || probe["httpGet"] != nil {
		t.Fatalf("worker needs process readiness: %+v", probe)
	}
}

func TestWorkerPrivateHTTPReadinessHasNoService(t *testing.T) {
	r := &captureRunner{}
	d := config.Deployable{Name: "worker", Kind: "worker", ContainerPath: "/app/worker", Port: 8000, ReadinessPath: "/readyz"}
	err := (Client{Run: r, Context: "dev", Namespace: "ns"}).ApplyOverlay(context.Background(), config.Config{Namespace: "ns"}, d, "image", "alice", "branch", "rev", "main", "base", "route", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("worker created Service: %+v", list.Items)
	}
	app := list.Items[1]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	probe := app["readinessProbe"].(map[string]any)["httpGet"].(map[string]any)
	if probe["path"] != "/readyz" || probe["port"] != float64(8000) && probe["port"] != 8000 {
		t.Fatalf("private HTTP probe: %+v", probe)
	}
}

func TestWorkloadTemplatePreservesRuntimeContractAndReplacesSelectors(t *testing.T) {
	t.Chdir(t.TempDir())
	template := `{"metadata":{"labels":{"app":"tadoku-api","tier":"base"},"annotations":{"mesh":"enabled"}},"spec":{"serviceAccountName":"tadoku-api","volumes":[{"name":"token","projected":{"sources":[{"serviceAccountToken":{"audience":"tadoku-api","path":"token"}}]}}],"containers":[{"name":"sidecar","image":"sidecar"},{"name":"server","image":"base","args":["--listen=:8000"],"workingDir":"/srv","env":[{"name":"DATABASE_PASSWORD","valueFrom":{"secretKeyRef":{"name":"postgres","key":"password"}}}],"ports":[{"name":"http","containerPort":8000}],"readinessProbe":{"httpGet":{"path":"/healthz","port":"http"}},"resources":{"limits":{"memory":"1Gi"}},"volumeMounts":[{"name":"token","mountPath":"/var/run/token"}]}]}}`
	if err := os.WriteFile("pod.json", []byte(template), 0600); err != nil {
		t.Fatal(err)
	}
	r := &captureRunner{}
	c := Client{Run: r, Context: "dev", Namespace: "tdk-api"}
	d := config.Deployable{Name: "tadoku-api", Kind: "backend", Namespace: "tdk-api", WorkloadTemplate: "pod.json", DevContainer: "server", Port: 8000, ServicePort: 80, ReadinessPath: "/healthz", ContainerPath: "/app/api"}
	if err := c.ApplyOverlay(context.Background(), config.Config{Namespace: "routes"}, d, "registry/api@sha256:abc", "alice", "feature", "head", "origin/main", "base", "route", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	items := list["items"].([]any)
	deployment := items[1].(map[string]any)
	pod := deployment["spec"].(map[string]any)["template"].(map[string]any)
	labels := pod["metadata"].(map[string]any)["labels"].(map[string]any)
	if labels["app"] != nil || labels[RouteLabel] != "route" || labels[ServiceLabel] != "tadoku-api" {
		t.Fatalf("unsafe labels: %#v", labels)
	}
	spec := pod["spec"].(map[string]any)
	if spec["serviceAccountName"] != "tadoku-api" {
		t.Fatalf("service account lost: %#v", spec)
	}
	containers := spec["containers"].([]any)
	if len(containers) != 2 {
		t.Fatalf("containers: %#v", containers)
	}
	server := containers[1].(map[string]any)
	encoded, _ := json.Marshal(server)
	for _, want := range []string{`"secretKeyRef":{"key":"password","name":"postgres"}`, `"args":["--listen=:8000"]`, `"workingDir":"/srv"`, `"memory":"1Gi"`, `"path":"/healthz"`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("lost %s in %s", want, encoded)
		}
	}
	service := items[2].(map[string]any)
	port := service["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["port"]
	if port != float64(80) && port != 80 {
		t.Fatalf("service port = %#v", port)
	}
}

func TestWorkloadTemplateDefaultProbeUsesConfiguredNumericPort(t *testing.T) {
	t.Chdir(t.TempDir())
	template := `{"spec":{"containers":[{"name":"server","ports":[{"name":"api","containerPort":8000}]}]}}`
	if err := os.WriteFile("pod.json", []byte(template), 0600); err != nil {
		t.Fatal(err)
	}
	r := &captureRunner{}
	d := config.Deployable{Name: "api", Kind: "backend", WorkloadTemplate: "pod.json", DevContainer: "server", Port: 8000, ServicePort: 80, ReadinessPath: "/ready", ContainerPath: "/app/api"}
	if err := (Client{Run: r, Context: "dev", Namespace: "apps"}).ApplyOverlay(context.Background(), config.Config{Namespace: "apps"}, d, "image", "alice", "branch", "rev", "base", "base-rev", "route", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Kind string `json:"kind"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name           string `json:"name"`
							ReadinessProbe struct {
								HTTPGet struct {
									Port int `json:"port"`
								} `json:"httpGet"`
							} `json:"readinessProbe"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if item.Kind == "Deployment" && len(item.Spec.Template.Spec.Containers) > 0 {
			if got := item.Spec.Template.Spec.Containers[0].ReadinessProbe.HTTPGet.Port; got != 8000 {
				t.Fatalf("default readiness port = %d", got)
			}
			return
		}
	}
	t.Fatal("deployment not found")
}

func TestWorkloadTemplateRejectsInitContainers(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("pod.json", []byte(`{"spec":{"initContainers":[{"name":"migrate"}],"containers":[{"name":"app"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	err := (Client{Run: &captureRunner{}, Namespace: "ns"}).ApplyOverlay(context.Background(), config.Config{Namespace: "ns"}, config.Deployable{Name: "api", Kind: "backend", Port: 8000, WorkloadTemplate: "pod.json"}, "image", "owner", "branch", "rev", "base", "base-rev", "route", time.Now())
	if err == nil || !strings.Contains(err.Error(), "initContainers") {
		t.Fatalf("error = %v", err)
	}
}

func TestRoutesSupportCrossNamespaceBaseAndPerServiceHosts(t *testing.T) {
	r := &captureRunner{}
	c := Client{Run: r, Context: "dev", Namespace: "routes"}
	cfg := config.Config{Namespace: "routes", IngressHost: "app.dev.lab", ClusterIssuer: "lab-ca-acme", GatewayName: "dev", GatewayNamespace: "gateway"}
	d := config.Deployable{Name: "api", Namespace: "feature-api", PublicHost: "account.dev.lab", PublicPath: "/", InternalHost: "api.internal", Port: 8000, ServicePort: 8080, ReadinessPath: "/ready", BaseService: config.ObjectRef{Name: "api", Namespace: "base-api", Port: 80}, PublicProxy: config.ObjectRef{Name: "oathkeeper", Namespace: "auth", Port: 4455}}
	if err := c.ApplyRoutes(context.Background(), cfg, []config.Deployable{d}, map[string]bool{"api": true}, "owner", "branch", "rev", "base", "base-rev", "route", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(r.payload), `"hostnames":["route.account.dev.lab"]`) || !strings.Contains(string(r.payload), `api-dev-route.feature-api.svc.cluster.local`) || !strings.Contains(string(r.payload), `oathkeeper.auth.svc.cluster.local`) {
		t.Fatalf("wrong multi-namespace route: %s", r.payload)
	}
	var list struct {
		Items []struct {
			Kind string
			Spec struct {
				Hostnames []string
				Rules     []struct{ BackendRefs []struct{ Name string } }
			}
		}
	}
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if item.Kind != "HTTPRoute" {
			continue
		}
		got := item.Spec.Rules[0].BackendRefs[0].Name
		if len(item.Spec.Hostnames) > 0 && item.Spec.Hostnames[0] == "route.account.dev.lab" && got != naming.Resource("proxy-api", "route") {
			t.Fatalf("public route bypasses proxy: %s", got)
		}
		if len(item.Spec.Hostnames) > 0 && item.Spec.Hostnames[0] == "api.internal" && got != naming.Resource("active-api", "route") {
			t.Fatalf("internal route misses overlay: %s", got)
		}
	}
}

func TestRoutesUseOverlayAndBaseIndependently(t *testing.T) {
	r := &captureRunner{}
	c := Client{Run: r, Context: "dev", Namespace: "ns"}
	cfg := config.Config{IngressHost: "playground.dev.lab", ClusterIssuer: "lab-ca-acme", GatewayName: "dev", GatewayNamespace: "gateway-system"}
	ds := []config.Deployable{
		{Name: "hello-api", PublicPath: "/api", Port: 8081},
		{Name: "echo-api", InternalHost: "echo-api.internal", Port: 8082},
	}
	if err := c.ApplyRoutes(context.Background(), cfg, ds, map[string]bool{"hello-api": true}, "alice", "feature/x", "head", "origin/main", "base", "alice-feature-12345678", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	if err := json.Unmarshal(r.payload, &list); err != nil {
		t.Fatal(err)
	}
	items := list["items"].([]any)
	publicBackend := items[3].(map[string]any)["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)["name"]
	filters := items[3].(map[string]any)["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["filters"]
	encoded, _ := json.Marshal(filters)
	if !strings.Contains(string(encoded), `"name":"Cache-Control","value":"no-store"`) || strings.Contains(string(encoded), `"name":"Vary"`) {
		t.Fatalf("public routes allow cross-branch browser caching: %s", encoded)
	}
	internalBackend := items[4].(map[string]any)["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)["name"]
	if publicBackend != naming.Resource("active-hello-api", "alice-feature-12345678") || internalBackend != "echo-api" {
		t.Fatalf("backends public=%v internal=%v", publicBackend, internalBackend)
	}
	for i, want := range []bool{false, true} {
		item := items[i].(map[string]any)
		spec := item["spec"].(map[string]any)
		if item["kind"] != "Backend" || spec["fallback"] != want {
			t.Fatalf("wrong failover tier: %#v", item)
		}
		fqdn := spec["endpoints"].([]any)[0].(map[string]any)["fqdn"].(map[string]any)["hostname"].(string)
		if !strings.HasSuffix(fqdn, ".ns.svc.cluster.local") {
			t.Fatalf("backend escaped namespace: %s", fqdn)
		}
	}
	policy := items[2].(map[string]any)["spec"].(map[string]any)
	dns := policy["dns"].(map[string]any)
	if dns["dnsRefreshRate"] != "1s" || dns["respectDnsTtl"] != false {
		t.Fatalf("overlay DNS convergence is unbounded by the development interval: %#v", dns)
	}
	timeout, _ := policy["timeout"].(map[string]any)
	http, _ := timeout["http"].(map[string]any)
	if http["connectionIdleTimeout"] != "3s" {
		t.Fatalf("Envoy can reuse a connection that the app is closing: %#v", timeout)
	}
}

func TestRouteAdmissionMustMatchCurrentGeneration(t *testing.T) {
	for _, tc := range []struct {
		status     string
		generation int
		want       bool
	}{{"True", 2, true}, {"False", 2, false}, {"True", 1, false}} {
		var routes ObjectList
		data := fmt.Sprintf(`{"items":[{"metadata":{"generation":2},"status":{"parents":[{"conditions":[{"type":"Accepted","status":%q,"observedGeneration":%d},{"type":"ResolvedRefs","status":"True","observedGeneration":2}]}]}}]}`, tc.status, tc.generation)
		if err := json.Unmarshal([]byte(data), &routes); err != nil {
			t.Fatal(err)
		}
		if got := routes.RoutesReady(); got != tc.want {
			t.Fatalf("status=%s generation=%d: got %v", tc.status, tc.generation, got)
		}
	}
	if (ObjectList{}).RoutesReady() {
		t.Fatal("missing routes reported ready")
	}
}

type cleanupRunner struct {
	captureRunner
	objects string
	deleted []string
}

func (r *cleanupRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
	if args[4] == "get" {
		if args[5] != ownedResources {
			return nil, fmt.Errorf("cleanup did not scan all owned resources")
		}
		return []byte(r.objects), nil
	}
	r.deleted = append(r.deleted, strings.Join(args, " "))
	return nil, nil
}

func TestCleanupIncludesOrphanRoutesAndKeepsRenewedGroups(t *testing.T) {
	r := &cleanupRunner{objects: `{"items":[
		{"kind":"HTTPRoute","metadata":{"labels":{"dev-cli.io/route":"orphan"},"annotations":{"dev-cli.io/expires-at":"2026-01-01T00:00:00Z"}}},
		{"kind":"Backend","metadata":{"labels":{"dev-cli.io/route":"active"},"annotations":{"dev-cli.io/expires-at":"2026-01-01T00:00:00Z"}}},
		{"kind":"Deployment","metadata":{"labels":{"dev-cli.io/route":"active"},"annotations":{"dev-cli.io/expires-at":"2026-01-03T00:00:00Z"}}},
		{"kind":"Backend","metadata":{"labels":{},"annotations":{"dev-cli.io/expires-at":"2026-01-01T00:00:00Z"}}}
	]}`}
	c := Client{Run: r, Context: "dev", Namespace: "ns"}
	expiries, err := c.Cleanup(context.Background(), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil || len(expiries) != 2 || len(r.deleted) != 0 {
		t.Fatalf("expiries=%v deletes=%v err=%v", expiries, r.deleted, err)
	}
	if !expiries["orphan"].Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) || !expiries["active"].Equal(time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("incorrect latest expiries: %v", expiries)
	}

}
