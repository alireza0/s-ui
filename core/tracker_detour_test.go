package core

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// bob is a user of "outer", which detours to "inner"; everyone shares inner's user.
func TestDetouredConnectionIsCountedAndCut(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		if peer, err := echo.Accept(); err == nil {
			_, _ = io.Copy(peer, peer)
			_ = peer.Close()
		}
	}()

	outerPort := freePort(t)
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	if err = c.Start([]byte(fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[
		{"type":"vless","tag":"inner","listen":"127.0.0.1","listen_port":%d,
			"users":[{"name":"shared","uuid":"22222222-2222-2222-2222-222222222222"}]},
		{"type":"vless","tag":"outer","listen":"127.0.0.1","listen_port":%d,"detour":"inner",
			"users":[{"name":"bob","uuid":"11111111-1111-1111-1111-111111111111"}]}]}`, freePort(t), outerPort))); err != nil {
		t.Fatalf("start: %v", err)
	}
	conn, err := net.Dial("tcp", fmt.Sprint("127.0.0.1:", outerPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	// A VLESS request to the echo server for each of the two inbounds, then 5000 bytes.
	var request []byte
	for _, uuidByte := range []byte{0x11, 0x22} {
		request = append(append(request, 0), bytes.Repeat([]byte{uuidByte}, 16)...)
		request = binary.BigEndian.AppendUint16(append(request, 0, 1), uint16(echo.Addr().(*net.TCPAddr).Port))
		request = append(request, 1, 127, 0, 0, 1)
	}
	if _, err = conn.Write(append(request, make([]byte, 5000)...)); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(conn, make([]byte, 2+2+5000)); err != nil {
		t.Fatalf("no echo: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	tracker := c.GetInstance().SessionTracker()
	var charged int64
	for _, stat := range *tracker.GetStats() {
		if stat.Resource == "user" && stat.Tag == "bob" {
			charged += stat.Traffic
		}
	}
	if charged < 10000 || charged > 10100 {
		t.Errorf("bob moved 10000 bytes and was charged %d", charged)
	}
	// What UpdateInboundsUsers does once bob, the only user, is disabled.
	if closed := tracker.CloseByInboundUsers("outer", nil); closed != 1 {
		t.Errorf("expected 1 closed session, got %d", closed)
	}
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err = conn.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("bob's connection is still open: %v", err)
	}
}
