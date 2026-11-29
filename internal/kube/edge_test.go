package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/antonve/dev-cli/internal/config"
)

type edgeRunner struct {
	captureRunner
	owner string
}

func (r *edgeRunner) Run(ctx context.Context, name string, args []string, in io.Reader) ([]byte, error) {
	if strings.Join(args[4:], " ") == "get configmap lifecycle-dev-route --ignore-not-found=true -o json" {
		return fmt.Appendf(nil, `{"metadata":{"uid":"marker-uid","labels":{"dev-cli.io/managed-by":"dev-cli","dev-cli.io/owner":%q,"dev-cli.io/route":"route","dev-cli.io/lifecycle-marker":"true"}}}`, r.owner), nil
	}
	return r.captureRunner.Run(ctx, name, args, in)
}

func TestListenerSetRoutesShareTheCertificateAndLifecycle(t *testing.T) {
	runner := &edgeRunner{owner: "alice"}
	client := Client{Run: runner, Namespace: "routes"}
	cfg := config.Config{
		Namespace: "routes", PublicHosts: []string{"app.dev.lab", "account.dev.lab"}, ClusterIssuer: "branch-acme",
		HostTLS: "listenerSet", GatewayName: "internal", GatewayNamespace: "gateway",
	}
	edgeConfig := []byte(`{"edgeGatewayName":"edge","edgeGatewayNamespace":"gateway","edgeGatewayHTTPSection":"branches","edgeBackendService":"inner-proxy"}`)
	if err := json.Unmarshal(edgeConfig, &cfg); err != nil {
		t.Fatal(err)
	}
	deployables := []config.Deployable{{Name: "api", PublicPath: "/api", PublicHost: "account.dev.lab", Port: 8080}}
	apply := func() error {
		return client.ApplyRoutes(context.Background(), cfg, deployables, nil, "alice", "branch", "head", "main", "base", "route", time.Now())
	}
	if err := apply(); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Kind     string
			Metadata struct {
				Name            string
				OwnerReferences []struct{ UID string }
			}
			Spec json.RawMessage
		}
	}
	if err := json.Unmarshal(runner.payload, &list); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, item := range list.Items {
		spec := string(item.Spec)
		switch item.Kind {
		case "Ingress":
			t.Fatal("ListenerSet mode created an Ingress")
		case "ListenerSet", "Certificate":
			if len(item.Metadata.OwnerReferences) != 1 || item.Metadata.OwnerReferences[0].UID != "marker-uid" {
				t.Fatalf("%s is not owned by the route lifecycle", item.Kind)
			}
			if !strings.Contains(spec, "route.app.dev.lab") || !strings.Contains(spec, "route.account.dev.lab") || !strings.Contains(spec, "edge-tls-dev-route") {
				t.Fatalf("%s did not cover all branch hosts: %s", item.Kind, spec)
			}
			found[item.Kind] = true
		case "HTTPRoute":
			if strings.Contains(spec, `"sectionName":"branches"`) && strings.Contains(spec, `"scheme":"https"`) {
				found["redirect"] = true
			}
			if strings.Contains(spec, `"kind":"ListenerSet"`) && strings.Contains(spec, `"name":"inner-proxy","namespace":"gateway","port":80`) && strings.Contains(spec, "route.account.dev.lab") {
				found["edgeBackend"] = true
			}
		}
	}
	for _, kind := range []string{"Certificate", "ListenerSet", "redirect", "edgeBackend"} {
		if !found[kind] {
			t.Errorf("missing %s in %s", kind, runner.payload)
		}
	}
	runner.owner = "bob"
	if err := apply(); err == nil {
		t.Fatal("accepted another owner's lifecycle marker")
	}
}
