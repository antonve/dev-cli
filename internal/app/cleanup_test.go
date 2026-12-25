package app

import (
	"strings"
	"testing"
	"time"
)

// expiredRoutes leaves an expired route of alice, whose teardown fails, sorted before an expired route of bob.
func expiredRoutes(t *testing.T) (r *headlessRunner, alice, bob string) {
	t.Helper()
	r, _ = headlessFixture(t)
	alice, bob = upToOverlay(t, r, "alice"), upToOverlay(t, r, "bob")
	expire(t, r, alice)
	expire(t, r, bob)
	r.failTask, r.failOwner, r.events = "after", "alice", nil
	return r, alice, bob
}

func TestCleanupTriesEveryExpiredRoute(t *testing.T) {
	for name, args := range map[string][]string{
		"checkout": {"cleanup", "--config", "config.json", "--owner", "carol"},
		"headless": {"cleanup", "--headless", "--namespace", "ns"},
	} {
		t.Run(name, func(t *testing.T) {
			r, alice, bob := expiredRoutes(t)
			out, err := headless(r, args...)
			if err == nil || !strings.Contains(err.Error(), alice) {
				t.Fatalf("error does not name the failed route %s: %v", alice, err)
			}
			if len(r.objects[markerKey(alice)]) == 0 {
				t.Fatal("failed teardown lost its marker")
			}
			if len(r.objects[markerKey(bob)]) > 0 || !strings.Contains(out, "removed 1 expired route(s)") {
				t.Fatalf("route after the failed one was not removed: %s %v", out, r.events)
			}
		})
	}
}

func TestUpContinuesPastAnotherRoutesFailedTeardown(t *testing.T) {
	r, alice, bob := expiredRoutes(t)
	out, err := headless(r, "up", "--config", "config.json", "--owner", "carol", "--no-watch")
	if err == nil || err.Error() != "overlay boundary" {
		t.Fatalf("up did not reach its own overlay: %v\n%s", err, out)
	}
	if !strings.Contains(out, "warning") || !strings.Contains(out, alice) {
		t.Fatalf("no warning names the failed route: %s", out)
	}
	if len(r.objects[markerKey(bob)]) > 0 {
		t.Fatal("route after the failed one was not removed")
	}
}

func TestUpContinuesPastAnotherRoutesInvalidMarker(t *testing.T) {
	r, alice, _ := expiredRoutes(t)
	editMarker(t, r, alice, func(o map[string]any) { o["data"].(map[string]any)["hooks.json"] = "{" })
	if out, err := headless(r, "up", "--config", "config.json", "--owner", "carol", "--no-watch"); err == nil || err.Error() != "overlay boundary" {
		t.Fatalf("up did not reach its own overlay: %v\n%s", err, out)
	}
}

func TestUpStopsWhenItsOwnExpiredRouteFailsTeardown(t *testing.T) {
	r, alice, _ := expiredRoutes(t)
	if _, err := headless(r, "up", "--config", "config.json", "--owner", "alice", "--no-watch"); err == nil || !strings.Contains(err.Error(), alice) {
		t.Fatalf("up went on over its own failed teardown: %v", err)
	}
	if eventIndex(r.events, "overlay") >= 0 {
		t.Fatalf("up deployed over its own failed teardown: %v", r.events)
	}
}

// A route renewed while an earlier one was failing its teardown is live again.
func TestCleanupKeepsARouteRenewedMeanwhile(t *testing.T) {
	for name, args := range map[string][]string{
		"checkout": {"cleanup", "--config", "config.json", "--owner", "carol"},
		"headless": {"cleanup", "--headless", "--namespace", "ns"},
		"up":       {"up", "--config", "config.json", "--owner", "carol", "--no-watch"},
	} {
		t.Run(name, func(t *testing.T) {
			r, alice, bob := expiredRoutes(t)
			r.onFail = func() {
				editMarker(t, r, bob, func(o map[string]any) {
					o["metadata"].(map[string]any)["annotations"].(map[string]any)["dev-cli.io/expires-at"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				})
			}
			if out, err := headless(r, args...); !strings.Contains(out+err.Error(), alice) {
				t.Fatalf("the failing route was not tried: %v\n%s", err, out)
			}
			if len(r.objects[markerKey(bob)]) == 0 {
				t.Fatalf("renewed route was torn down: %v", r.events)
			}
		})
	}
}
