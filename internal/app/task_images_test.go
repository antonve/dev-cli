package app

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestUpPublishesSharedTaskImageOncePerInvocation(t *testing.T) {
	r, cfg := headlessFixture(t)
	for i := range cfg.Tasks {
		task := &cfg.Tasks[i]
		task.ImageName, task.PushTarget, task.Container = "hook", "//:push_hook", "hook"
	}
	run := func(wantPushes int) {
		t.Helper()
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("config.json", b, 0600); err != nil {
			t.Fatal(err)
		}
		r.events = nil
		route := upToOverlay(t, r, "alice")
		assertOrder(t, r.events, [2]string{"complete:before", "job:start"}, [2]string{"complete:start", "overlay"})
		pushes := 0
		for _, event := range r.events {
			if event == "push" {
				pushes++
			}
		}
		if pushes != wantPushes {
			t.Errorf("up pushed %d images, want %d: %v", pushes, wantPushes, r.events)
		}
		if out, err := headless(r, "down", "--headless", "--namespace", "ns", "--route", route); err != nil {
			t.Fatalf("headless down: %v\n%s", err, out)
		}
		assertOrder(t, r.events, [2]string{"complete:stop", "job:after"})
	}

	run(2) // one shared hook image and the worker
	image := jobImage(r, "before")
	if !strings.HasPrefix(image, cfg.Registry+"/hook@sha256:") {
		t.Fatalf("before hook has no resolved image: %q", image)
	}
	for _, name := range []string{"start", "stop", "after"} {
		if got := jobImage(r, name); got != image {
			t.Fatalf("%s ran %q, want %q", name, got, image)
		}
	}
	run(2) // a fresh invocation, even at the same revision
	cfg.Tasks[0].ImageName = "other"
	run(3)
	cfg.Tasks[0].ImageName, cfg.Tasks[0].PushTarget = "hook", "//:other_push"
	run(3)
}
