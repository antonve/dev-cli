package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/antonve/dev-cli/internal/kube"
	"github.com/antonve/dev-cli/internal/naming"
)

type taskLockRunner struct {
	*headlessRunner
	t              *testing.T
	name, scenario string
}

func (r *taskLockRunner) Run(ctx context.Context, command string, args []string, in io.Reader) ([]byte, error) {
	if command != "kubectl" {
		return r.headlessRunner.Run(ctx, command, args, in)
	}
	key := "locks/lease/" + r.name
	if args[4] == "delete" && args[5] == "--raw" {
		r.events = append(r.events, "delete-lease")
		if args[3] != "locks" || args[6] != "/apis/coordination.k8s.io/v1/namespaces/locks/leases/"+r.name || strings.Join(args[7:], " ") != "-f -" {
			r.t.Fatalf("unexpected delete: %v", args)
		}
		var options struct {
			Preconditions struct{ UID, ResourceVersion string }
		}
		if err := json.NewDecoder(in).Decode(&options); err != nil {
			r.t.Fatal(err)
		}
		if options.Preconditions.UID != "lease-uid" || options.Preconditions.ResourceVersion != "42" {
			r.t.Fatalf("unsafe delete: %+v", options)
		}
		switch r.scenario {
		case "forbidden":
			return nil, errors.New("Forbidden")
		case "reacquired":
			r.objects[key] = bytes.ReplaceAll(r.objects[key], []byte(`"resourceVersion":"42"`), []byte(`"resourceVersion":"43"`))
			r.objects[key] = bytes.ReplaceAll(r.objects[key], []byte(`"holderIdentity":""`), []byte(`"holderIdentity":"ns/new"`))
			return nil, errors.New("Conflict")
		}
		delete(r.objects, key)
		return nil, nil
	}
	out, err := r.headlessRunner.Run(ctx, command, args, in)
	// Model the API response after the last Job releases its Lease.
	if args[4] == "replace" && args[3] == "locks" && eventIndex(r.events, "complete:after") >= 0 {
		var obj map[string]any
		if err := json.Unmarshal(r.objects[key], &obj); err != nil {
			r.t.Fatal(err)
		}
		meta := obj["metadata"].(map[string]any)
		meta["uid"], meta["resourceVersion"] = "lease-uid", "42"
		switch r.scenario {
		case "held":
			obj["spec"].(map[string]any)["holderIdentity"] = "ns/new"
		case "foreign":
			meta["labels"].(map[string]any)[kube.ManagedLabel] = "other"
		case "wrong target":
			meta["annotations"].(map[string]any)["dev-cli.io/task-target"] = "other"
		case "wrong namespace":
			meta["namespace"] = "elsewhere"
		case "missing uid":
			delete(meta, "uid")
		case "missing version":
			delete(meta, "resourceVersion")
		}
		r.objects[key], _ = json.Marshal(obj)
	}
	return out, err
}

func TestDownTaskLease(t *testing.T) {
	for _, scenario := range []string{
		"checkout", "recorded", "shared", "shared stop", "shared after", "held", "foreign",
		"wrong target", "wrong namespace", "missing uid", "missing version", "forbidden", "reacquired", "failed hook",
	} {
		t.Run(scenario, func(t *testing.T) {
			base, cfg := headlessFixture(t)
			cfg.Dependencies = nil
			cfg.Namespaces, cfg.TaskLockNamespace = []string{"ns", "locks"}, "locks"
			for i, task := range cfg.Tasks {
				cfg.Tasks[i].Target = "db.data/tenant-${DEV_ROUTE}"
				if scenario == "shared" || scenario == "shared "+task.Name {
					// A fixed target can look exactly like a rendered route target.
					cfg.Tasks[i].Target = "db.data/tenant-" + naming.RouteKey("alice", "feature/hooks")
				}
			}
			b, _ := json.Marshal(cfg)
			if err := os.WriteFile("config.json", b, 0600); err != nil {
				t.Fatal(err)
			}
			route := upToOverlay(t, base, "alice")
			r := &taskLockRunner{headlessRunner: base, t: t, scenario: scenario}
			for key := range r.objects {
				if name, ok := strings.CutPrefix(key, "locks/lease/"); ok {
					r.name = name
				}
			}
			if r.name == "" {
				t.Fatal("up did not leave the task Lease")
			}
			r.objects["locks/lease/other"] = []byte(`{"kind":"Lease"}`)
			args := []string{"down", "--config", "config.json", "--owner", "alice"}
			if scenario == "recorded" || scenario == "shared" {
				leaveCheckout(t, base)
				args = []string{"down", "--headless", "--namespace", "ns", "--route", route}
			}
			if scenario == "failed hook" {
				r.failTask = "after"
			}
			var out bytes.Buffer
			err := run(context.Background(), args, &out, &out, r)
			if scenario == "failed hook" {
				if err == nil || !strings.Contains(err.Error(), "task after failed") {
					t.Fatalf("expected hook failure: %v", err)
				}
			} else if err != nil || r.objects[markerKey(route)] != nil {
				t.Fatalf("teardown failed: %v\n%s", err, out.String())
			}
			wantDelete := scenario == "checkout" || scenario == "recorded"
			refused := scenario == "forbidden" || scenario == "reacquired"
			if refused && !strings.Contains(out.String(), "warning:") {
				t.Fatalf("missing warning: %s", out.String())
			}
			if (r.objects["locks/lease/"+r.name] == nil) != wantDelete || r.objects["locks/lease/other"] == nil {
				t.Fatalf("wrong Lease state after down: %v\n%s", r.events, out.String())
			}
			if wantDelete || refused {
				assertOrder(t, r.events, [2]string{"complete:after", "delete-lease"}, [2]string{"delete-lease", "delete-marker"})
			} else if eventIndex(r.events, "delete-lease") >= 0 {
				t.Fatalf("unsafe deletion: %v", r.events)
			}
		})
	}
}
