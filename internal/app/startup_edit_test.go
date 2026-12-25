package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/naming"
)

// startupRunner has one running pod and counts how often the CLI brings it the current sources.
type startupRunner struct {
	*certificateRunner
	builds, installs, listings     atomic.Int32
	delivered, onPush, onFirstSync func()
	synced                         bool
}

func (r *startupRunner) Run(ctx context.Context, command string, args []string, in io.Reader) ([]byte, error) {
	joined := strings.Join(args, " ")
	switch {
	case command == "git" && strings.Contains(joined, "ls-files -co"):
		r.listings.Add(1)
		return []byte("change.txt\x00"), nil
	case command == "bazel" && args[0] == "run" && strings.Contains(joined, "//:push"):
		r.onPush()
	case command == "bazel" && args[0] == "build" && strings.Contains(joined, "//:api"):
		r.builds.Add(1)
		r.delivered()
		return nil, errors.New("build boundary")
	case command == "kubectl" && strings.Contains(joined, "get pods"):
		return []byte(`{"items":[{"metadata":{"name":"pod","uid":"stable"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"app","restartCount":0}]}}]}`), nil
	case command == "kubectl" && strings.Contains(joined, "dev-cli-synced-files") && !r.synced:
		r.synced = true
		if r.onFirstSync != nil {
			r.onFirstSync()
		}
	case command == "kubectl" && strings.Contains(joined, "install-frozen"):
		if r.installs.Add(1) == 2 {
			r.delivered()
		}
		return nil, nil
	}
	return r.certificateRunner.Run(ctx, command, args, in)
}

// A file saved after the image was built or first synced, and before live sync starts, must still reach the pod.
func TestUpSyncsFilesSavedDuringStartup(t *testing.T) {
	for kind, fields := range map[string]string{
		"backend":  `"buildTarget":"//:api","readinessPath":"/readyz"`,
		"worker":   `"buildTarget":"//:api","readinessPath":"/readyz"`,
		"frontend": `"devCommand":["serve"],"syncPaths":["change.txt"],"dependencyPaths":["change.txt"],"dependencyCommand":["install-frozen"]`,
	} {
		// "undone" saves while the image is built and restores the original after the pod got the edit, "first sync"
		// does the same around a frontend's first sync.
		for _, edit := range []string{"building", "saved", "undone", "first sync", "none"} {
			if kind != "frontend" && edit == "first sync" {
				continue
			}
			if kind == "worker" && edit != "building" {
				continue // the gateway, where the other edits happen, has no route to a worker
			}
			t.Run(kind+" "+edit, func(t *testing.T) {
				base, cfg, _ := lifecycleFixture(t)
				cfg.Hooks = config.Hooks{}
				cfg.IngressHost = "app.dev.lab"
				serveRegistry(t, &cfg)
				b, _ := json.Marshal(cfg)
				metadata := `{"name":"api","kind":"` + kind + `","containerPath":"/app/api","imageName":"api","pushTarget":"//:push",` +
					`PUBLIC"port":8000,"sourceRoots":["change.txt"],` + fields + `}`
				public := `"publicPath":"/",`
				if kind == "worker" {
					public = ""
				}
				metadata = strings.Replace(metadata, "PUBLIC", public, 1)
				for name, body := range map[string]string{"config.json": string(b), "metadata.json": metadata, "change.txt": "original"} {
					if err := os.WriteFile(name, []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
				}
				overlay := naming.Resource("api", naming.RouteKey("alice", "feature/hooks")) + ".ns.svc.cluster.local"
				previous := gateway
				gateway = testWaiter(gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
					switch edit {
					case "saved":
						_ = os.WriteFile("change.txt", []byte("saved during startup"), 0600)
					case "undone", "first sync":
						_ = os.WriteFile("change.txt", []byte("original"), 0600)
					}
					w.Header().Set("X-Dev-Backend", overlay)
				}))
				t.Cleanup(func() { gateway = previous })
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				r := &startupRunner{certificateRunner: &certificateRunner{lifecycleRunner: base}, delivered: cancel}
				r.onPush = func() {
					if edit == "undone" || edit == "building" {
						_ = os.WriteFile("change.txt", []byte("saved during the build"), 0600)
					}
				}
				r.onFirstSync = func() {
					if edit == "first sync" {
						_ = os.WriteFile("change.txt", []byte("saved during the first sync"), 0600)
					}
				}
				var out bytes.Buffer
				if err := run(ctx, []string{"up", "--config", "config.json", "--owner", "alice"}, &out, &out, r); err != nil {
					t.Fatalf("up: %v\n%s", err, out.String())
				}
				if !strings.Contains(out.String(), "live sync active") {
					t.Fatalf("live sync never started: %s", out.String())
				}
				want := map[string][2]int32{"backend": {1, 0}, "worker": {1, 0}, "frontend": {0, 2}}[kind]
				if edit == "none" || edit == "building" && kind == "frontend" { // its first sync brings the edit
					want = map[string][2]int32{"backend": {0, 0}, "frontend": {0, 1}}[kind]
				}
				if got := [2]int32{r.builds.Load(), r.installs.Load()}; got != want {
					t.Fatalf("builds and installs = %v, want %v\n%s", got, want, out.String())
				}
			})
		}
	}
}

func TestUpWithoutWatchIgnoresUnreadableSources(t *testing.T) {
	base, cfg, _ := lifecycleFixture(t)
	cfg.Hooks = config.Hooks{}
	serveRegistry(t, &cfg)
	b, _ := json.Marshal(cfg)
	metadata := `{"name":"api","kind":"backend","containerPath":"/app/api","imageName":"api","pushTarget":"//:push","port":8000,` +
		`"sourceRoots":["change.txt"],"buildTarget":"//:api","readinessPath":"/readyz"}`
	for name, body := range map[string]string{"config.json": string(b), "metadata.json": metadata} {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile("change.txt", nil, 0); err != nil {
		t.Fatal(err)
	}
	r := &startupRunner{certificateRunner: &certificateRunner{lifecycleRunner: base}, onPush: func() {}}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"up", "--config", "config.json", "--owner", "alice", "--no-watch"}, &out, &out, r); err != nil {
		t.Fatalf("up: %v\n%s", err, out.String())
	}
	if n := r.listings.Load(); n > 0 { // root reads the file anyway
		t.Fatalf("up --no-watch listed the sources %d times", n)
	}
}
