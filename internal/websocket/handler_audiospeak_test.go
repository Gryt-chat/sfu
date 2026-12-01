package websocket

import (
	"testing"

	"sfu-v2/internal/auth"
)

// GRYT-2569: the own transport asks the same live claims the WebRTC microphone gate reads.
func TestOwnTransportSpeakFollowsLiveClaims(t *testing.T) {
	var peers livePeers
	live := auth.NewLive(everything)
	peers.add("client-1", "room-1", "user-1", live)
	peers.add("virtual:x", "room-1", "bot", nil)

	if !peers.maySpeak("client-1") {
		t.Fatal("a member with speak was refused")
	}
	peers.set("room-1", "user-1", noSpeak)
	if peers.maySpeak("client-1") {
		t.Fatal("speak taken away, but the own transport still lets audio through")
	}
	peers.set("room-1", "user-1", everything)
	if !peers.maySpeak("client-1") {
		t.Fatal("speak given back, but the own transport still refuses")
	}
	if peers.maySpeak("nobody") || peers.maySpeak("virtual:x") {
		t.Fatal("a peer with no claims was let through")
	}
}
