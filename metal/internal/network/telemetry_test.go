package network

import (
	"testing"
	"time"
)

func TestMeshPeerSamplesNeedRecentHandshakesOnEveryTunnel(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	peers := []WireGuardPeer{{Node: "recent", PublicKey: "key-1"}, {Node: "one-stale-tunnel", PublicKey: "key-2"}, {Node: "never", PublicKey: "key-3"}, {Node: "only-on-wg0", PublicKey: "key-4"}}
	handshakes := "wg0\tkey-4\t999990\n" +
		"wg1\tkey-1\t999900\nwg1\tkey-2\t999900\nwg1\tkey-3\t0\n" +
		"wg2\tkey-1\t999950\nwg2\tkey-2\t999700\nwg2\tkey-3\t0\n"

	samples := meshPeerSamples(peers, handshakes, "wg0", now)

	want := map[string]float64{"recent": 1, "one-stale-tunnel": 0, "never": 0, "only-on-wg0": 0}
	if len(samples) != len(want) {
		t.Fatalf("got %d samples, want %d", len(samples), len(want))
	}
	for _, sample := range samples {
		if sample.Metric != "metal_network_mesh_peer_connected" || sample.Value != want[sample.Labels["peer"]] {
			t.Errorf("peer %q: got %s = %v, want %v", sample.Labels["peer"], sample.Metric, sample.Value, want[sample.Labels["peer"]])
		}
	}
}
