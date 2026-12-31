package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/antonve/dev-cli/internal/bazel"
	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/deeplink"
	"github.com/antonve/dev-cli/internal/execx"
	"github.com/antonve/dev-cli/internal/gitx"
	"github.com/antonve/dev-cli/internal/kube"
	"github.com/antonve/dev-cli/internal/localstate"
	"github.com/antonve/dev-cli/internal/naming"
	"github.com/antonve/dev-cli/internal/syncer"
)

const version = kube.CLIVersion

type common struct{ config, owner, base string }
type stringsFlag []string

func (v *stringsFlag) String() string { return strings.Join(*v, ",") }
func (v *stringsFlag) Set(value string) error {
	if value == "" {
		return errors.New("value must not be empty")
	}
	*v = append(*v, value)
	return nil
}

func flags(name string) (*flag.FlagSet, *common) {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	c := &common{}
	f.StringVar(&c.config, "config", "", "repository config (discover .dev/config.yaml or .dev/config.json)")
	f.StringVar(&c.owner, "owner", "", "owner identity")
	f.StringVar(&c.base, "base", "origin/main", "comparison base")
	return f, c
}
func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: dev <doctor|up|provision|task|url|status|logs|down|cleanup|version> [options]")
	fmt.Fprintln(w, "       dev down --headless --namespace <routing-namespace> --route <route> [--context <kube-context>]")
	fmt.Fprintln(w, "       dev cleanup --headless --namespace <routing-namespace> [--context <kube-context>]")
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return run(ctx, args, stdout, stderr, execx.OS{})
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, r execx.Runner) error {
	if len(args) == 0 {
		usage(stderr)
		return errors.New("command required")
	}
	if args[0] == "version" {
		fmt.Fprintln(stdout, version)
		return nil
	}
	f, c := flags(args[0])
	noWatch := false
	urlHost := ""
	var selectedServices, selectedDependencies, selectedTasks stringsFlag
	var h headlessFlags
	if args[0] == "down" || args[0] == "cleanup" {
		h.register(f, args[0] == "down")
	}
	if args[0] == "url" {
		f.StringVar(&urlHost, "host", "", "configured public host")
	}
	if args[0] == "up" {
		f.BoolVar(&noWatch, "no-watch", false, "create and initially sync overlays, then exit")
		f.Var(&selectedServices, "service", "explicitly include an unchanged service (repeatable)")
		f.Var(&selectedDependencies, "dependency", "provision a declared dependency (repeatable)")
		f.Var(&selectedTasks, "task", "run a declared task before startup (repeatable)")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if h.set() {
		return h.run(ctx, args[0], c, r, stdout)
	}
	g := gitx.Git{Run: r}
	root, err := g.Root(ctx)
	if err != nil {
		return err
	}
	if err := os.Chdir(root); err != nil {
		return err
	}
	service := ""
	if args[0] == "logs" && f.NArg() > 0 {
		service = f.Arg(0)
	}
	cfg, err := config.Load(c.config)
	if err != nil {
		return err
	}
	if c.owner == "" {
		c.owner = g.Owner(ctx)
	}
	branch, err := g.Branch(ctx)
	if err != nil {
		return err
	}
	route := naming.RouteKey(c.owner, branch)
	if args[0] == "url" {
		if f.NArg() > 1 {
			return errors.New("usage: dev url [--owner owner] [--host public-host] [/path?query#fragment]")
		}
		if urlHost == "" {
			urlHost = cfg.IngressHost
		}
		if !cfg.AllowsHost(urlHost) {
			return fmt.Errorf("host %q is not in publicHosts", urlHost)
		}
		link, err := deeplink.HostURL(urlHost, route, f.Arg(0))
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, link)
		return nil
	}
	k := kube.Client{Run: r, Context: cfg.KubeContext, Namespace: cfg.Namespace, ManifestRoot: cfg.ManifestRoot}
	bz := bazel.New(r, cfg.BazelArgs)
	local := localstate.New(root, route)
	switch args[0] {
	case "doctor":
		return doctor(ctx, r, cfg, c.base, stdout)
	case "cleanup":
		n, err := cleanup(ctx, k, cfg, time.Now(), true, stderr)
		fmt.Fprintf(stdout, "removed %d expired route(s)\n", n)
		return err
	case "down":
		stopped, err := local.Stop()
		if err != nil {
			return fmt.Errorf("stop local loop: %w", err)
		}
		found, err := teardownRoute(ctx, k, &cfg, c.owner, route, stdout)
		if err != nil {
			return err
		}
		message := "no environment for this owner and branch"
		if found {
			message = "removed route " + route
		}
		fmt.Fprintf(stdout, "%s local-loop-stopped=%t\n", message, stopped)
		return nil
	case "logs":
		return logs(ctx, k, cfg, route, service, stdout, stderr)
	case "status":
		_, _ = cleanup(ctx, k, cfg, time.Now(), false, stderr)
		return status(ctx, k, cfg, c.owner, branch, route, local.Running(), stdout)
	case "provision":
		if err := preflight(ctx, g, k, cfg, c.base); err != nil {
			return err
		}
		cfg, _, k, err = resolveProfileContext(ctx, g, k, cfg, route, c.base)
		if err != nil {
			return err
		}
		if f.NArg() == 0 {
			return fmt.Errorf("usage: dev provision [flags] dependency...")
		}
		for _, name := range f.Args() {
			d, ok := cfg.Dependency(name)
			if !ok {
				return fmt.Errorf("unknown dependency %q", name)
			}
			if err := k.Provision(ctx, d, c.owner, route); err != nil {
				return err
			}
			fmt.Fprintln(stdout, "ready dependency", name)
		}
		return nil
	case "task":
		if err := preflight(ctx, g, k, cfg, c.base); err != nil {
			return err
		}
		cfg, _, k, err = resolveProfileContext(ctx, g, k, cfg, route, c.base)
		if err != nil {
			return err
		}
		if f.NArg() != 1 {
			return fmt.Errorf("usage: dev task [flags] name")
		}
		rev, err := g.Revision(ctx)
		if err != nil {
			return err
		}
		return runTask(ctx, k, taskPublisher{bz: bz}, cfg, f.Arg(0), rev, c.owner, route, stdout)
	case "up":
		if err := preflight(ctx, g, k, cfg, c.base); err != nil {
			return err
		}
		production := cfg.Mode == config.ModeProduction
		openURL, baseURL := "", ""
		if cfg.IngressHost != "" {
			openURL, err = deeplink.HostURL(cfg.IngressHost, route, "/")
			if err != nil {
				return err
			}
			baseURL = "https://" + cfg.IngressHost + "/"
		}
		upCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		release, err := local.Start(stop)
		if err != nil {
			return err
		}
		defer release()
		ctx = upCtx
		if _, err := cleanup(ctx, k, cfg, time.Now(), true, stderr, route); err != nil {
			return err
		}
		merge, err := g.MergeBase(ctx, c.base)
		if err != nil {
			return err
		}
		changed, err := g.Changed(ctx, merge)
		if err != nil {
			return err
		}
		cfg, profile := cfg.ForPaths(changed)
		marker, err := k.ReadLifecycle(ctx, route)
		if err != nil {
			return err
		}
		if marker != nil && marker.Profile != profile {
			return fmt.Errorf("route %s runs profile %s; run dev down first", route, marker.Profile)
		}
		resolvedVariables := cfg.ResolveVariables(route, cfg.Namespace)
		if marker != nil && !maps.Equal(marker.Variables, resolvedVariables) {
			return fmt.Errorf("route %s has different recorded variables; run dev down first", route)
		}
		k.Variables = resolvedVariables
		ds, err := bz.Metadata(ctx, cfg.MetadataQuery, changed)
		if err != nil {
			return err
		}
		allDeployables, err := bz.AllMetadata(ctx, cfg.MetadataQuery)
		if err != nil {
			return err
		}
		if allDeployables, err = cfg.ApplyOverrides(allDeployables); err != nil {
			return err
		}
		if err := validateDeployables(cfg, allDeployables); err != nil {
			return err
		}
		for _, name := range selectedServices {
			if _, ok := findDeployable(allDeployables, name); !ok {
				return fmt.Errorf("unknown service %q", name)
			}
		}
		ds = selectDeployables(allDeployables, ds, selectedServices)
		if len(ds) == 0 {
			fmt.Fprintln(stdout, "no affected deployables")
			return nil
		}
		rev, err := g.Revision(ctx)
		if err != nil {
			return err
		}
		ttl, err := time.ParseDuration(cfg.TTL)
		if err != nil {
			return fmt.Errorf("ttl: %w", err)
		}
		expiry := time.Now().Add(ttl)
		deployableNames := make([]string, 0, len(ds))
		for _, d := range ds {
			deployableNames = append(deployableNames, d.Name)
		}
		lifecycle := kube.Lifecycle{Owner: c.owner, Checkout: root, Profile: profile, Variables: k.Variables, Hooks: cfg.Hooks, Deployables: deployableNames}
		var previous kube.Lifecycle
		if marker != nil {
			previous = *marker
		}
		lifecycle.Teardown = previous.Teardown
		if production && (previous.Teardown != nil || previous.Hooks.Empty()) {
			// This deploy's hooks replace the previous deploy's, or none, together with their record: until then
			// they haven't run, and teardown could not get their images.
			lifecycle.Hooks, lifecycle.Deployables = previous.Hooks, previous.Deployables
		}
		if err := k.WriteLifecycle(ctx, lifecycle, branch, rev, c.base, merge, route, expiry); err != nil {
			return err
		}
		loop := syncer.Loop{Bazel: bz, Kube: k, Config: cfg, Root: root, Route: route, TTL: ttl, KnownFiles: map[string]map[string]bool{}, Snapshots: map[string]syncer.Snapshot{}}
		if !production {
			// Production expiry is fixed at startup; rerunning up renews it.
			stopHeartbeat, heartbeatErrors := loop.StartHeartbeat(ctx, ds)
			defer stopHeartbeat()
			loop.HeartbeatErrors = heartbeatErrors
		}
		// Teardown images are published while the marker already guards the
		// route, then recorded so the route can be torn down headlessly.
		images := taskPublisher{bz: bz}
		if !production {
			images.digests = make(map[taskImage]string)
		}
		teardown, err := recordTeardown(ctx, k, images, cfg, rev, route, stdout)
		if err != nil {
			return err
		}
		if err := saveTeardown(ctx, k, route, cfg.Hooks, deployableNames, teardown); err != nil {
			return err
		}
		// Start issuance only once headless cleanup can remove the branch.
		// Existing branches keep their current certificate until rollout.
		routable := hasRoutableDeployable(allDeployables)
		if !production && marker == nil && routable && cfg.HostTLS == config.HostTLSListenerSet {
			if err := k.StartBranchCertificate(ctx, cfg, c.owner, branch, rev, c.base, merge, route, expiry); err != nil {
				return err
			}
		}
		for _, name := range selectedDependencies {
			d, ok := cfg.Dependency(name)
			if !ok {
				return fmt.Errorf("unknown dependency %q", name)
			}
			if err := k.Provision(ctx, d, c.owner, route); err != nil {
				return err
			}
			fmt.Fprintln(stdout, "ready dependency", name)
		}
		if err := runHooks(ctx, k, images, cfg, cfg.Hooks.BeforeUp, rev, c.owner, route, stdout); err != nil {
			return err
		}
		for _, name := range selectedTasks {
			if err := runTask(ctx, k, images, cfg, name, rev, c.owner, route, stdout); err != nil {
				return err
			}
		}
		fmt.Fprintf(stdout, "branch=%s owner=%s route=%s profile=%s base=%s affected=%s\n", branch, c.owner, route, profile, merge, names(ds))
		affected := make(map[string]bool, len(ds))
		resolvedImages := make(map[string]string, len(ds))
		for _, d := range ds {
			affected[d.Name] = true
			snapshot := !production && !noWatch && d.Kind != "frontend"
			var before syncer.Snapshot
			if snapshot {
				if before, err = loop.Snapshot(d); err != nil {
					return err
				}
			}
			imageName, pushTarget := d.Image(cfg.Mode)
			resolved, err := publish(ctx, bz, cfg, imageName, pushTarget, route+"-"+shortRevision(rev), stdout)
			if err != nil {
				return err
			}
			if snapshot {
				after, err := loop.Snapshot(d)
				if err != nil {
					return err
				}
				loop.Snapshots[d.Name] = after.Unsettled(before)
			}
			resolvedImages[d.Name] = resolved
			fmt.Fprintf(stdout, "resolved %s to %s\n", d.Name, resolved)
		}
		for _, d := range ds {
			if err := runHooks(ctx, k, images, cfg, cfg.Hooks.Deployables[d.Name].BeforeStart, rev, c.owner, route, stdout); err != nil {
				return err
			}
			if err := k.ApplyOverlay(ctx, cfg, d, resolvedImages[d.Name], c.owner, branch, rev, c.base, merge, route, expiry); err != nil {
				return err
			}
		}
		if err := k.ApplyRoutes(ctx, cfg, allDeployables, affected, c.owner, branch, rev, c.base, merge, route, expiry); err != nil {
			return err
		}
		if routable {
			if cfg.HostTLS != config.HostTLSListenerSet {
				if err := k.WaitRoutes(ctx, route); err != nil {
					return err
				}
			}
			if len(cfg.PublicHosts) > 0 && cfg.HostTLS != config.HostTLSGateway {
				name := kube.BranchCertificateName(cfg.HostTLS, route)
				if err := k.WaitCertificate(ctx, name); err != nil {
					return fmt.Errorf("branch certificate not ready; inspect kubectl --context %s -n %s describe certificate %s: %w", cfg.KubeContext, cfg.Namespace, name, err)
				}
			}
			if cfg.HostTLS == config.HostTLSListenerSet {
				if err := k.WaitBranchEdge(ctx, route); err != nil {
					return fmt.Errorf("branch edge listener not ready: %w", err)
				}
				if err := k.WaitRoutes(ctx, route); err != nil {
					return err
				}
			}
		}
		for _, d := range ds {
			if !production {
				snapshot := d.Kind == "frontend" && !noWatch
				var before syncer.Snapshot
				if snapshot {
					if before, err = loop.Snapshot(d); err != nil {
						return err
					}
				}
				if err := loop.Initial(ctx, d); err != nil {
					_ = k.In(d.WorkloadNamespace(cfg)).RecordSync(ctx, route, d.Name, err)
					return err
				}
				if snapshot {
					after, err := loop.Snapshot(d)
					if err != nil {
						return err
					}
					loop.Snapshots[d.Name] = after.Unsettled(before)
				}
				if d.Kind == "frontend" {
					if err := k.In(d.WorkloadNamespace(cfg)).WaitOverlay(ctx, d, route); err != nil {
						return err
					}
				}
			}
			if err := k.In(d.WorkloadNamespace(cfg)).RecordSync(ctx, route, d.Name, nil); err != nil {
				return err
			}
		}
		if err := gateway.wait(ctx, gatewayProbes(cfg, ds, route), func(s string) { fmt.Fprintln(stdout, s) }); err != nil {
			return err
		}
		// Production hosts only parent the branch hosts; they serve no base site.
		if cfg.IngressHost != "" {
			fmt.Fprintf(stdout, "Open environment: %s\n", openURL)
			if !production {
				fmt.Fprintf(stdout, "Open base: %s\n", baseURL)
			}
		}
		for _, host := range cfg.PublicHosts {
			if host == cfg.IngressHost {
				continue
			}
			link, _ := deeplink.HostURL(host, route, "/")
			fmt.Fprintf(stdout, "Open environment (%s): %s\n", host, link)
			if !production {
				fmt.Fprintf(stdout, "Open base (%s): https://%s/\n", host, host)
			}
		}
		if production {
			fmt.Fprintf(stdout, "route=%s commit=%s expires=%s\n", route, rev, expiry.UTC().Format(time.RFC3339))
			return nil
		}
		if noWatch {
			fmt.Fprintln(stdout, "overlays ready; watch disabled")
			return nil
		}
		fmt.Fprintln(stdout, "live sync active; press Ctrl-C to stop local loops")
		return loop.Watch(ctx, ds, func(s string) { fmt.Fprintln(stderr, time.Now().Format(time.RFC3339), s) })
	default:
		usage(stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func findDeployable(ds []config.Deployable, name string) (config.Deployable, bool) {
	for _, d := range ds {
		if d.Name == name {
			return d, true
		}
	}
	return config.Deployable{}, false
}

func selectDeployables(all, affected []config.Deployable, explicit []string) []config.Deployable {
	selected, groups := map[string]bool{}, map[string]bool{}
	for _, d := range affected {
		selected[d.Name] = true
	}
	for _, name := range explicit {
		selected[name] = true
	}
	for _, d := range all {
		if selected[d.Name] && d.SelectionGroup != "" {
			groups[d.SelectionGroup] = true
		}
	}
	var result []config.Deployable
	for _, d := range all {
		if selected[d.Name] || d.SelectionGroup != "" && groups[d.SelectionGroup] {
			result = append(result, d)
		}
	}
	return result
}

func hasRoutableDeployable(ds []config.Deployable) bool {
	for _, d := range ds {
		if d.Kind != "worker" && (d.PublicPath != "" || d.InternalHost != "") {
			return true
		}
	}
	return false
}

func validateDeployables(cfg config.Config, ds []config.Deployable) error {
	seen := map[string]bool{}
	for _, d := range ds {
		if d.Name == "" || seen[d.Name] {
			return fmt.Errorf("deployable names must be non-empty and unique: %q", d.Name)
		}
		seen[d.Name] = true
		if !cfg.AllowsNamespace(d.WorkloadNamespace(cfg)) {
			return fmt.Errorf("deployable %s namespace %q is not allowed", d.Name, d.WorkloadNamespace(cfg))
		}
		if d.Kind == "worker" {
			if d.ContainerPath == "" || (d.Port > 0) != (d.ReadinessPath != "") || d.Port < 0 || d.ServicePort != 0 || d.PublicPath != "" || d.InternalHost != "" || d.PublicHost != "" || d.BaseService != (config.ObjectRef{}) || d.PublicProxy != (config.ObjectRef{}) {
				return fmt.Errorf("deployable %s worker requires containerPath, an optional private port/readinessPath pair, and no Service or routes", d.Name)
			}
		} else {
			base := d.Base(cfg)
			if !cfg.AllowsNamespace(base.Namespace) {
				return fmt.Errorf("deployable %s base namespace %q is not allowed", d.Name, base.Namespace)
			}
			if d.Port < 1 || d.OverlayPort() < 1 || base.Port < 1 {
				return fmt.Errorf("deployable %s ports must be positive", d.Name)
			}
		}
		if d.PublicPath != "" && !cfg.AllowsHost(d.Host(cfg)) {
			return fmt.Errorf("deployable %s publicHost %q is not allowed", d.Name, d.Host(cfg))
		}
		proxy := d.Proxy(cfg)
		if proxy.Name != "" {
			if d.PublicPath == "" || d.InternalHost == "" || proxy.Port < 1 || !cfg.AllowsNamespace(proxy.Namespace) {
				return fmt.Errorf("deployable %s publicProxy requires publicPath, internalHost, positive port, and allowed namespace", d.Name)
			}
		}
		if cfg.Mode == config.ModeProduction {
			if d.Release.ImageName == "" || d.Release.PushTarget == "" {
				return fmt.Errorf("production deployable %s requires release imageName and pushTarget metadata", d.Name)
			}
			// Fail closed: a metadata template is a development template.
			if cfg.Deployables[d.Name].WorkloadTemplate == "" {
				return fmt.Errorf("production deployable %s requires a deployables workloadTemplate override", d.Name)
			}
		}
		if d.WorkloadTemplate != "" && !filepath.IsLocal(d.WorkloadTemplate) {
			return fmt.Errorf("deployable %s workloadTemplate must be relative to the manifest root", d.Name)
		}
		if d.SyncRoot != "" && !filepath.IsAbs(d.SyncRoot) {
			return fmt.Errorf("deployable %s syncRoot must be an absolute container path", d.Name)
		}
		if d.SyncStripPrefix != "" && !filepath.IsLocal(d.SyncStripPrefix) {
			return fmt.Errorf("deployable %s has unsafe syncStripPrefix", d.Name)
		}
	}
	hooks := []config.Hooks{cfg.Hooks}
	for _, profile := range cfg.Profiles {
		hooks = append(hooks, profile.Hooks)
	}
	for _, h := range hooks {
		for name := range h.Deployables {
			if !seen[name] {
				return fmt.Errorf("hook names unknown deployable %q", name)
			}
		}
	}
	return nil
}

func resolveProfileContext(ctx context.Context, g gitx.Git, k kube.Client, cfg config.Config, route, base string) (config.Config, string, kube.Client, error) {
	marker, err := k.ReadLifecycle(ctx, route)
	if err != nil {
		return cfg, "", k, err
	}
	if marker != nil {
		effective, err := cfg.ForProfile(marker.Profile)
		k.Variables = marker.Variables
		return effective, marker.Profile, k, err
	}
	merge, err := g.MergeBase(ctx, base)
	if err != nil {
		return cfg, "", k, err
	}
	changed, err := g.Changed(ctx, merge)
	if err != nil {
		return cfg, "", k, err
	}
	effective, profile := cfg.ForPaths(changed)
	k.Variables = effective.ResolveVariables(route, cfg.Namespace)
	return effective, profile, k, nil
}

func runHooks(ctx context.Context, k kube.Client, images taskPublisher, cfg config.Config, tasks []string, revision, owner, route string, w io.Writer) error {
	for _, name := range tasks {
		if err := runTask(ctx, k, images, cfg, name, revision, owner, route, w); err != nil {
			return err
		}
	}
	return nil
}

// saveTeardown adds the teardown record to the marker's data only. The
// heartbeat renews the expiry annotation meanwhile, and only up writes the
// data, so patching the data can't lose a renewal.
func saveTeardown(ctx context.Context, k kube.Client, route string, hooks config.Hooks, deployables []string, teardown *kube.Teardown) error {
	current, err := k.ReadLifecycle(ctx, route)
	if err != nil {
		return err
	}
	if current == nil {
		return fmt.Errorf("lifecycle marker for route %s disappeared during startup", route)
	}
	current.Hooks, current.Teardown = hooks, teardown
	// A deployable from an earlier deploy may still run, so its afterStop stays.
	for _, name := range deployables {
		if !slices.Contains(current.Deployables, name) {
			current.Deployables = append(current.Deployables, name)
		}
	}
	return k.SaveTeardown(ctx, route, *current)
}

// recordedHooks reports whether teardown runs the hooks as recorded in the marker. In production the marker can name a
// commit whose images were never published, and the checkout can be another commit.
func recordedHooks(cfg config.Config, route string, marker *kube.Lifecycle) bool {
	return marker != nil && cfg.Mode == config.ModeProduction && headlessReady(route, marker) == nil
}

func teardown(ctx context.Context, k kube.Client, cfg config.Config, owner, route string, w io.Writer) error {
	_, err := teardownRoute(ctx, k, &cfg, owner, route, w)
	return err
}

// teardownRoute tears a route down using the checkout's config, or, with a nil
// cfg, headlessly: from the data recorded in its marker, under the marker's
// owner. It reports whether the route existed.
func teardownRoute(ctx context.Context, k kube.Client, cfg *config.Config, owner, route string, w io.Writer) (bool, error) {
	marker, err := k.ReadLifecycle(ctx, route)
	if err != nil {
		return false, err
	}
	if cfg == nil {
		if marker == nil {
			return false, fmt.Errorf("route %s has no lifecycle marker in namespace %s", route, k.Namespace)
		}
		if err := headlessReady(route, marker); err != nil {
			return false, err
		}
		owner = marker.Owner
	}
	if marker != nil {
		k.Variables = marker.Variables
		if owner != marker.Owner {
			return false, fmt.Errorf("route %s belongs to %s", route, marker.Owner)
		}
	}
	checkout := cfg
	if cfg != nil && recordedHooks(*cfg, route, marker) {
		checkout = nil
	}
	if marker != nil && checkout != nil {
		for _, name := range marker.Hooks.TaskNames() {
			if _, ok := cfg.Task(name); !ok {
				return false, fmt.Errorf("route %s recorded task %q is missing from config", route, name)
			}
		}
	}
	var found bool
	var namespaces []string
	var runTasks func(tasks []string) error
	var removeDependencies func() error
	if cfg != nil {
		namespaces = cfg.Namespaces
		recorded := checkout == nil
		if recorded {
			for _, namespace := range marker.Teardown.Namespaces {
				if !slices.Contains(namespaces, namespace) {
					namespaces = append(slices.Clone(namespaces), namespace)
				}
			}
		}
		bz := bazel.New(k.Run, cfg.BazelArgs)
		runTasks = func(tasks []string) error {
			if recorded {
				return runRecordedHooks(ctx, k, *marker.Teardown, tasks, marker.Revision, owner, route, w)
			}
			return runHooks(ctx, k, taskPublisher{bz: bz}, *cfg, tasks, marker.Revision, owner, route, w)
		}
		removeDependencies = func() error {
			for _, dependency := range cfg.Dependencies {
				removed, err := k.RemoveDependency(ctx, dependency, owner, route)
				if err != nil {
					return err
				}
				found = found || removed
			}
			if recorded {
				for _, dependency := range marker.Teardown.Dependencies {
					if _, err := k.RemoveRecorded(ctx, dependency, owner, route); err != nil {
						return err
					}
				}
			}
			return nil
		}
	} else {
		recorded := *marker.Teardown
		namespaces = recorded.Namespaces
		runTasks = func(tasks []string) error {
			return runRecordedHooks(ctx, k, recorded, tasks, marker.Revision, owner, route, w)
		}
		removeDependencies = func() error {
			for _, dependency := range recorded.Dependencies {
				if _, err := k.RemoveRecorded(ctx, dependency, owner, route); err != nil {
					return err
				}
			}
			return nil
		}
	}
	stopped := map[string]bool{}
	if marker == nil || !marker.OverlaysStopped {
		if marker != nil {
			for _, name := range marker.Deployables {
				stopped[name] = true
			}
		}
		for _, namespace := range namespaces {
			list, err := k.In(namespace).List(ctx, kube.ManagedLabel+"=dev-cli,"+kube.OwnerLabel+"="+naming.Slug(owner, 40)+","+kube.RouteLabel+"="+route)
			if err != nil {
				return false, err
			}
			found = found || len(list.Items) > 0
			for _, item := range list.Items {
				if name := item.Metadata.Labels[kube.ServiceLabel]; name != "" {
					stopped[name] = true
				}
			}
		}
		services := make([]string, 0, len(stopped))
		for name := range stopped {
			services = append(services, name)
		}
		sort.Strings(services)
		if marker != nil {
			marker.Deployables = services
			if err := k.SaveLifecycle(ctx, route, *marker); err != nil {
				return false, err
			}
		}
		for _, namespace := range namespaces {
			removed, err := k.In(namespace).Down(ctx, owner, route)
			if err != nil {
				return false, err
			}
			found = found || removed
		}
		for _, name := range services {
			for _, namespace := range namespaces {
				if err := k.In(namespace).WaitStopped(ctx, route, name); err != nil {
					return false, err
				}
			}
		}
		if marker != nil {
			marker.Deployables = services
			marker.OverlaysStopped = true
			if err := k.SaveLifecycle(ctx, route, *marker); err != nil {
				return false, err
			}
		}
	}
	if marker != nil {
		var hooks []string
		for _, name := range marker.Deployables {
			hooks = append(hooks, marker.Hooks.Deployables[name].AfterStop...)
		}
		hooks = append(hooks, marker.Hooks.AfterDown...)
		k.TeardownLocks, err = k.TeardownTaskLocks(route, hooks, checkout, marker.Teardown)
		if err != nil {
			return false, err
		}
		if err := runTasks(hooks); err != nil {
			return false, err
		}
		for target, namespace := range k.TeardownLocks {
			if namespace == "" || !slices.Contains(namespaces, namespace) {
				continue
			}
			if err := k.In(namespace).DeleteTaskLock(ctx, target); err != nil {
				fmt.Fprintf(w, "warning: route %s: could not remove task Lease in %s: %v\n", route, namespace, err)
			}
		}
	}
	if err := removeDependencies(); err != nil {
		return false, err
	}
	for _, namespace := range namespaces {
		if err := k.In(namespace).DeleteTasks(ctx, owner, route); err != nil {
			return false, err
		}
	}
	if marker != nil {
		return true, k.DeleteLifecycle(ctx, owner, route)
	}
	return found, nil
}

// cleanup tears down every expired route, also after one of them fails, and returns the failures together. With a
// protectedRoute, the caller's own route, a failure on any other route is only a warning.
func cleanup(ctx context.Context, k kube.Client, cfg config.Config, now time.Time, hooks bool, w io.Writer, protectedRoute ...string) (int, error) {
	expiries, err := routeExpiries(ctx, k, cfg, now)
	if err != nil {
		return 0, err
	}
	routes := make([]string, 0, len(expiries))
	for route, expiry := range expiries {
		if now.After(expiry) {
			routes = append(routes, route)
		}
	}
	sort.Strings(routes)
	removed := 0
	var failures []error
	for _, route := range routes {
		done, err := cleanupRoute(ctx, k, cfg, route, now, hooks, w, len(protectedRoute) > 0 && protectedRoute[0] == route)
		if done {
			removed++
		}
		if err == nil {
			continue
		}
		err = fmt.Errorf("clean up expired route %s: %w", route, err)
		if ctx.Err() == nil && len(protectedRoute) > 0 && protectedRoute[0] != route {
			fmt.Fprintf(w, "warning: %v\n", err)
			continue
		}
		failures = append(failures, err)
		if ctx.Err() != nil {
			break
		}
	}
	return removed, errors.Join(failures...)
}

// routeExpiries returns the latest expiry seen for each route.
func routeExpiries(ctx context.Context, k kube.Client, cfg config.Config, now time.Time) (map[string]time.Time, error) {
	expiries := map[string]time.Time{}
	for _, namespace := range cfg.Namespaces {
		routes, err := k.In(namespace).Cleanup(ctx, now)
		if err != nil {
			return nil, err
		}
		for route, expiry := range routes {
			if expiry.After(expiries[route]) {
				expiries[route] = expiry
			}
		}
	}
	return expiries, nil
}

// cleanupRoute reports whether it removed the expired route. It reads the expiry again, because tearing down the
// routes before this one can take minutes, in which its owner may have renewed it.
func cleanupRoute(ctx context.Context, k kube.Client, cfg config.Config, route string, now time.Time, hooks bool, w io.Writer, own bool) (bool, error) {
	expiries, err := routeExpiries(ctx, k, cfg, now)
	if err != nil {
		return false, err
	}
	// A route that is gone by now was removed by someone else.
	if expiry, ok := expiries[route]; !ok || !now.After(expiry) {
		return false, nil
	}
	marker, err := k.ReadLifecycle(ctx, route)
	if err != nil {
		return false, err
	}
	if marker == nil {
		for _, namespace := range cfg.Namespaces {
			sel := kube.ManagedLabel + "=dev-cli," + kube.RouteLabel + "=" + route
			if _, err := k.In(namespace).RunKubectl(ctx, []string{"delete", "deployment,service,configmap,httproute,backends.gateway.envoyproxy.io,backendtrafficpolicies.gateway.envoyproxy.io", "-l", sel, "--ignore-not-found=true", "--cascade=foreground", "--wait=true", "--timeout=120s"}, nil); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	if !hooks {
		return false, nil
	}
	for _, name := range marker.Hooks.TaskNames() {
		if _, ok := cfg.Task(name); !ok && !recordedHooks(cfg, route, marker) {
			fmt.Fprintf(w, "warning: route %s teardown skipped: recorded task %q is missing from config\n", route, name)
			return false, nil
		}
	}
	if marker.Checkout != "" {
		root, err := os.Getwd()
		if err != nil {
			return false, err
		}
		if !own || marker.Checkout != root {
			if _, err := localstate.New(marker.Checkout, route).Stop(); err != nil {
				return false, fmt.Errorf("stop local loop: %w", err)
			}
		}
	}
	if err := teardown(ctx, k, cfg, marker.Owner, route, w); err != nil {
		return false, err
	}
	return true, nil
}

type lockedWriter struct {
	mu sync.Mutex
	io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Writer.Write(p)
}

func logs(ctx context.Context, k kube.Client, cfg config.Config, route, service string, stdout, stderr io.Writer) error {
	type ref struct{ namespace, service, container string }
	var refs []ref
	for _, namespace := range cfg.Namespaces {
		list, err := k.In(namespace).List(ctx, kube.ManagedLabel+"=dev-cli,"+kube.RouteLabel+"="+route)
		if err != nil {
			return err
		}
		for _, item := range list.Items {
			name := item.Metadata.Labels[kube.ServiceLabel]
			if service != "" && name != service {
				continue
			}
			container := item.Metadata.Annotations["dev-cli.io/dev-container"]
			if container == "" {
				container = "app"
			}
			refs = append(refs, ref{namespace, name, container})
		}
	}
	if len(refs) == 0 {
		return fmt.Errorf("no owned overlay logs found for service %q", service)
	}
	logCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	out, errOut := &lockedWriter{Writer: stdout}, &lockedWriter{Writer: stderr}
	results := make(chan error, len(refs))
	for _, item := range refs {
		go func(item ref) {
			results <- k.In(item.namespace).Logs(logCtx, route, item.service, item.container, out, errOut)
		}(item)
	}
	for range refs {
		if err := <-results; err != nil {
			return err
		}
	}
	return nil
}

type taskImage struct{ name, target string }

type taskPublisher struct {
	bz      bazel.Bazel
	digests map[taskImage]string
}

// One development up uses a single registry and tag for all its tasks.
func (p taskPublisher) publish(ctx context.Context, cfg config.Config, task config.Task, tag string, w io.Writer) (string, error) {
	key := taskImage{task.ImageName, task.PushTarget}
	if image, ok := p.digests[key]; ok {
		return image, nil
	}
	image, err := publish(ctx, p.bz, cfg, task.ImageName, task.PushTarget, tag, w)
	if err == nil && p.digests != nil {
		p.digests[key] = image
	}
	return image, err
}

func runTask(ctx context.Context, k kube.Client, images taskPublisher, cfg config.Config, name, revision, owner, route string, w io.Writer) error {
	task, ok := cfg.Task(name)
	if !ok {
		return fmt.Errorf("unknown task %q", name)
	}
	for _, dependencyName := range task.Dependencies {
		dependency, ok := cfg.Dependency(dependencyName)
		if !ok {
			return fmt.Errorf("task %s has unknown dependency %q", name, dependencyName)
		}
		if err := k.Provision(ctx, dependency, owner, route); err != nil {
			return err
		}
	}
	image := ""
	if task.PushTarget != "" {
		var err error
		image, err = images.publish(ctx, cfg, task, route+"-"+shortRevision(revision), w)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "resolved task %s to %s\n", name, image)
	}
	if err := k.RunTask(ctx, task, cfg.TaskLockNamespace, image, revision, owner, route); err != nil {
		return err
	}
	fmt.Fprintln(w, "completed task", name)
	return nil
}
func shortRevision(revision string) string {
	if len(revision) > 12 {
		return revision[:12]
	}
	return revision
}
func names(ds []config.Deployable) string {
	v := make([]string, len(ds))
	for i := range ds {
		v[i] = ds[i].Name
	}
	return strings.Join(v, ",")
}
func doctor(ctx context.Context, r execx.Runner, c config.Config, base string, w io.Writer) error {
	registryHost := strings.Split(c.Registry, "/")[0]
	checks := []struct {
		name, cmd string
		args      []string
	}{{"git", "git", []string{"merge-base", base, "HEAD"}}, {"bazel", "bazel", []string{"query", c.MetadataQuery, "--output=label", "--noshow_progress"}}, {"kube-context", "kubectl", []string{"--context", c.KubeContext, "cluster-info"}}, {"gateway-api", "kubectl", []string{"--context", c.KubeContext, "get", "gateway", c.GatewayName, "--namespace", c.GatewayNamespace}}, {"internal-gateway", "kubectl", []string{"--context", c.KubeContext, "get", "gateway", c.InternalGatewayName, "--namespace", c.InternalGatewayNamespace}}, {"route-rbac", "kubectl", []string{"--context", c.KubeContext, "auth", "can-i", "create", "httproutes.gateway.networking.k8s.io", "--namespace", c.Namespace}}}
	for _, x := range checks {
		if _, err := r.Run(ctx, x.cmd, x.args, nil); err != nil {
			return fmt.Errorf("doctor %s: %w", x.name, err)
		}
		fmt.Fprintln(w, "ok", x.name)
	}
	// Registries that require token authentication answer 401 at /v2/.
	code, err := r.Run(ctx, "curl", []string{"-sS", "-o", "/dev/null", "-w", "%{http_code}", "https://" + registryHost + "/v2/"}, nil)
	if err != nil {
		return fmt.Errorf("doctor registry: %w", err)
	}
	if status := strings.TrimSpace(string(code)); status != "200" && status != "401" {
		return fmt.Errorf("doctor registry: https://%s/v2/ returned HTTP %s", registryHost, status)
	}
	fmt.Fprintln(w, "ok registry")
	labels, err := (kube.Client{Run: r, Context: c.KubeContext, Namespace: c.Namespace}).NamespaceLabels(ctx, c.Namespace)
	if err != nil {
		return fmt.Errorf("doctor routing namespace: %w", err)
	}
	if err := checkRoutingNamespace(c, labels); err != nil {
		return fmt.Errorf("doctor routing namespace: %w", err)
	}
	fmt.Fprintln(w, "ok routing namespace", c.Mode)
	if c.Mode == config.ModeProduction {
		if _, err := r.Run(ctx, "docker", []string{"version"}, nil); err != nil {
			return fmt.Errorf("doctor docker: %w", err)
		}
		fmt.Fprintln(w, "ok docker")
	}
	if c.HostTLS == config.HostTLSCertificate {
		for _, args := range [][]string{
			{"get", "ingressclass", c.IngressClass},
			{"auth", "can-i", "create", "ingresses.networking.k8s.io", "--namespace", c.Namespace},
			{"auth", "can-i", "get", "certificates.cert-manager.io", "--namespace", c.Namespace},
			{"get", "service", "dev-cli-gateway", "--namespace", c.Namespace},
			{"get", "clusterissuer", c.ClusterIssuer},
		} {
			if _, err := r.Run(ctx, "kubectl", append([]string{"--context", c.KubeContext}, args...), nil); err != nil {
				return fmt.Errorf("doctor branch hosts: %w", err)
			}
		}
		fmt.Fprintln(w, "ok branch hosts")
	}
	if c.HostTLS == config.HostTLSListenerSet {
		for _, args := range [][]string{
			{"get", "gateway", c.EdgeGatewayName, "--namespace", c.EdgeGatewayNamespace},
			{"get", "clusterissuer", c.ClusterIssuer},
			{"auth", "can-i", "create", "listenersets.gateway.networking.k8s.io", "--namespace", c.Namespace},
			{"auth", "can-i", "create", "certificates.cert-manager.io", "--namespace", c.Namespace},
		} {
			if _, err := r.Run(ctx, "kubectl", append([]string{"--context", c.KubeContext}, args...), nil); err != nil {
				return fmt.Errorf("doctor branch edge: %w", err)
			}
		}
		fmt.Fprintln(w, "ok branch edge")
	}
	for _, namespace := range c.Namespaces {
		for _, resource := range []string{"deployments", "services", "jobs.batch", "leases.coordination.k8s.io"} {
			if _, err := r.Run(ctx, "kubectl", []string{"--context", c.KubeContext, "auth", "can-i", "create", resource, "--namespace", namespace}, nil); err != nil {
				return fmt.Errorf("doctor %s %s RBAC: %w", namespace, resource, err)
			}
		}
		fmt.Fprintln(w, "ok namespace", namespace)
	}
	for _, resource := range []string{"backends.gateway.envoyproxy.io", "backendtrafficpolicies.gateway.envoyproxy.io"} {
		if _, err := r.Run(ctx, "kubectl", []string{"--context", c.KubeContext, "--namespace", c.Namespace, "get", resource, "-o", "name"}, nil); err != nil {
			return fmt.Errorf("doctor failover API: %w", err)
		}
		if _, err := r.Run(ctx, "kubectl", []string{"--context", c.KubeContext, "--namespace", c.Namespace, "auth", "can-i", "create", resource}, nil); err != nil {
			return fmt.Errorf("doctor failover RBAC: %w", err)
		}
		fmt.Fprintln(w, "ok", resource)
	}
	return nil
}
func status(ctx context.Context, k kube.Client, cfg config.Config, owner, branch, route string, localRunning bool, w io.Writer) error {
	var v kube.ObjectList
	for _, namespace := range cfg.Namespaces {
		scoped, err := k.In(namespace).List(ctx, kube.ManagedLabel+"=dev-cli,"+kube.RouteLabel+"="+route)
		if err != nil {
			return err
		}
		v.Items = append(v.Items, scoped.Items...)
	}
	routes, err := k.ListRoutes(ctx, kube.ManagedLabel+"=dev-cli,"+kube.RouteLabel+"="+route)
	if err != nil {
		return err
	}
	services := make([]map[string]any, 0, len(v.Items))
	health := "healthy"
	workerOnly := len(v.Items) > 0
	baseRef, baseRevision, sourceRevision, createdAt, expiresAt := "", "", "", "", ""
	for _, item := range v.Items {
		if item.Status.ReadyReplicas < 1 {
			health = "degraded"
		}
		a := item.Metadata.Annotations
		if a["dev-cli.io/sync-health"] != "healthy" {
			health = "degraded"
		}
		if baseRef == "" {
			baseRef, baseRevision, sourceRevision, createdAt, expiresAt = a["dev-cli.io/base-ref"], a["dev-cli.io/base-revision"], a["dev-cli.io/source-revision"], a["dev-cli.io/created-at"], a["dev-cli.io/expires-at"]
		}
		routing := "overlay"
		if a["dev-cli.io/kind"] == "worker" {
			routing = "none"
		} else {
			workerOnly = false
		}
		services = append(services, map[string]any{"service": item.Metadata.Labels[kube.ServiceLabel], "kind": a["dev-cli.io/kind"], "workload": item.Metadata.Name, "image": a["dev-cli.io/image"], "routing": routing, "readyReplicas": item.Status.ReadyReplicas, "syncHealth": a["dev-cli.io/sync-health"], "syncError": a["dev-cli.io/sync-error"], "lastSyncAt": a["dev-cli.io/last-sync-at"]})
	}
	age := "0s"
	routingHealth := "ready"
	if len(routes.Items) == 0 && workerOnly {
		routingHealth = "none"
	} else if !routes.RoutesReady() {
		routingHealth = "pending-or-degraded"
	}
	if created, err := time.Parse(time.RFC3339, createdAt); err == nil {
		age = time.Since(created).Round(time.Second).String()
	}
	out := map[string]any{"mode": cfg.Mode, "owner": owner, "branch": branch, "route": route, "baseRef": baseRef, "baseRevision": baseRevision, "sourceRevision": sourceRevision, "affectedServices": services, "routingResources": len(routes.Items), "syncHealth": health, "localLoopRunning": localRunning, "age": age, "expiresAt": expiresAt}
	marker, err := k.ReadLifecycle(ctx, route)
	if err != nil {
		return err
	}
	out["profile"] = "default"
	if marker != nil {
		out["profile"] = marker.Profile
	}
	out["teardownPending"] = marker != nil && (marker.OverlaysStopped || time.Now().After(marker.Expiry))
	out["routingHealth"] = routingHealth
	urls, baseURLs := map[string]string{}, map[string]string{}
	for _, host := range cfg.PublicHosts {
		urls[host], _ = deeplink.HostURL(host, route, "/")
		baseURLs[host] = "https://" + host + "/"
	}
	out["url"], _ = deeplink.HostURL(cfg.IngressHost, route, "/")
	out["baseURL"] = ""
	if cfg.IngressHost != "" {
		out["baseURL"] = "https://" + cfg.IngressHost + "/"
	}
	out["urls"], out["baseURLs"] = urls, baseURLs
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Fprintln(w, string(b))
	return nil
}
