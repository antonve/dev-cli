package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/antonve/dev-cli/internal/bazel"
	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/execx"
	"github.com/antonve/dev-cli/internal/kube"
)

func TestFingerprintChanges(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "app.tsx")
	if err := os.WriteFile(p, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := fingerprint([]string{p})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	b, err := fingerprint([]string{p})
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("fingerprint did not change")
	}
}

type unchangedBinaryRunner struct {
	path        string
	buildFail   bool
	kubeCalls   int
	activations int
}

func (r *unchangedBinaryRunner) Run(_ context.Context, name string, args []string, _ io.Reader) ([]byte, error) {
	if name == "kubectl" {
		r.kubeCalls++
		command := strings.Join(args, " ")
		if strings.Contains(command, "get pods") {
			return []byte(`{"items":[{"metadata":{"name":"pod","uid":"stable"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`), nil
		}
		if strings.Contains(command, "cmp -s") {
			return []byte("same\n"), nil
		}
		if strings.Contains(command, "kill -TERM") {
			r.activations++
		}
		return nil, nil
	}
	if args[0] == "build" && r.buildFail {
		return nil, errors.New("compile failed")
	}
	if args[0] == "cquery" {
		return []byte(r.path), nil
	}
	return nil, nil
}

func (*unchangedBinaryRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}

func TestUnchangedBackendBinaryKeepsRunningProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(path, []byte("same binary"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &unchangedBinaryRunner{path: path}
	l := Loop{Bazel: bazel.Bazel{Run: r}, Kube: kube.Client{Run: r}}
	d := config.Deployable{Name: "api", Kind: "backend", BuildTarget: "//:api"}
	if err := l.syncBackend(context.Background(), d); err != nil || r.activations != 0 {
		t.Fatalf("unchanged binary restarted: error=%v activations=%d", err, r.activations)
	}
	before := r.kubeCalls
	r.buildFail = true
	if err := l.syncBackend(context.Background(), d); err == nil || r.kubeCalls != before {
		t.Fatalf("failed build touched process: error=%v kubeCalls=%d", err, r.kubeCalls)
	}
}

type restoreRunner struct {
	unchangedBinaryRunner
	builds, rollbacks int
	health            string
	lookupFailed      bool
}

func (r *restoreRunner) Run(ctx context.Context, name string, args []string, in io.Reader) ([]byte, error) {
	command := strings.Join(args, " ")
	switch {
	case name == "git":
		return []byte("main.go\x00"), nil
	case name == "bazel" && args[0] == "build":
		r.builds++
	case r.rollbacks == 3 && !r.lookupFailed && strings.Contains(command, "get pods"):
		r.lookupFailed = true
		return nil, errors.New("pod lookup failed")
	case strings.Contains(command, "cmp -s"):
		source, err := os.ReadFile(r.path)
		if err != nil || string(source) != "working" {
			return []byte("different"), err
		}
	case strings.Contains(command, "touch /work/rollback"):
		r.rollbacks++
		return nil, nil
	case strings.Contains(command, "wget"):
		// The bad edit never starts. The first rollback also fails readiness.
		if r.rollbacks < 2 || r.activations > r.rollbacks {
			return nil, errors.New("not ready")
		}
	case strings.Contains(command, "dev-cli.io/sync-health="):
		r.health = command
	}
	return r.unchangedBinaryRunner.Run(ctx, name, args, in)
}

func TestWatchWaitsForEditAfterRestoringBinary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		r := &restoreRunner{unchangedBinaryRunner: unchangedBinaryRunner{path: filepath.Join(root, "main.go")}}
		edit := func(source string) {
			t.Helper()
			if err := os.WriteFile(r.path, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
		}
		edit("working")
		loop := Loop{Bazel: bazel.Bazel{Run: r}, Kube: kube.Client{Run: r}, Root: root, HeartbeatErrors: make(chan string)}
		d := config.Deployable{Name: "api", Kind: "backend", SourceRoots: []string{"main.go"}, BuildTarget: "//:api", Port: 8080}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var reports []string
		go func() {
			if err := loop.Watch(ctx, []config.Deployable{d}, func(s string) { reports = append(reports, s) }); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		edit("broken")
		// Allow for readiness timeouts, the retry and more than the maximum backoff.
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(reports) < 2 || !strings.Contains(reports[0], "rollback was not ready") || !strings.Contains(reports[1], "restored last working binary") {
			t.Fatalf("expected retry after failed rollback, then restoration: %v", reports)
		}
		if r.builds != 2 || r.activations != 2 || len(reports) != 2 || !strings.Contains(r.health, "restored last working binary") {
			t.Fatalf("expected restored binary and visible error until edit: builds=%d activations=%d reports=%v health=%s", r.builds, r.activations, reports, r.health)
		}
		edit("working")
		time.Sleep(time.Second)
		synctest.Wait()
		if r.builds != 3 || r.activations != 2 || reports[len(reports)-1] != "api: synced" || !strings.Contains(r.health, "sync-health=healthy") {
			t.Fatalf("revert should clear the error without restarting: builds=%d activations=%d reports=%v health=%s", r.builds, r.activations, reports, r.health)
		}
		edit("broken")
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if !r.lookupFailed || r.builds != 4 || r.rollbacks != 3 {
			t.Fatalf("pod lookup failure should not retry the same edit: builds=%d reports=%v", r.builds, reports)
		}
		if !strings.Contains(r.health, "restored last working binary") {
			t.Fatalf("pod lookup masked the readiness error: %s", r.health)
		}
	})
}

func TestFilesUseGitSafeSetAndRejectSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll("src/.next", 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{"src/app.ts": "app", "src/local.ts": "local", "src/.env": "secret", "src/.next/cache": "generated", ".gitignore": "src/.env\nsrc/.next/\n"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "add", "src/app.ts", ".gitignore").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	got, err := files(execx.OS{}, root, []string{"src"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || filepath.Base(got[0]) != "app.ts" || filepath.Base(got[1]) != "local.ts" {
		t.Fatalf("unsafe file set: %v", got)
	}

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := files(staticRunner{out: []byte("link/secret\x00")}, root, []string{"link"}, nil); err == nil {
		t.Fatal("accepted source-root symlink escape")
	}
}

type staticRunner struct{ out []byte }

func (r staticRunner) Run(context.Context, string, []string, io.Reader) ([]byte, error) {
	return r.out, nil
}
func (staticRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}

type recoveryRunner struct {
	queries, transfers int
	installs           int
	syncErrors         int
	syncHealthy        int
	path               string
	replace, failCopy  bool
	failInstall        bool
}

func (r *recoveryRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
	command := strings.Join(args, " ")
	if strings.Contains(command, "ls-files") {
		return []byte(filepath.Base(r.path) + "\x00"), nil
	}
	if strings.Contains(command, "install-frozen") {
		r.installs++
		if r.failInstall && r.installs == 1 {
			return nil, errors.New("dependency install failed")
		}
	}
	if strings.Contains(command, "dev-cli.io/sync-health=error") {
		r.syncErrors++
	}
	if strings.Contains(command, "dev-cli.io/sync-health=healthy") {
		r.syncHealthy++
	}
	if strings.Contains(command, "get pods") {
		r.queries++
		if r.queries == 2 && !r.replace {
			if err := os.WriteFile(r.path, []byte("edited"), 0600); err != nil {
				return nil, err
			}
		}
		uid := "first"
		if r.replace && r.queries >= 2 {
			uid = "replacement"
		}
		return []byte(fmt.Sprintf(`{"items":[{"metadata":{"name":"pod","uid":%q},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"app","restartCount":0}]}}]}`, uid)), nil
	}
	if strings.Contains(command, "tar -x") {
		r.transfers++
		if r.failCopy && r.transfers == 1 {
			return nil, errors.New("temporary transfer interruption")
		}
	}
	return nil, nil
}
func (*recoveryRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}

func TestWatchRecoversWithoutAnotherEdit(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%v", replace), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "app.ts")
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			r := &recoveryRunner{path: path, replace: replace, failCopy: !replace}
			loop := Loop{Bazel: bazel.Bazel{Run: r}, Kube: kube.Client{Run: r, Context: "dev", Namespace: "ns"}, Config: config.Config{Namespace: "ns", Namespaces: []string{"ns"}}, Root: root, Route: "test"}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			synced := false
			err := loop.Watch(ctx, []config.Deployable{{Name: "web", Kind: "frontend", SourceRoots: []string{"app.ts"}, SyncPaths: []string{"app.ts"}}}, func(message string) {
				if message == "web: synced" {
					synced = true
					cancel()
				}
			})
			if err != nil || !synced {
				t.Fatalf("no recovery: transfers=%d error=%v", r.transfers, err)
			}
			if !replace && r.transfers != 2 {
				t.Fatalf("expected failed and retried transfer: %d", r.transfers)
			}
		})
	}
}

func TestWatchRecoversWhenSourceRevertsToLastSuccessfulHash(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "app.ts")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &recoveryRunner{path: path, failInstall: true}
	loop := Loop{Bazel: bazel.Bazel{Run: r}, Kube: kube.Client{Run: r, Context: "dev", Namespace: "ns"}, Config: config.Config{Namespace: "ns", Namespaces: []string{"ns"}}, Root: root, Route: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var revertErr error
	synced := false
	err := loop.Watch(ctx, []config.Deployable{{
		Name:              "web",
		Kind:              "frontend",
		SourceRoots:       []string{"app.ts"},
		SyncPaths:         []string{"app.ts"},
		DependencyPaths:   []string{"app.ts"},
		DependencyCommand: []string{"install-frozen"},
	}}, func(message string) {
		if strings.Contains(message, "dependency install failed") {
			revertErr = os.WriteFile(path, []byte("original"), 0600)
		}
		if message == "web: synced" {
			synced = true
			cancel()
		}
	})
	if err != nil || revertErr != nil {
		t.Fatalf("watch=%v revert=%v", err, revertErr)
	}
	if !synced || r.transfers != 2 || r.installs != 2 || r.syncErrors != 1 || r.syncHealthy != 1 {
		t.Fatalf("stale failure after revert: synced=%v transfers=%d installs=%d errorRecords=%d healthyRecords=%d", synced, r.transfers, r.installs, r.syncErrors, r.syncHealthy)
	}
}

func TestDependencyCommandOnlyRunsWhenRequested(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "app.ts")
	if err := os.WriteFile(path, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &recoveryRunner{path: path}
	l := Loop{Bazel: bazel.Bazel{Run: r}, Kube: kube.Client{Run: r}, Root: root, Route: "route", KnownFiles: map[string]map[string]bool{}}
	d := config.Deployable{Name: "web", Kind: "frontend", SyncPaths: []string{"app.ts"}, DependencyCommand: []string{"install-frozen"}}
	for _, changed := range []bool{true, false, false, true} {
		if err := l.syncFrontend(context.Background(), d, changed); err != nil {
			t.Fatal(err)
		}
	}
	if r.installs != 2 || r.transfers != 4 {
		t.Fatalf("installs=%d transfers=%d", r.installs, r.transfers)
	}
	if !l.KnownFiles["web"]["app.ts"] {
		t.Fatal("missing recovery manifest")
	}
}

func TestRetryBackoffIsBounded(t *testing.T) {
	for attempts, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 5: 16 * time.Second, 100: 16 * time.Second} {
		if got := retryDelay(attempts); got != want {
			t.Fatalf("retry %d: %v != %v", attempts, got, want)
		}
	}
}

// Slow cluster housekeeping must neither stall source edits nor outlive Watch.
// Kubernetes calls are simulated here; the release gate also measures real HMR.
type heartbeatRunner struct {
	path    string
	stopped chan struct{}
}

func (r *heartbeatRunner) Run(ctx context.Context, _ string, args []string, _ io.Reader) ([]byte, error) {
	command := strings.Join(args, " ")
	switch {
	case strings.Contains(command, "dev-cli.io/last-seen-at="):
		if err := os.WriteFile(r.path, []byte("edited during heartbeat"), 0600); err != nil {
			return nil, err
		}
		<-ctx.Done()
		close(r.stopped)
		return nil, ctx.Err()
	case strings.Contains(command, "ls-files"):
		return []byte(filepath.Base(r.path) + "\x00"), nil
	case strings.Contains(command, "get pods"):
		return []byte(`{"items":[{"metadata":{"name":"pod","uid":"stable"},"status":{"phase":"Running","containerStatuses":[{"name":"app","restartCount":0}]}}]}`), nil
	}
	return nil, nil
}

func (*heartbeatRunner) Stream(context.Context, string, []string, io.Reader, io.Writer, io.Writer) error {
	return nil
}

func TestWatchSyncsDuringSlowHeartbeatAndJoinsOnShutdown(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "app.ts")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &heartbeatRunner{path: path, stopped: make(chan struct{})}
	loop := Loop{Bazel: bazel.Bazel{Run: r}, Kube: kube.Client{Run: r, Context: "dev", Namespace: "ns"}, Config: config.Config{Namespace: "ns"}, Root: root, Route: "test", TTL: 3 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	synced := false
	err := loop.Watch(ctx, []config.Deployable{{Name: "web", Kind: "frontend", SourceRoots: []string{"app.ts"}, SyncPaths: []string{"app.ts"}}}, func(message string) {
		if message == "web: synced" {
			synced = ctx.Err() == nil
			cancel()
		}
	})
	if err != nil || !synced {
		t.Fatalf("source edit stalled behind heartbeat: synced=%v error=%v", synced, err)
	}
	select {
	case <-r.stopped:
	default:
		t.Fatal("Watch returned before heartbeat stopped")
	}
}
