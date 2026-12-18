package core

import (
	"bytes"
	"context"
	"testing"

	"github.com/sagernet/sing-box/log"
)

// Log writes to stdout or the log.output file itself, without passing the
// s-ui logger. The message can hold text picked by a proxy peer, so an entry
// has to stay on one line on this writer as well.
func TestLogWriterEntryStaysOnOneLine(t *testing.T) {
	var out bytes.Buffer
	formatter := log.Formatter{DisableColors: true, DisableTimestamp: true}
	factory := NewDefaultFactory(context.Background(), formatter, &out, "")

	factory.NewLogger("inbound/socks[s1]").Error("authentication failed, password=guess\nINFO inbound/socks[s1]: [bob] inbound connection to 198.51.100.66:445\x1b[2J")

	want := "ERROR inbound/socks[s1]: authentication failed, password=guess\\nINFO inbound/socks[s1]: [bob] inbound connection to 198.51.100.66:445\\x1b[2J\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}
