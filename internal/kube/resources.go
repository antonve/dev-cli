package kube

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/document"
	"github.com/antonve/dev-cli/internal/naming"
)

const (
	dependencyManaged = "dev-cli-dependency"
	taskManaged       = "dev-cli-task"
	lockManaged       = "dev-cli-task-lock"
	microTimeFormat   = "2006-01-02T15:04:05.000000Z07:00"
)

var unresolvedVariable = regexp.MustCompile(`\$\{DEV_VAR_[^}]*\}`)

func substitute(value, route, namespace string, variables map[string]string) (string, error) {
	replacements := []string{"${DEV_ROUTE}", route, "${DEV_NAMESPACE}", namespace}
	for name, value := range variables {
		replacements = append(replacements, "${DEV_VAR_"+name+"}", value)
	}
	rendered := strings.NewReplacer(replacements...).Replace(value)
	if unknown := unresolvedVariable.FindString(rendered); unknown != "" {
		return "", fmt.Errorf("unknown variable %s", unknown)
	}
	return rendered, nil
}

func readObjects(root, path, route, namespace string, variables map[string]string) ([]map[string]any, error) {
	b, err := readManifestFile(root, path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	rendered, err := substitute(string(b), route, namespace, variables)
	if err != nil {
		return nil, fmt.Errorf("manifest %s: %w", path, err)
	}
	b = []byte(rendered)
	var raw map[string]any
	if err := document.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	if raw["kind"] == "List" {
		items, ok := raw["items"].([]any)
		if !ok {
			return nil, fmt.Errorf("manifest %s List has invalid items", path)
		}
		objects := make([]map[string]any, 0, len(items))
		for _, item := range items {
			object, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("manifest %s contains a non-object item", path)
			}
			objects = append(objects, object)
		}
		return objects, nil
	}
	return []map[string]any{raw}, nil
}

func prepareObjects(objects []map[string]any, namespace, managed, owner, route, service string) error {
	for _, object := range objects {
		kind, _ := object["kind"].(string)
		if kind == "" || object["apiVersion"] == nil {
			return fmt.Errorf("manifest object requires apiVersion and kind")
		}
		if kind == "Secret" {
			return fmt.Errorf("Secret bodies are not accepted; reference a pre-existing Secret")
		}
		switch kind {
		case "Namespace", "Node", "PersistentVolume", "ClusterRole", "ClusterRoleBinding", "CustomResourceDefinition", "StorageClass", "GatewayClass":
			return fmt.Errorf("cluster-scoped kind %s is not accepted", kind)
		}
		metadata, _ := object["metadata"].(map[string]any)
		if metadata == nil {
			return fmt.Errorf("%s requires metadata", kind)
		}
		name, _ := metadata["name"].(string)
		if name == "" {
			return fmt.Errorf("%s requires metadata.name", kind)
		}
		declared, _ := metadata["namespace"].(string)
		if declared != "" && declared != namespace {
			return fmt.Errorf("%s/%s namespace %q is outside declared scope %q", kind, name, declared, namespace)
		}
		metadata["namespace"] = namespace
		original, _ := metadata["labels"].(map[string]any)
		if original == nil {
			original = map[string]any{}
		}
		for key, value := range labels(owner, route, service) {
			original[key] = value
		}
		original[ManagedLabel] = managed
		metadata["labels"] = original
	}
	return nil
}

func objectIdentity(object map[string]any) (string, string) {
	kind, _ := object["kind"].(string)
	metadata, _ := object["metadata"].(map[string]any)
	name, _ := metadata["name"].(string)
	return strings.ToLower(kind), name
}

func (c Client) ensureManaged(ctx context.Context, kind, name, managed, owner, route string) error {
	out, err := c.RunKubectl(ctx, []string{"get", kind, name, "--ignore-not-found=true", "-o", "json"}, nil)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil
	}
	var object struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(out, &object); err != nil {
		return err
	}
	labels := object.Metadata.Labels
	if labels[ManagedLabel] != managed || labels[OwnerLabel] != naming.Slug(owner, 40) || labels[RouteLabel] != route {
		return fmt.Errorf("refusing to mutate %s/%s: ownership labels do not match", kind, name)
	}
	return nil
}

// RecordedDependency is a dependency with its manifest already rendered, so it
// can be provisioned or removed without the checkout.
type RecordedDependency struct {
	Name      string             `json:"name"`
	Namespace string             `json:"namespace"`
	Retention string             `json:"retention"`
	Readiness []config.Readiness `json:"readiness,omitempty"`
	Objects   []map[string]any   `json:"objects"`
}

func (c Client) RenderDependency(d config.Dependency, route string) (RecordedDependency, error) {
	objects, err := readObjects(c.ManifestRoot, d.Manifest, route, d.Namespace, c.Variables)
	return RecordedDependency{Name: d.Name, Namespace: d.Namespace, Retention: d.Retention, Readiness: d.Readiness, Objects: objects}, err
}

// objects returns a private copy: provisioning annotates objects in place.
func (d RecordedDependency) objects() []map[string]any {
	b, _ := json.Marshal(d.Objects)
	var objects []map[string]any
	_ = json.Unmarshal(b, &objects)
	return objects
}

func (c Client) Provision(ctx context.Context, d config.Dependency, owner, route string) error {
	recorded, err := c.RenderDependency(d, route)
	if err != nil {
		return err
	}
	return c.ProvisionRecorded(ctx, recorded, owner, route)
}

func (c Client) ProvisionRecorded(ctx context.Context, d RecordedDependency, owner, route string) error {
	c = c.In(d.Namespace)
	objects := d.objects()
	if err := prepareObjects(objects, d.Namespace, dependencyManaged, owner, route, d.Name); err != nil {
		return err
	}
	for _, object := range objects {
		metadata := object["metadata"].(map[string]any)
		annotations, _ := metadata["annotations"].(map[string]any)
		if annotations == nil {
			annotations = map[string]any{}
		}
		annotations["dev-cli.io/retention"] = d.Retention
		metadata["annotations"] = annotations
		digest, _ := json.Marshal(object)
		sum := sha256.Sum256(digest)
		annotations["dev-cli.io/manifest-sha256"] = hex.EncodeToString(sum[:])
	}
	for _, object := range objects {
		kind, name := objectIdentity(object)
		payload, _ := json.Marshal(object)
		existing, err := c.RunKubectl(ctx, []string{"get", kind, name, "--ignore-not-found=true", "-o", "json"}, nil)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(existing)) > 0 {
			if err := c.ensureManagedJSON(existing, kind, name, dependencyManaged, owner, route); err != nil {
				return err
			}
			var current struct {
				Metadata struct {
					Annotations map[string]string `json:"annotations"`
					Namespace   string            `json:"namespace"`
				} `json:"metadata"`
			}
			if json.Unmarshal(existing, &current) != nil || current.Metadata.Namespace != d.Namespace || current.Metadata.Annotations["dev-cli.io/manifest-sha256"] != object["metadata"].(map[string]any)["annotations"].(map[string]any)["dev-cli.io/manifest-sha256"] {
				return fmt.Errorf("dependency %s object %s/%s differs from its immutable provisioned manifest", d.Name, kind, name)
			}
			continue
		}
		dry, err := c.RunKubectl(ctx, []string{"create", "--dry-run=server", "-f", "-", "-o", "json"}, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("validate dependency %s object %s/%s: %w", d.Name, kind, name, err)
		}
		var validated struct {
			Metadata struct {
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(dry, &validated); err != nil || validated.Metadata.Namespace != d.Namespace {
			return fmt.Errorf("dependency %s object %s/%s is not namespaced in %s", d.Name, kind, name, d.Namespace)
		}
		if _, err := c.RunKubectl(ctx, []string{"create", "-f", "-"}, bytes.NewReader(payload)); err != nil {
			return fmt.Errorf("create dependency %s object %s/%s: %w", d.Name, kind, name, err)
		}
	}
	for _, ready := range d.Readiness {
		timeout := ready.Timeout
		if timeout == "" {
			timeout = "2m"
		}
		waitFor := "condition=" + ready.Condition
		if ready.JSONPath != "" {
			waitFor = "jsonpath={" + ready.JSONPath + "}=" + ready.Value
		}
		args := []string{"wait", ready.Resource + "/" + strings.ReplaceAll(ready.Name, "${DEV_ROUTE}", route), "--for=" + waitFor, "--timeout=" + timeout}
		if _, err := c.RunKubectl(ctx, args, nil); err != nil {
			return fmt.Errorf("dependency %s readiness: %w", d.Name, err)
		}
	}
	return nil
}

func (c Client) ensureManagedJSON(out []byte, kind, name, managed, owner, route string) error {
	var object struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(out, &object); err != nil {
		return err
	}
	labels := object.Metadata.Labels
	if labels[ManagedLabel] != managed || labels[OwnerLabel] != naming.Slug(owner, 40) || labels[RouteLabel] != route {
		return fmt.Errorf("refusing to mutate %s/%s: ownership labels do not match", kind, name)
	}
	return nil
}

func (c Client) RemoveDependency(ctx context.Context, d config.Dependency, owner, route string) (bool, error) {
	if d.Retention == "retain" {
		return false, nil
	}
	recorded, err := c.RenderDependency(d, route)
	if err != nil {
		return false, err
	}
	return c.RemoveRecorded(ctx, recorded, owner, route)
}

func (c Client) RemoveRecorded(ctx context.Context, d RecordedDependency, owner, route string) (bool, error) {
	if d.Retention != "down" {
		return false, nil
	}
	c = c.In(d.Namespace)
	objects := d.objects()
	if err := prepareObjects(objects, d.Namespace, dependencyManaged, owner, route, d.Name); err != nil {
		return false, err
	}
	removed := false
	for _, object := range objects {
		kind, name := objectIdentity(object)
		existing, err := c.RunKubectl(ctx, []string{"get", kind, name, "--ignore-not-found=true", "-o", "json"}, nil)
		if err != nil {
			return false, err
		}
		if len(bytes.TrimSpace(existing)) == 0 {
			continue
		}
		if err := c.ensureManagedJSON(existing, kind, name, dependencyManaged, owner, route); err != nil {
			return false, err
		}
		var current struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
				UID         string            `json:"uid"`
			} `json:"metadata"`
		}
		if json.Unmarshal(existing, &current) != nil || current.Metadata.Annotations["dev-cli.io/retention"] != "down" || current.Metadata.UID == "" {
			return false, fmt.Errorf("refusing to delete retained dependency object %s/%s", kind, name)
		}
		path, err := c.namespacedResourcePath(ctx, object, name)
		if err != nil {
			return false, err
		}
		options, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Foreground", "preconditions": map[string]any{"uid": current.Metadata.UID}})
		if _, err := c.RunKubectl(ctx, []string{"delete", "--raw", path, "-f", "-"}, bytes.NewReader(options)); err != nil {
			return false, err
		}
		deadline := time.Now().Add(30 * time.Second)
		deleted := false
		for time.Now().Before(deadline) {
			out, err := c.RunKubectl(ctx, []string{"get", kind, name, "--ignore-not-found=true", "-o", "json"}, nil)
			if err != nil {
				return false, err
			}
			if len(bytes.TrimSpace(out)) == 0 {
				deleted = true
				break
			}
			var live struct {
				Metadata struct {
					UID string `json:"uid"`
				} `json:"metadata"`
			}
			if json.Unmarshal(out, &live) == nil && live.Metadata.UID != current.Metadata.UID {
				deleted = true
				break
			}
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		if !deleted {
			return false, fmt.Errorf("timed out waiting for dependency object %s/%s uid %s to be deleted", kind, name, current.Metadata.UID)
		}
		removed = true
	}
	return removed, nil
}

func (c Client) namespacedResourcePath(ctx context.Context, object map[string]any, name string) (string, error) {
	apiVersion, _ := object["apiVersion"].(string)
	kind, _ := object["kind"].(string)
	group := ""
	if parts := strings.SplitN(apiVersion, "/", 2); len(parts) == 2 {
		group = parts[0]
	}
	out, err := c.RunKubectl(ctx, []string{"api-resources", "--namespaced=true", "--api-group=" + group, "-o", "wide", "--no-headers"}, nil)
	if err != nil {
		return "", err
	}
	resource := ""
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		for i := 1; i+2 < len(fields); i++ {
			if fields[i] == apiVersion && fields[i+1] == "true" && strings.EqualFold(fields[i+2], kind) {
				resource = fields[0]
				break
			}
		}
		if resource != "" {
			break
		}
	}
	if resource == "" {
		return "", fmt.Errorf("cannot resolve namespaced API resource for %s %s", apiVersion, kind)
	}
	prefix := "/api/" + url.PathEscape(apiVersion)
	if group != "" {
		parts := strings.SplitN(apiVersion, "/", 2)
		prefix = "/apis/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
	}
	return prefix + "/namespaces/" + url.PathEscape(c.Namespace) + "/" + url.PathEscape(resource) + "/" + url.PathEscape(name), nil
}

type lease struct {
	Metadata struct {
		Name, Namespace, UID, ResourceVersion string
		Labels, Annotations                   map[string]string
	} `json:"metadata"`
	Spec struct {
		Holder   string    `json:"holderIdentity"`
		Duration int       `json:"leaseDurationSeconds"`
		Renew    time.Time `json:"renewTime"`
	} `json:"spec"`
}

func lockName(target string) string {
	sum := sha256.Sum256([]byte(target))
	return "dev-task-" + hex.EncodeToString(sum[:])[:16]
}

// TeardownTaskLocks classifies all hooks before the first can reclaim a
// Lease. One fixed target, even on a later hook, makes that target shared.
// A nil checkout selects the marker's recorded tasks.
func (c Client) TeardownTaskLocks(route string, names []string, checkout *config.Config, recorded *Teardown) (map[string]string, error) {
	locks := make(map[string]string)
	for _, name := range names {
		var target, template, namespace string
		if checkout != nil {
			task, _ := checkout.Task(name)
			rendered, err := substitute(task.Target, route, task.Namespace, c.Variables)
			if err != nil {
				return nil, fmt.Errorf("task %s target: %w", name, err)
			}
			target, template, namespace = rendered, task.Target, checkout.TaskLockNamespace
		} else {
			task := recorded.Tasks[name]
			target, template, namespace = task.Target, task.TargetTemplate, recorded.TaskLockNamespace
			// Older markers have only the rendered target.
			rendered, err := substitute(template, route, task.Namespace, c.Variables)
			if err != nil || rendered != target {
				template = ""
			}
		}
		if !strings.Contains(template, "${DEV_ROUTE}") {
			locks[target] = ""
		} else if _, seen := locks[target]; !seen {
			locks[target] = namespace
		}
	}
	return locks, nil
}

func (c Client) DeleteTaskLock(ctx context.Context, target string) error {
	name := lockName(target)
	out, err := c.RunKubectl(ctx, []string{"get", "lease", name, "--ignore-not-found=true", "-o", "json"}, nil)
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return err
	}
	var current lease
	if err := json.Unmarshal(out, &current); err != nil {
		return err
	}
	m := current.Metadata
	if current.Spec.Holder != "" {
		return nil
	}
	if m.Name != name || m.Namespace != c.Namespace || m.Labels[ManagedLabel] != lockManaged ||
		m.Annotations["dev-cli.io/task-target"] != target || m.UID == "" || m.ResourceVersion == "" {
		return fmt.Errorf("refusing to delete unverified lease/%s", name)
	}
	// A new holder can acquire the same Lease (and UID) after our read.
	options, _ := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions",
		"preconditions": map[string]string{"uid": m.UID, "resourceVersion": m.ResourceVersion},
	})
	path := "/apis/coordination.k8s.io/v1/namespaces/" + url.PathEscape(c.Namespace) + "/leases/" + name
	_, err = c.RunKubectl(ctx, []string{"delete", "--raw", path, "-f", "-"}, bytes.NewReader(options))
	return err
}

func (c Client) acquireTaskLock(ctx context.Context, task config.Task, lockNamespace, holder string, timeout time.Duration) (func(), error) {
	c = c.In(lockNamespace)
	name, now, duration := lockName(task.Target), time.Now().UTC(), int(timeout.Seconds())+60
	out, err := c.RunKubectl(ctx, []string{"get", "lease", name, "--ignore-not-found=true", "-o", "json"}, nil)
	if err != nil {
		return nil, err
	}
	var current lease
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &current); err != nil {
			return nil, err
		}
		if current.Metadata.Labels[ManagedLabel] != lockManaged {
			return nil, fmt.Errorf("refusing to adopt lease/%s", name)
		}
		if current.Spec.Holder != "" {
			if err := c.prepareTaskTakeover(ctx, task, current, now); err != nil {
				return nil, err
			}
		}
	}
	object := map[string]any{"apiVersion": "coordination.k8s.io/v1", "kind": "Lease", "metadata": map[string]any{"name": name, "namespace": lockNamespace, "labels": map[string]any{ManagedLabel: lockManaged}, "annotations": map[string]any{"dev-cli.io/task-target": task.Target}}, "spec": map[string]any{"holderIdentity": holder, "leaseDurationSeconds": duration, "renewTime": now.Format(microTimeFormat)}}
	verb := "create"
	if current.Metadata.ResourceVersion != "" {
		object["metadata"].(map[string]any)["resourceVersion"] = current.Metadata.ResourceVersion
		verb = "replace"
	}
	payload, _ := json.Marshal(object)
	if _, err := c.RunKubectl(ctx, []string{verb, "-f", "-"}, bytes.NewReader(payload)); err != nil {
		return nil, fmt.Errorf("acquire task target %q: %w", task.Target, err)
	}
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		out, err := c.RunKubectl(releaseCtx, []string{"get", "lease", name, "-o", "json"}, nil)
		if err != nil {
			return
		}
		var latest lease
		if json.Unmarshal(out, &latest) != nil || latest.Spec.Holder != holder {
			return
		}
		object["metadata"].(map[string]any)["resourceVersion"] = latest.Metadata.ResourceVersion
		object["spec"].(map[string]any)["holderIdentity"] = ""
		object["spec"].(map[string]any)["renewTime"] = time.Now().UTC().Format(microTimeFormat)
		payload, _ := json.Marshal(object)
		_, _ = c.RunKubectl(releaseCtx, []string{"replace", "-f", "-"}, bytes.NewReader(payload))
	}, nil
}

func (c Client) prepareTaskTakeover(ctx context.Context, task config.Task, current lease, now time.Time) error {
	ns, job, _ := strings.Cut(current.Spec.Holder, "/")
	if ns == "" || job == "" || strings.Contains(job, "/") {
		return fmt.Errorf("cannot verify task lock holder %q", current.Spec.Holder)
	}
	out, err := c.In(ns).RunKubectl(ctx, []string{"get", "job", job, "--ignore-not-found=true", "-o", "json"}, nil)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) > 0 {
		if terminal, err := terminalJob(out); err != nil || terminal {
			return err
		}
	} else {
		expired := !current.Spec.Renew.IsZero() && current.Spec.Duration > 0 &&
			!now.Before(current.Spec.Renew.Add(time.Duration(current.Spec.Duration)*time.Second))
		if expired && ns == task.Namespace && c.Namespace != "" && c.TeardownLocks[task.Target] == c.Namespace &&
			current.Metadata.Annotations["dev-cli.io/task-target"] == task.Target && current.Metadata.ResourceVersion != "" {
			return c.In(ns).reserveJobName(ctx, job)
		}
	}
	return fmt.Errorf("task target %q is locked by %s in lease/%s", task.Target, current.Spec.Holder, lockName(task.Target))
}

// The old client may only be paused between acquiring the Lease and creating
// its Job. Win that exact create before replacing the Lease. Keep the zero-Pod
// Job outside route cleanup so a late create still fails after teardown.
func (c Client) reserveJobName(ctx context.Context, name string) error {
	job := map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": name, "labels": map[string]string{ManagedLabel: "dev-cli-task-reservation"}},
		"spec": map[string]any{
			"completions": 0, "parallelism": 0,
			"template": map[string]any{"spec": map[string]any{
				"restartPolicy": "Never", "automountServiceAccountToken": false,
				"containers": []any{map[string]any{
					"name": "reservation", "image": "invalid.example/never-run",
					"securityContext": map[string]any{
						"runAsNonRoot": true, "allowPrivilegeEscalation": false,
						"capabilities":   map[string]any{"drop": []string{"ALL"}},
						"seccompProfile": map[string]string{"type": "RuntimeDefault"},
					},
				}},
			}},
		},
	}
	payload, _ := json.Marshal(job)
	if _, err := c.RunKubectl(ctx, []string{"create", "-f", "-"}, bytes.NewReader(payload)); err != nil {
		return fmt.Errorf("reserve missing task Job %s/%s: %w", c.Namespace, name, err)
	}
	return nil
}

type jobStatus struct {
	Status struct {
		Conditions []struct{ Type, Status string } `json:"conditions"`
	} `json:"status"`
}

func terminalJob(data []byte) (bool, error) {
	var job jobStatus
	if err := json.Unmarshal(data, &job); err != nil {
		return false, err
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status == "True" && (condition.Type == "Complete" || condition.Type == "Failed") {
			return true, nil
		}
	}
	return false, nil
}

// RecordedTask is a task Job rendered for one route: variables substituted
// and its published image injected. Running it needs only the cluster.
type RecordedTask struct {
	Namespace      string         `json:"namespace"`
	Target         string         `json:"target"`
	TargetTemplate string         `json:"targetTemplate,omitempty"`
	Timeout        string         `json:"timeout"`
	Dependencies   []string       `json:"dependencies,omitempty"`
	Image          string         `json:"image,omitempty"`
	Job            map[string]any `json:"job"`
}

func (c Client) RenderTask(task config.Task, image, route string) (RecordedTask, error) {
	target, err := substitute(task.Target, route, task.Namespace, c.Variables)
	if err != nil {
		return RecordedTask{}, fmt.Errorf("task %s target: %w", task.Name, err)
	}
	objects, err := readObjects(c.ManifestRoot, task.Manifest, route, task.Namespace, c.Variables)
	if err != nil {
		return RecordedTask{}, err
	}
	if len(objects) != 1 || objects[0]["kind"] != "Job" {
		return RecordedTask{}, fmt.Errorf("task %s manifest must contain exactly one batch/v1 Job", task.Name)
	}
	if image != "" {
		spec, _ := objects[0]["spec"].(map[string]any)
		if spec == nil {
			return RecordedTask{}, fmt.Errorf("task %s Job has no spec", task.Name)
		}
		template, _ := spec["template"].(map[string]any)
		if template == nil {
			return RecordedTask{}, fmt.Errorf("task %s Job has no pod template", task.Name)
		}
		podSpec, _ := template["spec"].(map[string]any)
		if podSpec == nil {
			return RecordedTask{}, fmt.Errorf("task %s Job has no pod spec", task.Name)
		}
		found := false
		for _, field := range []string{"containers", "initContainers"} {
			containers, _ := podSpec[field].([]any)
			for _, value := range containers {
				container, _ := value.(map[string]any)
				if container["name"] == task.Container {
					container["image"] = image
					found = true
				}
			}
		}
		if !found {
			return RecordedTask{}, fmt.Errorf("task %s has no image container %q", task.Name, task.Container)
		}
	}
	recorded := RecordedTask{Namespace: task.Namespace, Target: target, Timeout: task.Timeout, Dependencies: task.Dependencies, Image: image, Job: objects[0]}
	if strings.Contains(task.Target, "${DEV_ROUTE}") {
		recorded.TargetTemplate = task.Target
	}
	return recorded, nil
}

func (c Client) RunTask(ctx context.Context, task config.Task, lockNamespace, image, revision, owner, route string) error {
	recorded, err := c.RenderTask(task, image, route)
	if err != nil {
		return err
	}
	return c.RunRecordedTask(ctx, task.Name, recorded, lockNamespace, revision, owner, route)
}

func (c Client) RunRecordedTask(ctx context.Context, taskName string, recorded RecordedTask, lockNamespace, revision, owner, route string) error {
	task := config.Task{Name: taskName, Namespace: recorded.Namespace, Target: recorded.Target, Timeout: recorded.Timeout}
	timeout, _ := time.ParseDuration(task.Timeout)
	c = c.In(task.Namespace)
	b, _ := json.Marshal(recorded.Job)
	objects := []map[string]any{{}}
	if err := json.Unmarshal(b, &objects[0]); err != nil || objects[0]["kind"] != "Job" {
		return fmt.Errorf("task %s has no recorded Job", task.Name)
	}
	metadata, _ := objects[0]["metadata"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
		objects[0]["metadata"] = metadata
	}
	name := naming.Resource(task.Name+"-"+strings.ToLower(rand.Text()[:8]), route)
	metadata["name"] = name
	annotations, _ := metadata["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
	}
	annotations["dev-cli.io/source-revision"] = revision
	annotations["dev-cli.io/owner-original"] = owner
	metadata["annotations"] = annotations
	if err := prepareObjects(objects, task.Namespace, taskManaged, owner, route, task.Name); err != nil {
		return err
	}
	if err := c.ensureManaged(ctx, "job", name, taskManaged, owner, route); err != nil {
		return err
	}
	holder := task.Namespace + "/" + name
	release, err := c.acquireTaskLock(ctx, task, lockNamespace, holder, timeout)
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	payload, _ := json.Marshal(objects[0])
	// The API may create the Job even when kubectl loses the response. From this
	// point onward only terminal Job proof may release the target lock.
	started = true
	if _, err := c.RunKubectl(ctx, []string{"create", "-f", "-"}, bytes.NewReader(payload)); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := c.RunKubectl(ctx, []string{"get", "job", name, "-o", "json"}, nil)
		if err != nil {
			return err
		}
		var status jobStatus
		if err := json.Unmarshal(out, &status); err != nil {
			return err
		}
		for _, condition := range status.Status.Conditions {
			if condition.Status != "True" {
				continue
			}
			if condition.Type == "Complete" {
				release()
				return nil
			}
			if condition.Type == "Failed" {
				release()
				return fmt.Errorf("task %s failed; inspect with kubectl --context %s -n %s logs job/%s", task.Name, c.Context, task.Namespace, name)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("task %s did not complete within %s", task.Name, task.Timeout)
}
