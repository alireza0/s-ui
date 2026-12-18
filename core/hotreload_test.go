package core

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

func portBound(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprint("127.0.0.1:", port))
	if err != nil {
		return true
	}
	l.Close()
	return false
}

// sing-box v1.14.3 dropped hot add and remove from its managers; the panel
// edits a running core, so core/manager keeps both. An inbound added to a
// running box must listen, and removing it must free the port for the next.
func TestHotInboundAddRemove(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}

	port := freePort(t)
	inbound := []byte(fmt.Sprintf(`{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}`, port))
	for i := 0; i < 3; i++ {
		if err := c.AddInbound(inbound); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
		if !portBound(port) {
			t.Fatalf("add %d: inbound is not listening", i)
		}
		if err := c.AddInbound(inbound); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("add %d: duplicate tag accepted: %v", i, err)
		}
		if err := c.RemoveInbound("in"); err != nil {
			t.Fatalf("remove %d: %v", i, err)
		}
		if portBound(port) {
			t.Fatalf("remove %d: port still bound", i)
		}
	}
	if err := c.RemoveInbound("in"); err == nil {
		t.Error("removing a missing inbound succeeded")
	}
}

// An inbound present at boot is closed by Remove the same way as a hot one,
// and Stop afterwards must not close it a second time.
func TestBootInboundRemoveThenStop(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	config := fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}]}`, port)
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !portBound(port) {
		t.Fatal("boot inbound is not listening")
	}
	if err := c.RemoveInbound("in"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if portBound(port) {
		t.Fatal("port still bound after remove")
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

// An outbound another one dials through cannot be removed; once the dependent
// is gone it can, and the tag is free to be added again.
func TestHotOutboundDependency(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	base := []byte(`{"type":"direct","tag":"base"}`)
	if err := c.AddOutbound(base); err != nil {
		t.Fatalf("add base: %v", err)
	}
	if err := c.AddOutbound([]byte(`{"type":"selector","tag":"sel","outbounds":["base"]}`)); err != nil {
		t.Fatalf("add selector: %v", err)
	}
	if err := c.AddOutbound([]byte(`{"type":"socks","tag":"via","server":"127.0.0.1","server_port":1,"detour":"base"}`)); err != nil {
		t.Fatalf("add detour: %v", err)
	}
	if err := c.RemoveOutbound("base"); err == nil || !strings.Contains(err.Error(), "depended by") {
		t.Fatalf("removed an outbound still depended on: %v", err)
	}
	if err := c.RemoveOutbound("via"); err != nil {
		t.Fatalf("remove detour: %v", err)
	}
	if err := c.RemoveOutbound("sel"); err != nil {
		t.Fatalf("remove selector: %v", err)
	}
	if err := c.RemoveOutbound("base"); err != nil {
		t.Fatalf("remove base: %v", err)
	}
	if err := c.AddOutbound(base); err != nil {
		t.Fatalf("re-add base: %v", err)
	}
}

// An edit replaces an outbound in the running core. When the core refuses the
// new one, the old one must stay where it was: it used to be removed first,
// which gave the default to the first outbound in the list, "direct" on a
// normal install, until the next restart.
func TestHotOutboundReplace(t *testing.T) {
	defaultTag := func(c *Core) string {
		return c.GetInstance().Outbound().Default().Tag()
	}
	tags := func(c *Core) string {
		var tags []string
		for _, it := range c.GetInstance().Outbound().Outbounds() {
			tags = append(tags, it.Type()+":"+it.Tag())
		}
		return strings.Join(tags, " ")
	}
	const refused = `{"type":"http","tag":"exit","server":"127.0.0.1","server_port":1,"tls":{"enabled":true,"certificate_path":"/nonexistent/exit.crt"}}`
	const outbounds = `"outbounds":[{"type":"direct","tag":"direct"},{"type":"http","tag":"exit","server":"127.0.0.1","server_port":1}]`

	t.Run("configured default", func(t *testing.T) {
		c := NewCore()
		t.Cleanup(func() { _ = c.Stop() })
		if err := c.Start([]byte(`{"log":{"level":"error"},` + outbounds + `,"route":{"final":"exit"}}`)); err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := c.ReplaceOutbound("exit", []byte(refused)); err == nil {
			t.Fatal("an outbound with a missing certificate file was accepted")
		}
		if got := defaultTag(c); got != "exit" {
			t.Fatalf("default outbound after a refused replace = %q, want exit", got)
		}
		// A selector looks its members up when it starts, so this one is
		// built and then refused on start
		if err := c.ReplaceOutbound("exit", []byte(`{"type":"selector","tag":"exit","outbounds":["missing"]}`)); err == nil {
			t.Fatal("a selector of a missing outbound was accepted")
		}
		if got := defaultTag(c); got != "exit" {
			t.Fatalf("default outbound after a replace refused on start = %q, want exit", got)
		}
		if got := tags(c); got != "direct:direct http:exit" {
			t.Fatalf("outbounds after refused replaces = %q", got)
		}
		if err := c.ReplaceOutbound("exit", []byte(`{"type":"socks","tag":"exit","server":"127.0.0.1","server_port":1}`)); err != nil {
			t.Fatalf("replace: %v", err)
		}
		if got := tags(c); got != "direct:direct socks:exit" {
			t.Fatalf("outbounds after replace = %q", got)
		}
		if got := defaultTag(c); got != "exit" {
			t.Fatalf("default outbound after replace = %q, want exit", got)
		}
	})

	// With no route.final the first outbound is the default. An edit keeps
	// it first, which is where a restart would find it.
	t.Run("first is default", func(t *testing.T) {
		c := NewCore()
		t.Cleanup(func() { _ = c.Stop() })
		if err := c.Start([]byte(`{"log":{"level":"error"},"outbounds":[{"type":"http","tag":"exit","server":"127.0.0.1","server_port":1},{"type":"direct","tag":"direct"}]}`)); err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := c.ReplaceOutbound("exit", []byte(refused)); err == nil {
			t.Fatal("an outbound with a missing certificate file was accepted")
		}
		if got := defaultTag(c); got != "exit" {
			t.Fatalf("default outbound after a refused replace = %q, want exit", got)
		}
		if err := c.ReplaceOutbound("exit", []byte(`{"type":"socks","tag":"exit2","server":"127.0.0.1","server_port":1}`)); err != nil {
			t.Fatalf("replace: %v", err)
		}
		if got := tags(c); got != "socks:exit2 direct:direct" {
			t.Fatalf("outbounds after replace = %q", got)
		}
		if got := defaultTag(c); got != "exit2" {
			t.Fatalf("default outbound after replace = %q, want exit2", got)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		c := NewCore()
		t.Cleanup(func() { _ = c.Stop() })
		if err := c.Start([]byte(`{"log":{"level":"error"},` + outbounds + `}`)); err != nil {
			t.Fatalf("start: %v", err)
		}
		exit2 := []byte(`{"type":"socks","tag":"exit2","server":"127.0.0.1","server_port":1}`)
		if err := c.ReplaceOutbound("missing", exit2); err != os.ErrInvalid {
			t.Fatalf("replace of a missing outbound: %v, want os.ErrInvalid", err)
		}
		if err := c.ReplaceOutbound("exit", []byte(`{"type":"socks","tag":"direct","server":"127.0.0.1","server_port":1}`)); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("replace took a tag in use: %v", err)
		}
		// On start the member would resolve to the very outbound that is
		// being replaced
		for _, tag := range []string{"exit", "exit2"} {
			self := []byte(`{"type":"selector","tag":"` + tag + `","outbounds":["exit"]}`)
			if err := c.ReplaceOutbound("exit", self); err == nil || !strings.Contains(err.Error(), "depends on") {
				t.Fatalf("replaced an outbound by one that dials through it: %v", err)
			}
		}
		if err := c.AddOutbound([]byte(`{"type":"selector","tag":"sel","outbounds":["exit"]}`)); err != nil {
			t.Fatalf("add selector: %v", err)
		}
		if err := c.ReplaceOutbound("exit", exit2); err == nil || !strings.Contains(err.Error(), "depended by") {
			t.Fatalf("replaced an outbound still depended on: %v", err)
		}
		if got := tags(c); got != "direct:direct http:exit selector:sel" {
			t.Fatalf("outbounds after refused replaces = %q", got)
		}
	})
}

// Starting the core sorts outbounds and endpoints by their dependencies and
// fails on one that is missing or circular. Adding to a running core must fail
// the same way: a dial through an outbound whose detour is itself recurses
// until the process dies, and neither kind lets the core start afterwards.
func TestHotOutboundDependencyLint(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	socks := func(tag string, detour string) []byte {
		return []byte(`{"type":"socks","tag":"` + tag + `","server":"127.0.0.1","server_port":1,"detour":"` + detour + `"}`)
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", what, err, want)
		}
	}

	refused("add through itself", c.AddOutbound(socks("loop", "loop")), "circular outbound dependency: loop -> loop")
	refused("add through a missing outbound", c.AddOutbound(socks("via", "missing")), "dependency[missing] not found for outbound[via]")
	refused("add a group of itself", c.AddOutbound([]byte(`{"type":"selector","tag":"sel","outbounds":["sel"]}`)), "circular outbound dependency: sel -> sel")
	for _, tag := range []string{"loop", "via", "sel"} {
		if _, loaded := c.GetInstance().Outbound().Outbound(tag); loaded {
			t.Fatalf("the refused outbound %s is in the core", tag)
		}
	}
	if err := c.AddOutbound([]byte(`{"type":"direct","tag":"base"}`)); err != nil {
		t.Fatalf("add base: %v", err)
	}
	if err := c.AddOutbound(socks("via", "base")); err != nil {
		t.Fatalf("add through an outbound: %v", err)
	}
	if err := c.AddOutbound(socks("chain", "via")); err != nil {
		t.Fatalf("add through a chain: %v", err)
	}
}

// Endpoints take part in the same ordering, and an endpoint can be removed
// while outbounds still dial through it, so putting it back with another
// detour can close a circle through outbounds the core already holds.
func TestHotEndpointDependencyLint(t *testing.T) {
	skipUnstartedEndpointInShort(t)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(`{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"},{"type":"direct","tag":"base"}]}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	socks := func(tag string, detour string) []byte {
		return []byte(`{"type":"socks","tag":"` + tag + `","server":"127.0.0.1","server_port":1,"detour":"` + detour + `"}`)
	}
	wireguard := func(tag string, detour string) []byte {
		return []byte(`{"type":"wireguard","tag":"` + tag + `","address":["10.0.0.2/32"],` +
			`"private_key":"8I9OMDoO5jlvbSraQFxIvUAoluHrM8izP+xuBuT9jFg=","peers":[],"detour":"` + detour + `"}`)
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", what, err, want)
		}
	}

	refused("add through itself", c.AddEndpoint(wireguard("wg", "wg")), "circular outbound dependency: wg -> wg")
	refused("add through a missing outbound", c.AddEndpoint(wireguard("wg", "missing")), "dependency[missing] not found for outbound[wg]")
	if err := c.AddEndpoint(wireguard("wg", "base")); err != nil {
		t.Fatalf("add through an outbound: %v", err)
	}
	// Editing an endpoint is a remove followed by an add
	if err := c.AddOutbound(socks("tunneled", "wg")); err != nil {
		t.Fatalf("add through an endpoint: %v", err)
	}
	if err := c.RemoveEndpoint("wg"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	refused("edit into a circle", c.AddEndpoint(wireguard("wg", "tunneled")), "circular outbound dependency: wg -> tunneled -> wg")
	if err := c.AddEndpoint(wireguard("wg", "base")); err != nil {
		t.Fatalf("add again: %v", err)
	}
}

// CheckEndpoint turns down an endpoint that AddEndpoint could not build, and
// whatever it is given, the running core keeps the endpoints it had.
func TestCheckEndpoint(t *testing.T) {
	const key = "YAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk="
	endpoint := func(privateKey string) []byte {
		return []byte(`{"type":"wireguard","tag":"wg","address":["172.16.0.2/32"],"private_key":"` + privateKey + `",
			"peers":[{"address":"127.0.0.1","port":2408,"public_key":"` + key + `","allowed_ips":["0.0.0.0/0"]}]}`)
	}
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(`{"log":{"level":"error"},"endpoints":[` + string(endpoint(key)) + `]}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	running, _ := c.GetInstance().Endpoint().Get("wg")

	if err := c.CheckEndpoint(endpoint(key)); err != nil {
		t.Errorf("a valid endpoint was refused: %v", err)
	}
	if err := c.CheckEndpoint(endpoint("not-a-key")); err == nil {
		t.Error("an endpoint with an invalid key passed")
	}
	if err := c.CheckEndpoint([]byte(`{"type":"wireguard","tag":"wg","mtu":"x"}`)); err == nil {
		t.Error("an endpoint with malformed options passed")
	}
	if current, _ := c.GetInstance().Endpoint().Get("wg"); current != running || len(c.GetInstance().Endpoint().Endpoints()) != 1 {
		t.Error("the check changed the endpoints of the running core")
	}
}

// With no outbound configured, the core starts with a direct one of its own
// that the panel never shows. The first outbound added to the running core has
// to replace it, as a restart would: it used to stay the default, and whatever
// no rule routed left from the panel's host instead of the one listed outbound.
func TestHotOutboundFallback(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	state := func() string {
		manager := c.GetInstance().Outbound()
		var tags []string
		for _, it := range manager.Outbounds() {
			tags = append(tags, it.Type()+":"+it.Tag())
		}
		return strings.Join(tags, " ") + ", default " + manager.Default().Tag()
	}
	expect := func(step string, want string) {
		t.Helper()
		if got := state(); got != want {
			t.Fatalf("%s: outbounds %s, want %s", step, got, want)
		}
	}
	exit := []byte(`{"type":"socks","tag":"exit","server":"127.0.0.1","server_port":1}`)
	expect("start", "direct:direct, default direct")
	if err := c.AddOutbound(exit); err != nil {
		t.Fatalf("add exit: %v", err)
	}
	expect("first outbound", "socks:exit, default exit")
	// The fallback no longer holds its tag, and a later outbound does not
	// take the default
	if err := c.AddOutbound([]byte(`{"type":"http","tag":"direct","server":"127.0.0.1","server_port":1}`)); err != nil {
		t.Fatalf("add an outbound named like the fallback: %v", err)
	}
	expect("second outbound", "socks:exit http:direct, default exit")
	if err := c.RemoveOutbound("exit"); err != nil {
		t.Fatalf("remove exit: %v", err)
	}
	expect("first removed", "http:direct, default direct")
	// Nothing configured is left, so the fallback returns
	if err := c.RemoveOutbound("direct"); err != nil {
		t.Fatalf("remove the last outbound: %v", err)
	}
	expect("none left", "direct:direct, default direct")
	// The fallback itself can not be removed
	if err := c.RemoveOutbound("direct"); err != os.ErrInvalid {
		t.Fatalf("remove the fallback: %v, want os.ErrInvalid", err)
	}
	expect("fallback kept", "direct:direct, default direct")

	// The very first outbound may be named like the fallback, too
	if err := c.AddOutbound([]byte(`{"type":"socks","tag":"direct","server":"127.0.0.1","server_port":1}`)); err != nil {
		t.Fatalf("add a first outbound named like the fallback: %v", err)
	}
	expect("first outbound, named like the fallback", "socks:direct, default direct")
}

// An outbound and an endpoint cannot hold the same tag: a lookup by tag finds
// the outbound first, so an outbound hot-added under an endpoint's tag would
// take over route.final and every rule that names it. The reverse add is
// refused as well, as sing-box does for a whole config with such a pair.
func TestHotOutboundEndpointShareTags(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err := c.Start([]byte(`{"log":{"level":"error"},"route":{"final":"wg"},"endpoints":[` + hotTestEndpoint("wg") + `]}`)); err != nil {
		t.Fatalf("start: %v", err)
	}
	final := c.GetInstance().Outbound().Default()
	if final.Type() != "wireguard" {
		t.Fatalf("route.final is %s[%s]", final.Type(), final.Tag())
	}
	err := c.AddOutbound([]byte(`{"type":"direct","tag":"wg"}`))
	if err == nil || !strings.Contains(err.Error(), "duplicate outbound/endpoint tag") {
		t.Fatalf("an outbound took the tag of an endpoint: %v", err)
	}
	if now := c.GetInstance().Outbound().Default(); now != final {
		t.Fatalf("route.final moved to %s[%s]", now.Type(), now.Tag())
	}
	if err = c.AddOutbound([]byte(`{"type":"direct","tag":"out"}`)); err != nil {
		t.Fatalf("add outbound: %v", err)
	}
	err = c.AddEndpoint([]byte(hotTestEndpoint("out")))
	if err == nil || !strings.Contains(err.Error(), "duplicate outbound/endpoint tag") {
		t.Fatalf("an endpoint took the tag of an outbound: %v", err)
	}
	if err = c.AddEndpoint([]byte(hotTestEndpoint("wg2"))); err != nil {
		t.Fatalf("add endpoint: %v", err)
	}
}

func hotTestEndpoint(tag string) string {
	return `{"type":"wireguard","tag":"` + tag + `","address":["10.0.0.2/32"],` +
		`"private_key":"8I9OMDoO5jlvbSraQFxIvUAoluHrM8izP+xuBuT9jFg=","peers":[]}`
}

// Removing the only outbound of a running core used to leave no default
// outbound at all, and the router, which uses the default unchecked, crashed
// the process on the next connection. The panel reaches that state on every
// edit, since it removes the outbound and adds it again. A default must remain
// and carry traffic, and the outbound added next must take the default back.
func TestHotRemoveLastOutbound(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(target.Close)

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	port := freePort(t)
	only := `{"type":"direct","tag":"only"}`
	config := fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[{"type":"mixed","tag":"in","listen":"127.0.0.1","listen_port":%d}],"outbounds":[%s]}`, port, only)
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start: %v", err)
	}
	box, err := c.running()
	if err != nil {
		t.Fatal(err)
	}
	proxy, _ := url.Parse(fmt.Sprint("http://127.0.0.1:", port))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}}
	get := func(step string) {
		t.Helper()
		resp, err := client.Get(target.URL)
		if err != nil {
			t.Fatalf("%s: request through the proxy: %v", step, err)
		}
		resp.Body.Close()
	}

	for i := 0; i < 2; i++ {
		if tag := box.outbound.Default().Tag(); tag != "only" {
			t.Fatalf("round %d: default outbound is %q", i, tag)
		}
		get(fmt.Sprint("before remove ", i))
		if err := c.RemoveOutbound("only"); err != nil {
			t.Fatalf("remove %d: %v", i, err)
		}
		if box.outbound.Default() == nil {
			t.Fatalf("remove %d: no default outbound left", i)
		}
		// The fallback stands in as the only outbound, as after a start
		// without outbounds, and gives way to the next one added.
		if list := box.outbound.Outbounds(); len(list) != 1 || list[0] != box.outbound.Default() {
			t.Fatalf("remove %d: want the fallback alone in the list, got %d outbounds", i, len(list))
		}
		get(fmt.Sprint("after remove ", i))
		if err := c.AddOutbound([]byte(only)); err != nil {
			t.Fatalf("re-add %d: %v", i, err)
		}
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
}
