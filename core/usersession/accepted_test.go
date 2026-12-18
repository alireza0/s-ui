package usersession

import (
	"net"
	"testing"
)

func TestAcceptedClosesWhatIsLeft(t *testing.T) {
	var accepted Accepted
	done, doneServer := net.Pipe()
	defer doneServer.Close()
	open, openServer := net.Pipe()
	defer openServer.Close()

	finished, _, _ := accepted.Track(doneServer, nil)
	_, _, ok := accepted.Track(openServer, nil)
	if !ok {
		t.Fatal("refused before Close")
	}
	finished.Close()
	if len(accepted.conns) != 1 {
		t.Fatalf("a closed connection stays on the list: %d left", len(accepted.conns))
	}
	_ = done.Close()

	accepted.Close()
	if _, err := open.Read(make([]byte, 1)); err == nil {
		t.Fatal("the connection left open was not closed")
	}

	late, lateServer := net.Pipe()
	defer late.Close()
	var reason error
	if _, _, ok = accepted.Track(lateServer, func(err error) { reason = err }); ok || reason == nil {
		t.Fatal("a connection accepted after Close was taken")
	}
}

func TestAcceptedHandlerRemoves(t *testing.T) {
	var accepted Accepted
	client, server := net.Pipe()
	defer client.Close()
	calls := 0
	_, onClose, _ := accepted.Track(server, func(error) { calls++ })
	onClose(nil)
	onClose(nil)
	if calls != 1 || len(accepted.conns) != 0 {
		t.Fatalf("handler ran %d times, %d left on the list", calls, len(accepted.conns))
	}
	server.Close()
}
