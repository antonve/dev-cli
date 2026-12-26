package kube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/antonve/dev-cli/internal/config"
)

type resourceRunner struct {
	objects    map[string][]byte
	deletes    []string
	calls      []string
	failJob    bool
	activeJob  bool
	lostCreate bool
	rawPath    string
	rawBody    []byte
}

func (r *resourceRunner) key(args []string, kind, name string) string {
	return args[3] + "/" + strings.ToLower(kind) + "/" + name
}
func (r *resourceRunner) Run(_ context.Context, _ string, args []string, in io.Reader) ([]byte, error) {
	verb := args[4]
	r.calls = append(r.calls, strings.Join(args, " "))
	if verb == "api-resources" {
		if strings.Contains(strings.Join(args, " "), "acid.zalan.do") {
			return []byte("postgresqls acid.zalan.do/v1 true postgresql [get delete]\n"), nil
		}
		return []byte("configmaps cm v1 true ConfigMap [get delete]\n"), nil
	}
	if verb == "delete" && args[5] == "--raw" {
		r.rawPath = args[6]
		r.rawBody, _ = io.ReadAll(in)
		parts := strings.Split(args[6], "/")
		namespace, resource, name := parts[len(parts)-3], parts[len(parts)-2], parts[len(parts)-1]
		kind := strings.TrimSuffix(resource, "s")
		delete(r.objects, namespace+"/"+kind+"/"+name)
		return nil, nil
	}
	if strings.Contains(strings.Join(args, " "), "--dry-run=server") {
		b, _ := io.ReadAll(in)
		return b, nil
	}
	if verb == "get" {
		return r.objects[r.key(args, args[5], args[6])], nil
	}
	if verb == "delete" {
		r.deletes = append(r.deletes, strings.Join(args, " "))
		delete(r.objects, r.key(args, args[5], args[6]))
		return nil, nil
	}
	if verb == "wait" {
		return nil, nil
	}
	if verb != "apply" && verb != "create" && verb != "replace" {
		return nil, nil
	}
	b, _ := io.ReadAll(in)
	var object map[string]any
	if err := json.Unmarshal(b, &object); err != nil {
		return nil, err
	}
	objects := []any{object}
	if object["kind"] == "List" {
		objects = object["items"].([]any)
	}
	for _, value := range objects {
		item := value.(map[string]any)
		metadata := item["metadata"].(map[string]any)
		name := metadata["name"].(string)
		kind := item["kind"].(string)
		key := r.key(args, kind, name)
		if verb == "create" && r.objects[key] != nil {
			return nil, errors.New("already exists")
		}
		if kind == "Lease" {
			metadata["resourceVersion"] = "2"
		} else if !strings.Contains(strings.Join(args, " "), "--dry-run=server") {
			metadata["uid"] = name + "-uid"
		}
		if kind == "Job" {
			if r.activeJob {
				item["status"] = map[string]any{"active": 1}
			} else if r.failJob {
				item["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Failed", "status": "True"}}}
			} else {
				item["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
			}
		}
		r.objects[key], _ = json.Marshal(item)
		if kind == "Job" && r.lostCreate {
			return nil, errors.New("lost create response")
		}
	}
	return nil, nil
}

func TestProvisionJSONPathReadiness(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := osWrite("postgres.json", `{"apiVersion":"acid.zalan.do/v1","kind":"postgresql","metadata":{"name":"db-${DEV_ROUTE}"},"spec":{}}`); err != nil {
		t.Fatal(err)
	}
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	d := config.Dependency{Name: "db", Namespace: "apps", Manifest: "postgres.json", Retention: "retain", Readiness: []config.Readiness{{Resource: "postgresql", Name: "db-${DEV_ROUTE}", JSONPath: ".status.PostgresClusterStatus", Value: "Running"}}}
	if err := c.Provision(context.Background(), d, "alice", "route-a"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(r.calls, "\n")
	if !strings.Contains(joined, `--for=jsonpath={.status.PostgresClusterStatus}=Running`) || strings.Contains(joined, "condition=jsonpath") {
		t.Fatalf("invalid readiness command:\n%s", joined)
	}
}
func (*resourceRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}

func TestProvisionIsIdempotentAndCollisionSafe(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := osWrite("dependency.json", `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"db-${DEV_ROUTE}"},"data":{"endpoint":"postgres"}}`); err != nil {
		t.Fatal(err)
	}
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	d := config.Dependency{Name: "db", Namespace: "apps", Manifest: "dependency.json", Retention: "retain"}
	for range 2 {
		if err := c.Provision(context.Background(), d, "alice", "route-a"); err != nil {
			t.Fatal(err)
		}
	}
	key := "apps/configmap/db-route-a"
	if r.objects[key] == nil {
		t.Fatalf("missing %s", key)
	}
	r.objects["apps/configmap/db-route-b"] = []byte(`{"metadata":{"labels":{"app":"shared"}}}`)
	if err := c.Provision(context.Background(), d, "bob", "route-b"); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("collision error = %v", err)
	}
	if _, err := c.RemoveDependency(context.Background(), d, "alice", "route-a"); err != nil {
		t.Fatal(err)
	}
	if r.objects[key] == nil {
		t.Fatal("retained dependency was deleted")
	}
}

func TestChangedManifestCannotDeleteOlderRetainedObject(t *testing.T) {
	t.Chdir(t.TempDir())
	path := "dependency.json"
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	if err := osWrite(path, `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"retained-${DEV_ROUTE}"}}`); err != nil {
		t.Fatal(err)
	}
	retained := config.Dependency{Name: "db", Namespace: "apps", Manifest: path, Retention: "retain"}
	if err := c.Provision(context.Background(), retained, "alice", "route-a"); err != nil {
		t.Fatal(err)
	}
	if err := osWrite(path, `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"disposable-${DEV_ROUTE}"}}`); err != nil {
		t.Fatal(err)
	}
	disposable := config.Dependency{Name: "db", Namespace: "apps", Manifest: path, Retention: "down"}
	if err := c.Provision(context.Background(), disposable, "alice", "route-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RemoveDependency(context.Background(), disposable, "alice", "route-a"); err != nil {
		t.Fatal(err)
	}
	if r.objects["apps/configmap/retained-route-a"] == nil {
		t.Fatal("older retained object was deleted")
	}
	if r.objects["apps/configmap/disposable-route-a"] != nil {
		t.Fatal("disposable object was not deleted")
	}
	if r.rawPath != "/api/v1/namespaces/apps/configmaps/disposable-route-a" {
		t.Fatalf("raw delete path = %q", r.rawPath)
	}
	var options struct {
		Kind          string `json:"kind"`
		Preconditions struct {
			UID string `json:"uid"`
		} `json:"preconditions"`
	}
	if err := json.Unmarshal(r.rawBody, &options); err != nil || options.Kind != "DeleteOptions" || options.Preconditions.UID != "disposable-route-a-uid" {
		t.Fatalf("delete options = %#v err=%v body=%s", options, err, r.rawBody)
	}
}

func TestTaskTargetLeaseSerializesAcrossTasksAndOwners(t *testing.T) {
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	a := config.Task{Name: "migrate", Namespace: "apps", Target: "postgres.apps", Timeout: "1m"}
	release, err := c.acquireTaskLock(context.Background(), a, "locks", "apps/migrate-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var encoded struct {
		Spec struct {
			RenewTime string `json:"renewTime"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(r.objects["locks/lease/"+lockName(a.Target)], &encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(microTimeFormat, encoded.Spec.RenewTime); err != nil {
		t.Fatalf("invalid Kubernetes MicroTime %q: %v", encoded.Spec.RenewTime, err)
	}
	b := a
	b.Name = "seed"
	if _, err := c.acquireTaskLock(context.Background(), b, "locks", "other/seed-b", time.Minute); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("second lock = %v", err)
	}
}

func TestTaskResolvesInitContainerImage(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := osWrite("job.json", `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"ignored"},"spec":{"template":{"spec":{"restartPolicy":"Never","initContainers":[{"name":"migrate","image":"invalid.example/unresolved"}],"containers":[{"name":"grants","image":"postgres@sha256:pinned"}]}}}}`); err != nil {
		t.Fatal(err)
	}
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Target: "postgres.apps", Manifest: "job.json", Timeout: "1m", Container: "migrate"}
	if err := c.RunTask(context.Background(), task, "locks", "migration@sha256:resolved", "revision", "alice", "route-a"); err != nil {
		t.Fatal(err)
	}
	for key, body := range r.objects {
		if !strings.HasPrefix(key, "apps/job/") {
			continue
		}
		var job struct {
			Spec struct {
				Template struct {
					Spec struct {
						InitContainers []struct{ Image string }
						Containers     []struct{ Image string }
					}
				}
			}
		}
		if err := json.Unmarshal(body, &job); err != nil {
			t.Fatal(err)
		}
		pod := job.Spec.Template.Spec
		if pod.InitContainers[0].Image != "migration@sha256:resolved" || pod.Containers[0].Image != "postgres@sha256:pinned" {
			t.Fatalf("task did not preserve resolved migration and pinned post-step: %s", body)
		}
		return
	}
	t.Fatal("task created no Job")
}

func TestExpiredLeaseDoesNotBypassActiveJob(t *testing.T) {
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Target: "postgres.apps", Timeout: "1m"}
	release, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/migrate-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var held map[string]any
	key := "locks/lease/" + lockName(task.Target)
	if err := json.Unmarshal(r.objects[key], &held); err != nil {
		t.Fatal(err)
	}
	held["spec"].(map[string]any)["renewTime"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	r.objects[key], _ = json.Marshal(held)
	r.objects["apps/job/migrate-a"] = []byte(`{"status":{"active":1}}`)
	if _, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/seed-b", time.Minute); err == nil {
		t.Fatal("expired lock bypassed active Job")
	}
}

func TestExpiredLeaseDoesNotBypassAbsentJob(t *testing.T) {
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Target: "postgres.apps", Timeout: "1m"}
	if _, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/paused-job", time.Minute); err != nil {
		t.Fatal(err)
	}
	key := "locks/lease/" + lockName(task.Target)
	var held map[string]any
	if err := json.Unmarshal(r.objects[key], &held); err != nil {
		t.Fatal(err)
	}
	held["spec"].(map[string]any)["renewTime"] = time.Now().Add(-time.Hour).Format(microTimeFormat)
	r.objects[key], _ = json.Marshal(held)
	if _, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/new-job", time.Minute); err == nil || !strings.Contains(err.Error(), "lease/"+lockName(task.Target)) {
		t.Fatalf("expired absent-Job holder was replaced: %v", err)
	}
}

func TestTerminalPriorJobCannotProveNewInvocationFinished(t *testing.T) {
	r := &resourceRunner{objects: map[string][]byte{}}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Target: "postgres.apps", Timeout: "1m"}
	r.objects["apps/job/old-job"] = []byte(`{"status":{"conditions":[{"type":"Complete","status":"True"}]}}`)
	releaseOld, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/old-job", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a lost release from the completed invocation, then acquire the
	// next unique Job identity using terminal proof for exactly old-job.
	_ = releaseOld
	releaseNew, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/new-job", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseNew()
	if _, err := c.acquireTaskLock(context.Background(), task, "locks", "apps/third-job", time.Minute); err == nil {
		t.Fatal("terminal old Job incorrectly proved the new invocation finished")
	}
}

func TestTaskTimeoutRetainsLockWhileJobMayRun(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := osWrite("job.json", `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"ignored"},"spec":{"template":{"spec":{"restartPolicy":"Never","containers":[{"name":"migrate","image":"migration"}]}}}}`); err != nil {
		t.Fatal(err)
	}
	r := &resourceRunner{objects: map[string][]byte{}, activeJob: true}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Manifest: "job.json", Target: "postgres.apps", Timeout: "20ms"}
	if err := c.RunTask(context.Background(), task, "locks", "", "rev", "alice", "route-a"); err == nil {
		t.Fatal("expected timeout")
	}
	var held lease
	if err := json.Unmarshal(r.objects["locks/lease/"+lockName(task.Target)], &held); err != nil {
		t.Fatal(err)
	}
	if held.Spec.Holder == "" {
		t.Fatal("active task lock was released")
	}
}

func TestAmbiguousTaskCreateRetainsLock(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := osWrite("job.json", `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"ignored"},"spec":{"template":{"spec":{"restartPolicy":"Never","containers":[{"name":"migrate","image":"migration"}]}}}}`); err != nil {
		t.Fatal(err)
	}
	r := &resourceRunner{objects: map[string][]byte{}, lostCreate: true}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Manifest: "job.json", Target: "postgres.apps", Timeout: "1m"}
	if err := c.RunTask(context.Background(), task, "locks", "", "rev", "alice", "route-a"); err == nil || !strings.Contains(err.Error(), "lost create response") {
		t.Fatalf("task error = %v", err)
	}
	var held lease
	if err := json.Unmarshal(r.objects["locks/lease/"+lockName(task.Target)], &held); err != nil {
		t.Fatal(err)
	}
	if held.Spec.Holder == "" {
		t.Fatal("ambiguous task create released the target lock")
	}
}

func TestFailedTaskReturnsBeforeDependentStartup(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := osWrite("job.json", `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"ignored"},"spec":{"template":{"spec":{"restartPolicy":"Never","containers":[{"name":"migrate","image":"migration@sha256:abc"}]}}}}`); err != nil {
		t.Fatal(err)
	}
	r := &resourceRunner{objects: map[string][]byte{}, failJob: true}
	c := Client{Run: r, Context: "dev", Namespace: "apps"}
	task := config.Task{Name: "migrate", Namespace: "apps", Manifest: "job.json", Target: "postgres.apps", Timeout: "1s"}
	err := c.RunTask(context.Background(), task, "locks", "", "revision", "alice", "route-a")
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("task error = %v", err)
	}
	if len(r.deletes) != 0 {
		t.Fatalf("task rerun deleted prior history: %v", r.deletes)
	}
}

func osWrite(path, contents string) error { return os.WriteFile(path, []byte(contents), 0600) }
