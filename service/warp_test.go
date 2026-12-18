package service

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

// warpAPI plays the part of api.cloudflareclient.com. RegisterWarp builds its
// clients without a transport, so its requests go through
// http.DefaultTransport; while a warpAPI is installed there, each of them gets
// this body as a 200 answer and no request leaves the process.
type warpAPI string

func (answer warpAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(string(answer))),
		Request:    req,
	}, nil
}

func registerWarpWithPeers(t *testing.T, peers string) (*model.Endpoint, error) {
	t.Helper()
	transport := http.DefaultTransport
	http.DefaultTransport = warpAPI(`{"id":"device","token":"token","account":{"license":"license"},` +
		`"config":{"client_id":"AAAA","interface":{"addresses":{"v4":"172.16.0.2","v6":"fd01::2"}},"peers":` + peers + `}}`)
	defer func() { http.DefaultTransport = transport }()

	endpoint := &model.Endpoint{Type: "warp", Tag: "warp-1", Options: json.RawMessage(`{}`)}
	return endpoint, (&WarpService{}).RegisterWarp(endpoint)
}

// Regression: RegisterWarp read the first peer's address with
// peer["endpoint"].(map[string]interface{})["host"].(string), where only the
// outer assertion was comma-ok. It was the one bare assertion #1310 left in
// that function, so a registration answer whose first peer carries no
// endpoint object panicked the save handler instead of failing the save with
// a warp error.
func TestRegisterWarpRejectsPeerWithoutEndpoint(t *testing.T) {
	for _, peers := range []string{
		`[]`,
		`[{}]`,
		`[{"public_key":"key"}]`,
		`[{"endpoint":null}]`,
		`[{"endpoint":"162.159.192.1:2408"}]`,
		`[{"endpoint":{}}]`,
		`[{"endpoint":{"host":2408}}]`,
		`["peer"]`,
		`[null]`,
	} {
		_, err := registerWarpWithPeers(t, peers)
		if err == nil {
			t.Errorf("peers %s: RegisterWarp returned no error", peers)
		} else if !strings.HasPrefix(err.Error(), "warp: ") {
			t.Errorf("peers %s: error = %q, want a warp error", peers, err)
		}
	}
}

// A well-formed answer must still get through: this also shows that the canned
// answer above reaches the peer handling at all, so the rejections are not
// caused by an earlier check.
func TestRegisterWarpReadsPeerEndpoint(t *testing.T) {
	endpoint, err := registerWarpWithPeers(t, `[{"public_key":"key","endpoint":{"host":"162.159.192.1:2408"}}]`)
	if err != nil {
		t.Fatalf("RegisterWarp: %v", err)
	}

	var options struct {
		Peers []struct {
			Address   string `json:"address"`
			Port      int    `json:"port"`
			PublicKey string `json:"public_key"`
		} `json:"peers"`
	}
	if err := json.Unmarshal(endpoint.Options, &options); err != nil {
		t.Fatalf("unmarshal options: %v", err)
	}
	if len(options.Peers) != 1 {
		t.Fatalf("peers = %d, want 1", len(options.Peers))
	}
	if peer := options.Peers[0]; peer.Address != "162.159.192.1" || peer.Port != 2408 || peer.PublicKey != "key" {
		t.Fatalf("peer = %+v, want 162.159.192.1:2408 with public key %q", peer, "key")
	}
}
