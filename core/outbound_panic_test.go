package core

import (
	"strings"
	"testing"
)

// A REALITY short id of nine bytes makes sing-box panic: it decodes the value
// into an eight-byte array before it looks at the length. Nothing recovers a
// panic at service start, so one stored node like this took s-ui down on every
// start. Building such an outbound has to fail with an error that names it,
// both when the core starts and when the outbound is added to a running core.
func TestOutboundConstructorPanicIsAnError(t *testing.T) {
	const outbound = `{"type":"vless","tag":"long-short-id","server":"203.0.113.1","server_port":443,` +
		`"uuid":"2dd61d93-75d8-4da4-ac0e-6aece7eac365","tls":{"enabled":true,"server_name":"example.com",` +
		`"utls":{"enabled":true,"fingerprint":"chrome"},"reality":{"enabled":true,` +
		`"public_key":"CQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","short_id":"0123456789abcdef01"}}}`
	const wantErr = "create outbound[long-short-id]"

	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	err := c.Start([]byte(`{"log":{"level":"error"},"outbounds":[` + outbound + `]}`))
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("start: expected %q, got %v", wantErr, err)
	}
	if c.GetInstance() != nil {
		t.Error("a rejected config left an instance behind")
	}

	if err = c.Start([]byte(emptyCoreConfig)); err != nil {
		t.Fatalf("start: %v", err)
	}
	err = c.AddOutbound([]byte(outbound))
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("hot add: expected %q, got %v", wantErr, err)
	}
	if err = c.AddOutbound([]byte(strings.Replace(outbound, "0123456789abcdef01", "0123456789abcdef", 1))); err != nil {
		t.Fatalf("hot add of the same outbound with an 8-byte short id: %v", err)
	}
}
