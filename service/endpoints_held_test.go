package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
)

// A preferred_by rule keeps the endpoint object the core resolved when it
// started. If an edit puts a new endpoint under that tag while the core runs,
// the rule is left asking the old, closed one, and a closed endpoint prefers
// no destination: the rule no longer matches and its traffic is handled by the
// rules below it. A core that keeps running must never be left like that, so
// such an edit is stored and the core started again with it.
func TestEditOfEndpointHeldByRouteRestartsCore(t *testing.T) {
	s := lifecycleService(t)
	t.Cleanup(func() { _ = s.StopCore() })
	setFullConfig(t, `{"log":{"level":"error"},"route":{"rules":[
		{"preferred_by":["exit"],"outbound":"exit"}
	]}}`)
	const key = "YAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk="
	endpoint := func(id uint, tag string, mtu int, privateKey string) json.RawMessage {
		data, _ := json.Marshal(map[string]any{
			"id": id, "type": "wireguard", "tag": tag, "mtu": mtu,
			"address": []string{"172.16.0.2/32"}, "private_key": privateKey,
			"peers": []map[string]any{{
				"address": "127.0.0.1", "port": 2408, "public_key": key,
				"allowed_ips": []string{"0.0.0.0/0"},
			}},
		})
		return data
	}
	save := func(act string, data json.RawMessage) error {
		_, err := s.Save("endpoints", act, data, "", "admin", "", "")
		return err
	}
	// No core runs yet: the first save starts it, and the route needs exit
	for _, tag := range []string{"exit", "other"} {
		if err := save("new", endpoint(0, tag, 1420, key)); err != nil {
			t.Fatalf("new endpoint %s: %v", tag, err)
		}
	}
	box := corePtr.GetInstance()
	if box == nil {
		t.Fatal("the core did not start")
	}
	exit, _ := box.Endpoint().Get("exit")
	other, _ := box.Endpoint().Get("other")
	if exit == nil || other == nil {
		t.Fatal("the core has not got the endpoints")
	}
	inCore := func(box *core.Box, tag string) any {
		endpoint, _ := box.Endpoint().Get(tag)
		return endpoint
	}

	// The route does not hold other, so its edit stays a hot replacement
	if err := save("edit", endpoint(2, "other", 1400, key)); err != nil {
		t.Fatalf("edit of other: %v", err)
	}
	if corePtr.GetInstance() != box {
		t.Fatal("the core was restarted for an endpoint the route does not hold")
	}
	if inCore(box, "other") == any(other) {
		t.Error("the edit of other was not applied to the running core")
	}

	// What the core cannot build is refused as before, with nothing changed
	if err := save("edit", endpoint(1, "exit", 1400, "not-a-key")); err == nil {
		t.Error("an endpoint with an invalid key was saved")
	}
	if corePtr.GetInstance() != box || inCore(box, "exit") != any(exit) {
		t.Fatal("a refused edit took the held endpoint out of the running core")
	}

	if err := save("edit", endpoint(1, "exit", 1400, key)); err != nil {
		t.Fatalf("edit of exit: %v", err)
	}
	if inCore(box, "exit") != any(exit) {
		t.Fatal("the held endpoint was replaced in the running core")
	}
	// A WireGuard stack takes seconds to start under the race detector
	deadline := time.Now().Add(40 * time.Second)
	for corePtr.GetInstance() == box || corePtr.GetInstance() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the core was not restarted after the edit of the held endpoint")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The restart holds this lock until it is through: wait for it
	lifecycleMu.Lock()
	lifecycleMu.Unlock()
	if inCore(corePtr.GetInstance(), "exit") == nil {
		t.Error("the restarted core has not got the endpoint")
	}
}
