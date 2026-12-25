package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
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
