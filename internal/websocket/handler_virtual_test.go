package websocket

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"sfu-v2/internal/audiotransport"
	"sfu-v2/internal/config"
	"sfu-v2/internal/room"
	"sfu-v2/pkg/types"
)

// Only the room's own server can add a member it speaks for, and they go when its connection does.
func TestVirtualVoiceAnswersOnlyToTheRoomsServer(t *testing.T) {
	rooms := room.NewManager(false)
	if err := rooms.RegisterServer("srv-a", "secret-a", "srv-a_room"); err != nil {
		t.Fatalf("register: %v", err)
	}
	audio := audiotransport.New(0, nil)
	h := &Handler{config: &config.Config{}, roomManager: rooms, audio: audio}
	set := &virtualSet{}
	join := func(password string) {
		data, _ := json.Marshal(types.VirtualVoiceData{RoomID: "srv-a_room", UserID: "discord:7", ServerID: "srv-a", ServerPassword: password})
		if err := h.handleVirtualJoin(nil, set, string(data)); err != nil {
			t.Fatalf("handleVirtualJoin: %v", err)
		}
	}

	join("wrong")
	if len(audio.Senders("srv-a_room")) != 0 {
		t.Fatal("a server without the room's credentials added a member")
	}

	join("secret-a")
	if _, ok := audio.Senders("srv-a_room")["virtual:discord:7"]; !ok {
		t.Fatal("the room's server couldn't add a member")
	}
	if user, ok := h.live.userOf("virtual:discord:7"); !ok || user != "discord:7" {
		t.Fatalf("the sender map won't name the member: %q %v", user, ok)
	}

	h.handleVirtualFrame(set, frame(frameToRoom, "virtual:discord:7", []byte{1, 0, 0, 0, 0, 0, 0, 0, 9}))
	h.handleVirtualFrame(set, []byte{frameToRoom, 200, 1})

	h.leaveAllVirtual(set)
	if len(audio.Senders("srv-a_room")) != 0 {
		t.Fatal("the member stayed after the server's connection went")
	}
	if _, ok := h.live.userOf("virtual:discord:7"); ok {
		t.Fatal("the member stayed in the sender map")
	}
}

// A server connection that closes after its replacement re-added the member leaves the name in place.
func TestAStaleServerConnectionKeepsItsSuccessorsName(t *testing.T) {
	rooms := room.NewManager(false)
	if err := rooms.RegisterServer("srv-a", "secret-a", "srv-a_room"); err != nil {
		t.Fatalf("register: %v", err)
	}
	audio := audiotransport.New(0, nil)
	h := &Handler{config: &config.Config{}, roomManager: rooms, audio: audio}
	data, _ := json.Marshal(types.VirtualVoiceData{RoomID: "srv-a_room", UserID: "discord:7", ServerID: "srv-a", ServerPassword: "secret-a"})
	stale, fresh := &virtualSet{}, &virtualSet{}
	for _, set := range []*virtualSet{stale, fresh} {
		if err := h.handleVirtualJoin(nil, set, string(data)); err != nil {
			t.Fatalf("handleVirtualJoin: %v", err)
		}
	}

	h.leaveAllVirtual(stale)
	if _, ok := audio.Senders("srv-a_room")["virtual:discord:7"]; !ok {
		t.Fatal("the stale connection took the new member out of the room")
	}
	if user, ok := h.live.userOf("virtual:discord:7"); !ok || user != "discord:7" {
		t.Fatal("the stale connection took the new member's name")
	}

	h.leaveAllVirtual(fresh)
	if _, ok := h.live.userOf("virtual:discord:7"); ok {
		t.Fatal("the name stayed after the last connection went")
	}
}

// A join on another server connection waits until a leave has checked and dropped the name.
func TestAVirtualJoinWaitsForAnotherConnectionsLeave(t *testing.T) {
	rooms := room.NewManager(false)
	if err := rooms.RegisterServer("srv-a", "secret-a", "srv-a_room"); err != nil {
		t.Fatalf("register: %v", err)
	}
	audio := audiotransport.New(0, nil)
	h := &Handler{config: &config.Config{}, roomManager: rooms, audio: audio}
	data, _ := json.Marshal(types.VirtualVoiceData{RoomID: "srv-a_room", UserID: "discord:7", ServerID: "srv-a", ServerPassword: "secret-a"})
	stale, fresh := &virtualSet{}, &virtualSet{}
	if err := h.handleVirtualJoin(nil, stale, string(data)); err != nil {
		t.Fatalf("handleVirtualJoin: %v", err)
	}
	var armed, early atomic.Bool
	joined := make(chan struct{})
	audio.OnSenders(func(string, map[string]uint32) {
		if !armed.CompareAndSwap(true, false) {
			return
		}
		// The other connection's join starts between the leave's hub leave and its name check.
		go func() {
			_ = h.handleVirtualJoin(nil, fresh, string(data))
			close(joined)
		}()
		select {
		case <-joined:
			early.Store(true)
		case <-time.After(300 * time.Millisecond):
		}
	})
	armed.Store(true)
	h.leaveAllVirtual(stale)
	if early.Load() {
		t.Fatal("the join ran inside the leave's check")
	}
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("the join never finished")
	}
	if _, ok := audio.Senders("srv-a_room")["virtual:discord:7"]; !ok {
		t.Fatal("the joining connection's member is not in the room")
	}
	if user, ok := h.live.userOf("virtual:discord:7"); !ok || user != "discord:7" {
		t.Fatal("the leave took the joining connection's name")
	}
}
