package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/antonve/dev-cli/internal/config"
	"github.com/antonve/dev-cli/internal/naming"
)

type certificateRunner struct {
	*lifecycleRunner
	created, ready bool
	replaceMarker  bool
	failRecord     bool
	deadline       time.Time
}

func (r *certificateRunner) Run(ctx context.Context, command string, args []string, in io.Reader) ([]byte, error) {
	if r.replaceMarker && command == "bazel" && args[0] == "run" {
		for name, body := range r.objects {
			if strings.Contains(name, "/configmap/lifecycle-") {
				r.objects[name] = bytes.ReplaceAll(body, []byte("marker-uid"), []byte("replacement-uid"))
			}
		}
	}
	if command == "kubectl" && len(args) > 5 {
		if r.failRecord && args[4] == "patch" && args[5] == "configmap" {
			return nil, errors.New("save teardown failed")
		}
		if args[4] == "get" && args[5] == "httproutes" {
			return []byte(`{"items":[{"metadata":{"generation":1},"status":{"parents":[{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}}]}`), nil
		}
		if args[4] == "wait" && strings.HasPrefix(args[5], "certificate/") {
			if !slices.Contains(args, "--for=create") && !r.created {
				return nil, errors.New("certificates.cert-manager.io not found")
			}
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 120*time.Second {
				return nil, errors.New("certificate wait has no bounded deadline")
			}
			if slices.Contains(args, "--for=create") {
				r.created, r.deadline = true, deadline
				return nil, nil
			}
			if !deadline.Equal(r.deadline) {
				return nil, errors.New("readiness wait reset the certificate timeout")
			}
			r.events = append(r.events, "certificate-ready")
			r.ready = true
			return nil, nil
		}
		if args[4] == "get" && args[5] == "pods" {
			return nil, errors.New("sync boundary")
		}
	}
	return r.lifecycleRunner.Run(ctx, command, args, in)
}

func TestUpWaitsForCertificateCreationAndReadiness(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		mode                      config.HostTLS
		replaceMarker, failRecord bool
	}{
		{"ingress", config.HostTLSCertificate, false, false},
		{"listenerSet", config.HostTLSListenerSet, false, false},
		{"replaced lifecycle", config.HostTLSListenerSet, true, false},
		{"missing teardown", config.HostTLSListenerSet, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			base, cfg, _ := lifecycleFixture(t)
			cfg.Hooks.BeforeUp = nil
			cfg.Hooks.Deployables = nil
			cfg.HostTLS, cfg.IngressHost = mode, "app.dev.lab"
			if mode == config.HostTLSListenerSet {
				cfg.EdgeGatewayName, cfg.EdgeGatewayNamespace = "edge", "gateway"
				cfg.EdgeGatewayHTTPSection, cfg.EdgeBackendService = "branches", "inner-proxy"
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
			defer server.Close()
			previous := http.DefaultClient
			http.DefaultClient = server.Client()
			t.Cleanup(func() { http.DefaultClient = previous })
			cfg.Registry = strings.TrimPrefix(server.URL, "https://")
			b, _ := json.Marshal(cfg)
			if err := os.WriteFile("config.json", b, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("metadata.json", []byte(`{"name":"api","kind":"backend","containerPath":"/app/api","imageName":"api","pushTarget":"//:push","buildTarget":"//:api","publicPath":"/","port":8000,"readinessPath":"/readyz"}`), 0600); err != nil {
				t.Fatal(err)
			}
			overlay := naming.Resource("api", naming.RouteKey("alice", "feature/hooks")) + ".ns.svc.cluster.local"
			previousGateway := gateway
			gateway = testWaiter(gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Dev-Backend", overlay) }))
			t.Cleanup(func() { gateway = previousGateway })
			r := &certificateRunner{lifecycleRunner: base, replaceMarker: tc.replaceMarker, failRecord: tc.failRecord}
			var output bytes.Buffer
			err := run(context.Background(), []string{"up", "--config", "config.json", "--owner", "alice", "--no-watch"}, &output, &output, r)
			if tc.failRecord {
				if err == nil || !strings.Contains(err.Error(), "save teardown failed") || slices.Contains(base.events, "create:Certificate") {
					t.Fatalf("expected no TLS before teardown is recorded: err=%v events=%v", err, base.events)
				}
				return
			}
			if tc.replaceMarker {
				if err == nil || !strings.Contains(err.Error(), "lifecycle changed") || slices.Contains(base.events, "create:ListenerSet") {
					t.Fatalf("branch reused another lifecycle: err=%v events=%v", err, base.events)
				}
				return
			}
			if err != nil {
				t.Fatalf("startup failed: %v %s", err, &output)
			}
			if !r.created || !r.ready || strings.Contains(output.String(), "warning: branch certificate") {
				t.Fatalf("certificate startup: created=%t ready=%t output=%s", r.created, r.ready, &output)
			}
			if mode == config.HostTLSListenerSet {
				last := -1
				for _, event := range []string{"create:Certificate", "push", "overlay", "create:ListenerSet", "certificate-ready"} {
					i := eventIndex(base.events, event)
					if i <= last {
						t.Fatalf("missing or out of order %s in %v", event, base.events)
					}
					last = i
				}
				if slices.Contains(base.events, "replace:Certificate") {
					t.Fatalf("rewrote pending certificate: %v", base.events)
				}
			}
			for _, raw := range base.objects {
				var object struct {
					Metadata struct{ Annotations map[string]string }
				}
				if err := json.Unmarshal(raw, &object); err != nil {
					t.Fatal(err)
				}
				if got := object.Metadata.Annotations["dev-cli.io/cli-version"]; got != "" && got != version {
					t.Fatalf("provenance version %q differs from CLI %q", got, version)
				}
			}
		})
	}
}
