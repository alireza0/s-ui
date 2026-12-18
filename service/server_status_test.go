package service

import (
	"strings"
	"testing"
)

// The figures api/status reports are named in its query string. A name that
// occurs again must cost nothing more: a 1 MB query repeating a single name
// used to occupy a CPU for half a minute, long after the client had left.
func TestGetStatusCollectsEachFigureOnce(t *testing.T) {
	s := &ServerService{}
	status := *s.GetStatus("sys,mem,sys,,nope,mem")
	if len(status) != 2 || status["sys"] == nil || status["mem"] == nil {
		t.Fatalf("GetStatus returned %v, want exactly sys and mem", status)
	}

	once := testing.AllocsPerRun(5, func() { s.GetStatus("sys") })
	repeated := testing.AllocsPerRun(5, func() { s.GetStatus(strings.Repeat("sys,", 200) + strings.Repeat(",", 200)) })
	if repeated > 10*once {
		t.Fatalf("200 x sys made %.0f allocations, one sys makes %.0f: the figure is collected per repetition", repeated, once)
	}
}
