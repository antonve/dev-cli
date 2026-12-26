package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/antonve/dev-cli/internal/naming"
)

// loggedOutRunner fails every image push once loggedOut is set, like a teardown job without registry credentials.
type loggedOutRunner struct {
	*productionRunner
	loggedOut bool
}

func (r *loggedOutRunner) Run(ctx context.Context, command string, args []string, in io.Reader) ([]byte, error) {
	if r.loggedOut && command == "bazel" && args[0] == "run" {
		return nil, errors.New("push denied")
	}
	return r.productionRunner.Run(ctx, command, args, in)
}

// A production route stays removable after an up that failed while it published the teardown task's image. Teardown
// then undoes the last deploy that ran its hooks, with that deploy's own Job, and the failed one's changes don't count.
func TestProductionDownAfterFailedTeardownImage(t *testing.T) {
	for name, tc := range map[string]struct {
		deployed   bool
		failures   int
		hook, args string // of the failed deploy
	}{
		"redeploy":              {true, 1, "tenant-teardown", "v1"},
		"redeploy, new Job":     {true, 1, "tenant-teardown", "v2"},
		"redeploy, other hook":  {true, 1, "tenant-remove", "v2"},
		"first deploy":          {false, 1, "tenant-teardown", "v1"},
		"first deploy, retried": {false, 2, "tenant-teardown", "v1"},
	} {
		t.Run(name, func(t *testing.T) {
			base, path, registry := productionFixture(t, tc.deployed)
			r := &loggedOutRunner{productionRunner: base}
			configure := func(hook, args string) {
				var cfg map[string]any
				b, _ := os.ReadFile(path)
				if err := json.Unmarshal(b, &cfg); err != nil {
					t.Fatal(err)
				}
				tenant := func(name string) map[string]any {
					return map[string]any{"name": name, "namespace": "ns", "manifest": "tenant.json", "target": "db", "timeout": "5m",
						"container": "tenant", "imageName": "tenant", "pushTarget": "//:tenant_push"}
				}
				cfg["tasks"] = []any{tenant("tenant"), tenant(hook)}
				cfg["hooks"] = map[string]any{"beforeUp": []string{"tenant"}, "afterDown": []string{hook}}
				b, _ = json.Marshal(cfg)
				job := `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"tenant"},"spec":{"template":{"spec":` +
					`{"restartPolicy":"Never","containers":[{"name":"tenant","image":"placeholder","args":["` + args + `"]}]}}}}`
				for name, body := range map[string]string{path: string(b), filepath.Join(filepath.Dir(path), "tenant.json"): job} {
					if err := os.WriteFile(name, []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			dev := func(command string) (string, error) {
				var out bytes.Buffer
				err := run(context.Background(), []string{command, "--config", path, "--owner", "alice"}, &out, &out, r)
				return out.String(), err
			}
			if tc.deployed {
				configure("tenant-teardown", "v1")
				if out, err := dev("up"); err != nil {
					t.Fatalf("up: %v\n%s", err, out)
				}
			}

			configure(tc.hook, tc.args)
			r.loggedOut = true
			r.published.Store(false)
			for range tc.failures {
				if out, err := dev("up"); err == nil || !strings.Contains(err.Error(), "push denied") {
					t.Fatalf("up did not fail at the image: %v\n%s", err, out)
				}
			}
			r.events = nil
			if out, err := dev("down"); err != nil {
				t.Fatalf("down: %v\n%s", err, out)
			}

			if len(r.objects["ns/configmap/"+naming.Resource("lifecycle", naming.RouteKey("alice", "feature/hooks"))]) > 0 {
				t.Fatal("down left the lifecycle marker")
			}
			var ran []string
			for _, event := range r.events {
				if strings.HasPrefix(event, "job:") {
					ran = append(ran, event)
				}
			}
			if !tc.deployed {
				if len(ran) > 0 {
					t.Fatalf("teardown ran %v for a tenant that was never made", ran)
				}
				return
			}
			var job string
			for key, b := range r.objects {
				if strings.Contains(key, "/job/") && jobTask(b) == "tenant-teardown" {
					job = string(b)
				}
			}
			if len(ran) != 1 || !strings.Contains(job, `"image":"`+registry+`/tenant@sha256:abc"`) || !strings.Contains(job, `"args":["v1"]`) {
				t.Fatalf("teardown ran %v, not the last deploy's Job: %s", ran, job)
			}
		})
	}
}

// recordingRunner logs kubectl calls and serves the deployables named in targets, of which affected (all if nil) changed.
type recordingRunner struct {
	*loggedOutRunner
	targets, affected []string
	kubectl           []string
}

func (r *recordingRunner) Run(ctx context.Context, command string, args []string, in io.Reader) ([]byte, error) {
	if command == "kubectl" {
		r.kubectl = append(r.kubectl, strings.Join(args, " "))
	}
	if command == "bazel" && args[0] == "query" && r.affected != nil {
		if strings.Contains(strings.Join(args, " "), "source file") {
			return []byte("//" + filepath.Dir(r.changed) + ":" + filepath.Base(r.changed)), nil
		}
		if strings.Contains(strings.Join(args, " "), "rdeps(") {
			return []byte(strings.Join(r.affected, "\n")), nil
		}
	}
	if command == "bazel" && args[0] == "query" && !strings.Contains(strings.Join(args, " "), "--output=build") {
		return []byte(strings.Join(r.targets, "\n")), nil
	}
	if command == "bazel" && slices.Contains(args, "cquery") && slices.Contains(args, "//:api") {
		return []byte(filepath.Join(r.root, "api-metadata.json")), nil
	}
	return r.loggedOutRunner.Run(ctx, command, args, in)
}

// A failed redeploy that drops a dependency or a deployable leaves what the last hooked deploy made to teardown.
func TestProductionDownUndoesTheLastHookedDeploy(t *testing.T) {
	// "added" selects a deployable only in the failed deploy, so its afterStop must not run.
	for _, dropped := range []string{"dependency", "deployable", "added"} {
		t.Run(dropped, func(t *testing.T) {
			base, path, _ := productionFixture(t, false)
			r := &recordingRunner{loggedOutRunner: &loggedOutRunner{productionRunner: base}, targets: []string{"//:worker", "//:api"}}
			dir := filepath.Dir(path)
			job := func(name string) string {
				return `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":"` + name + `"},"spec":{"template":{"spec":` +
					`{"restartPolicy":"Never","containers":[{"name":"tenant","image":"busybox"}]}}}}`
			}
			for name, body := range map[string]string{
				filepath.Join(dir, "job.json"): job("hook"),
				filepath.Join(dir, "db.json"):  `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"db-${DEV_ROUTE}"},"data":{}}`,
				filepath.Join(dir, "api.yaml"): "spec:\n  containers:\n    - name: app\n      command: [/release-api]\n",
				"api-metadata.json": `{"name":"api","kind":"worker","containerPath":"/app/api","imageName":"api-dev",` +
					`"pushTarget":"//:dev_push","release":{"imageName":"api","pushTarget":"//:branch_push"}}`,
			} {
				if err := os.WriteFile(name, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var original map[string]any
			b, _ := os.ReadFile(path)
			if err := json.Unmarshal(b, &original); err != nil {
				t.Fatal(err)
			}
			configure := func(edit func(map[string]any)) {
				cfg := maps.Clone(original)
				task := func(name string) map[string]any {
					return map[string]any{"name": name, "namespace": "ns", "manifest": "job.json", "target": "db", "timeout": "5m",
						"container": "tenant", "imageName": "tenant", "pushTarget": "//:tenant_push"}
				}
				cfg["tasks"] = []any{task("tenant"), task("tenant-teardown"), task("set"), task("clear")}
				cfg["deployables"] = map[string]any{"worker": map[string]any{"workloadTemplate": "worker.yaml"},
					"api": map[string]any{"workloadTemplate": "api.yaml"}}
				cfg["hooks"] = map[string]any{"beforeUp": []string{"tenant"}, "afterDown": []string{"tenant-teardown"},
					"deployables": map[string]any{"worker": map[string]any{"beforeStart": []string{"set"}, "afterStop": []string{"clear"}}}}
				cfg["dependencies"] = []any{map[string]any{"name": "db", "namespace": "ns", "manifest": "db.json", "retention": "down"}}
				edit(cfg)
				b, _ := json.Marshal(cfg)
				if err := os.WriteFile(path, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			dev := func(args ...string) (string, error) {
				var out bytes.Buffer
				err := run(context.Background(), append(args, "--config", path, "--owner", "alice"), &out, &out, r)
				return out.String(), err
			}
			route := naming.RouteKey("alice", "feature/hooks")

			// The first deploy runs every hook and records the dependency, then stops at the overlay.
			configure(func(map[string]any) {})
			if dropped == "added" {
				r.affected = []string{"//:api"}
			}
			r.stopOverlay = true
			if out, err := dev("up"); err == nil || err.Error() != "overlay boundary" {
				t.Fatalf("first up did not reach the overlay: %v\n%s", err, out)
			}
			r.stopOverlay = false

			// The second drops one of them and fails at the image.
			configure(func(cfg map[string]any) {
				if dropped == "dependency" {
					delete(cfg, "dependencies")
					return
				}
				if dropped == "added" {
					return
				}
				delete(cfg["deployables"].(map[string]any), "worker")
				delete(cfg["hooks"].(map[string]any), "deployables")
			})
			switch dropped {
			case "deployable":
				r.targets = []string{"//:api"}
			case "added":
				r.affected = nil
			}
			r.loggedOut = true
			r.published.Store(false)
			if out, err := dev("up"); err == nil || !strings.Contains(err.Error(), "push denied") {
				t.Fatalf("second up did not fail at the image: %v\n%s", err, out)
			}

			r.events, r.kubectl = nil, nil
			if out, err := dev("down"); err != nil {
				t.Fatalf("down: %v\n%s", err, out)
			}
			if dropped == "dependency" && !strings.Contains(strings.Join(r.kubectl, "\n"), "get configmap db-"+route) {
				t.Fatalf("down never looked for the dependency the first deploy made: %v", r.kubectl)
			}
			if dropped == "deployable" && eventIndex(r.events, "job:clear") < 0 {
				t.Fatalf("down skipped the dropped deployable's afterStop: %v", r.events)
			}
			if dropped == "added" && eventIndex(r.events, "job:clear") >= 0 {
				t.Fatalf("down ran the afterStop of a deployable that never started: %v", r.events)
			}
		})
	}
}

func TestProductionDownWithoutMarker(t *testing.T) {
	base, path, _ := productionFixture(t, false)
	route := naming.RouteKey("alice", "feature/hooks")
	base.objects["ns/service/worker-"+route] = []byte(`{"kind":"Service"}`)
	for _, want := range []string{"removed route " + route, "no environment for this owner and branch"} {
		var out bytes.Buffer
		err := run(context.Background(), []string{"down", "--config", path, "--owner", "alice"}, &out, &out, base)
		if err != nil || out.String() != want+" local-loop-stopped=false\n" {
			t.Fatalf("down: got %q, %v, want %q with local loop status", out.String(), err, want)
		}
	}
}
