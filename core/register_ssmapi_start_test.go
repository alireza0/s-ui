package core

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badjson"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/service"
)

type testSSMInbound struct {
	adapter.Inbound
	tracker adapter.SSMTracker
	users   []string
}

func (i *testSSMInbound) Type() string                                 { return C.TypeShadowsocks }
func (i *testSSMInbound) Tag() string                                  { return "ss" }
func (i *testSSMInbound) SetTracker(tracker adapter.SSMTracker)        { i.tracker = tracker }
func (i *testSSMInbound) UpdateUsers(users []string, _ []string) error { i.users = users; return nil }

type testSSMInbounds struct {
	adapter.InboundManager
	inbound adapter.Inbound
}

func (m testSSMInbounds) Get(tag string) (adapter.Inbound, bool) {
	return m.inbound, tag == m.inbound.Tag()
}

// Services are added to a core that is running, and the add may be refused.
// An SSM API service that was turned down, whether for a tag that exists
// (built, never started) or as here for a port in use (start fails), used to
// leave its tracker on the inbound and the users of its cache file in it. The
// SSM API that was serving the inbound then counted no traffic any more and
// had lost its users.
func TestSSMAPITakesInboundOnlyWhenStarted(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache.json")
	err := os.WriteFile(cache, []byte(`{"endpoints":{"/":{"users":{"bob":"cHNr"}}}}`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	inbound := new(testSSMInbound)
	logger := log.NewNOPFactory().Logger()
	ctx := service.ContextWith[adapter.InboundManager](service.ContextWithDefaultRegistry(context.Background()), testSSMInbounds{inbound: inbound})
	start := func(port int) (*adapter.Scope, error) {
		listen := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
		options := option.SSMAPIServiceOptions{
			ListenOptions: option.ListenOptions{Listen: &listen, ListenPort: uint16(port)},
			Servers:       new(badjson.TypedMap[string, string]),
			CachePath:     cache,
		}
		options.Servers.Put("/", "ss")
		ssmService, err := ServiceRegistry().Create(ctx, logger, "ssm", C.TypeSSMAPI, &options)
		if err != nil {
			t.Fatal(err)
		}
		// A service whose tag is a duplicate gets this far and no further.
		if inbound.tracker != nil || inbound.users != nil {
			t.Fatalf("a service that was only built set tracker %v and users %v", inbound.tracker, inbound.users)
		}
		scope := adapter.NewScope(ctx, logger)
		return scope, scope.Start("ssm", ssmService, adapter.StartStateStart)
	}

	scope, err := start(taken.Addr().(*net.TCPAddr).Port)
	_ = scope.Close()
	if err == nil {
		t.Fatal("started on a port that is taken")
	}
	if inbound.tracker != nil || inbound.users != nil {
		t.Fatalf("a service that did not start set tracker %v and users %v", inbound.tracker, inbound.users)
	}

	scope, err = start(freePort(t))
	defer scope.Close()
	if err != nil {
		t.Fatal(err)
	}
	if inbound.tracker == nil || len(inbound.users) != 1 || inbound.users[0] != "bob" {
		t.Fatalf("the started service set tracker %v and users %v", inbound.tracker, inbound.users)
	}
	if _, own := service.FromContext[adapter.InboundManager](ctx).(testSSMInbounds); !own {
		t.Fatal("the inbound manager of the box was replaced")
	}
}
