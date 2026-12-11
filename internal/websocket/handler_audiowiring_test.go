package websocket

import (
	"errors"
	"testing"
	"time"

	gorilla "github.com/gorilla/websocket"

	"sfu-v2/internal/auth"
	"sfu-v2/internal/room"
)

type wiredTransport struct {
	AudioTransport
	share    func(peerID, capability string) bool
	withhold func(roomID, to, from string, audio bool) bool
	spent    func(peerID string)
}

func (w *wiredTransport) OnSenders(func(string, map[string]uint32))           {}
func (w *wiredTransport) MaySpeak(func(string) bool)                          {}
func (w *wiredTransport) MayShare(fn func(string, string) bool)               { w.share = fn }
func (w *wiredTransport) Withhold(fn func(string, string, string, bool) bool) { w.withhold = fn }
func (w *wiredTransport) OnSpent(fn func(string))                             { w.spent = fn }

// GRYT-2691: the own transport gets the video gate, the deafen and block lookup, and a way to make a peer rejoin.
func TestSetAudioTransportWiresTheGatesAndTheHangUp(t *testing.T) {
	h := &Handler{roomManager: room.NewManager(false)}
	w := &wiredTransport{}
	h.SetAudioTransport(w)
	if w.share == nil || w.withhold == nil || w.spent == nil {
		t.Fatalf("not wired: share %v, withhold %v, spent %v", w.share != nil, w.withhold != nil, w.spent != nil)
	}
	h.live.add("c-1", "room-1", "user-1", auth.NewLive(claimsOf(auth.CapVideoChecked, auth.CapShareScreen)))
	if w.share("c-1", auth.CapShareVideo) || !w.share("c-1", auth.CapShareScreen) {
		t.Fatal("MayShare isn't asking the live claims")
	}

	server, client := newTestSocketPair(t)
	h.conns.Store("c-1", server)
	w.spent("c-1")
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := client.ReadMessage()
	var closed *gorilla.CloseError
	if !errors.As(err, &closed) || closed.Code != gorilla.CloseServiceRestart {
		t.Fatalf("a spent session closed the socket with %v, want 1012", err)
	}
}
