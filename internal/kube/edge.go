package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/naming"
)

func BranchCertificateName(mode config.HostTLS, route string) string {
	if mode == config.HostTLSListenerSet {
		return naming.Resource("edge-tls", route)
	}
	return naming.Resource("tls", route)
}

type branchEdge struct {
	markerUID   string
	certificate map[string]any
	routes      []any
}

// StartBranchCertificate asks cert-manager to issue the certificate. ApplyRoutes
// publishes the listeners later, only if the same lifecycle still owns the route.
func (c *Client) StartBranchCertificate(ctx context.Context, cfg config.Config, owner, branch, revision, baseRef, baseRevision, route string, expiry time.Time) error {
	edge, err := c.branchEdge(ctx, cfg, owner, branch, revision, baseRef, baseRevision, route, expiry, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	if err := c.writeOwnedObjects(ctx, []any{edge.certificate}, owner, route); err != nil {
		return err
	}
	c.certificateOwnerUID = edge.markerUID
	return nil
}

func (c Client) branchEdge(ctx context.Context, cfg config.Config, owner, branch, revision, baseRef, baseRevision, route string, expiry time.Time, created string) (*branchEdge, error) {
	marker := naming.Resource("lifecycle", route)
	out, err := c.RunKubectl(ctx, []string{"get", "configmap", marker, "--ignore-not-found=true", "-o", "json"}, nil)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("branch %s has no lifecycle marker for its edge resources", route)
	}
	if err := c.ensureOwnedJSON(out, "configmap", marker, owner, route); err != nil {
		return nil, err
	}
	var object struct {
		Metadata struct {
			UID    string
			Labels map[string]string
		}
	}
	if err := json.Unmarshal(out, &object); err != nil {
		return nil, err
	}
	if object.Metadata.UID == "" || object.Metadata.Labels[LifecycleLabel] != "true" {
		return nil, fmt.Errorf("invalid lifecycle marker for branch %s", route)
	}

	certificate := BranchCertificateName(cfg.HostTLS, route)
	listenerSet := naming.Resource("branch-edge", route)
	forward := naming.Resource("forward-edge", route)
	parent := map[string]any{"name": cfg.EdgeGatewayName, "namespace": cfg.EdgeGatewayNamespace}
	hosts, listeners := []any{}, []any{}
	for i, suffix := range cfg.PublicHosts {
		host := route + "." + suffix
		hosts = append(hosts, host)
		listeners = append(listeners, map[string]any{
			"name": fmt.Sprintf("https-%d", i+1), "hostname": host, "protocol": "HTTPS", "port": 443,
			"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}},
			"tls":           map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"name": certificate}}},
		})
	}
	metadata := func(name string) map[string]any {
		return map[string]any{
			"name": name, "labels": labels(owner, route, "branch-edge"),
			"annotations": annotations(owner, branch, revision, baseRef, baseRevision, "", expiry, created),
			"ownerReferences": []any{map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap", "name": marker, "uid": object.Metadata.UID,
				"blockOwnerDeletion": true,
			}},
		}
	}
	service := config.Deployable{Name: "branch-edge"}
	return &branchEdge{
		markerUID: object.Metadata.UID,
		certificate: map[string]any{
			"apiVersion": "cert-manager.io/v1", "kind": "Certificate", "metadata": metadata(certificate),
			"spec": map[string]any{"secretName": certificate, "dnsNames": hosts, "issuerRef": map[string]any{
				"group": "cert-manager.io", "kind": "ClusterIssuer", "name": cfg.ClusterIssuer,
			}},
		},
		routes: []any{
			map[string]any{
				"apiVersion": "gateway.networking.k8s.io/v1", "kind": "ListenerSet", "metadata": metadata(listenerSet),
				"spec": map[string]any{"parentRef": parent, "listeners": listeners},
			},
			routeObject(service, map[string]any{
				"name": cfg.EdgeGatewayName, "namespace": cfg.EdgeGatewayNamespace, "sectionName": cfg.EdgeGatewayHTTPSection,
			}, naming.Resource("redirect-edge", route), hosts, []any{map[string]any{"filters": []any{map[string]any{
				"type": "RequestRedirect", "requestRedirect": map[string]any{"scheme": "https", "statusCode": 308},
			}}}}, owner, branch, revision, baseRef, baseRevision, route, expiry, created),
			routeObject(service, map[string]any{"name": listenerSet, "kind": "ListenerSet"}, forward, hosts, []any{map[string]any{
				"backendRefs": []any{map[string]any{"name": cfg.EdgeBackendService, "namespace": cfg.GatewayNamespace, "port": 80}},
				"timeouts":    map[string]any{"request": "0s"},
			}}, owner, branch, revision, baseRef, baseRevision, route, expiry, created),
			map[string]any{
				"apiVersion": "gateway.envoyproxy.io/v1alpha1", "kind": "BackendTrafficPolicy", "metadata": metadata(forward),
				"spec": map[string]any{
					"targetRefs": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": forward}},
					"timeout":    map[string]any{"http": map[string]any{"streamIdleTimeout": "3600s"}},
				},
			},
		},
	}, nil
}

func (c Client) WaitBranchEdge(ctx context.Context, route string) error {
	_, err := c.RunKubectl(ctx, []string{"wait", "listenerset/" + naming.Resource("branch-edge", route), "--for=condition=Programmed", "--timeout=60s"}, nil)
	return err
}
