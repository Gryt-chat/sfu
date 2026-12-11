package audiotransport

import (
	"encoding/binary"
	"sync"
	"time"

	"sfu-v2/internal/metrics"
)

// datagramSender is what a member's session can do; a WebTransport session's stream in production,
// a fake in tests.
type datagramSender interface {
	SendDatagram([]byte) error
}

type member struct {
	id     uint32
	peerID string
	roomID string
	out    datagramSender
	close  func()
	rate   bucket
	// controls is a viewer's own budget for requests, apart from what it sends.
	controls bucket
	// pings and pongs are the voice engine's round-trip probes, each on a budget of its own apart from audio.
	pings, pongs bucket
	// resendCredit is the bytes of resends this viewer may still get: what it was sent, up to resendCreditMax.
	resendCredit int
	// video is a video sender's kept pieces, made on its first piece or first request about it.
	video *videoMember
	// wants is the top temporal layer this viewer takes, by sender id and track. No entry means all of them.
	wants map[uint32]map[uint8]uint8
	// virtual is a member the Gryt server speaks for; virtual members don't hear each other, or a bridge would echo.
	virtual bool
}

// hub fans audio out to everyone else in a room. The sender id it puts in front comes from the
// member, which came from a redeemed ticket: never from the packet.
type hub struct {
	kind   kind
	mu     sync.Mutex
	rooms  map[string]map[string]*member
	nextID uint32
	// changed is told a room's member list moved, outside the lock (GRYT-1830).
	changed func(roomID string)
	// allowed gates a member's valid datagram on its live claims; nil lets everyone through.
	allowed func(peerID string, b []byte) bool
	// withheld is whether to mustn't get from's media in a room: hidden, or deafened for audio. Nil withholds nothing.
	withheld func(roomID, to, from string, audio bool) bool
	// Counters, for metrics and tests.
	dropped struct{ malformed, rate, refused uint64 }
}

func newHub() *hub { return &hub{kind: audioKind, rooms: map[string]map[string]*member{}} }

// newVideoHub is the same fan-out for video pieces, with its own sender ids, kept apart from audio's.
func newVideoHub() *hub { return &hub{kind: videoKind, rooms: map[string]map[string]*member{}} }

// join adds a peer's session to its room. A peer already there (a reconnect) has its old session closed.
func (h *hub) join(roomID, peerID string, out datagramSender, close func()) *member {
	h.mu.Lock()
	h.nextID++
	m := &member{id: h.nextID, peerID: peerID, roomID: roomID, out: out, close: close}
	room := h.rooms[roomID]
	if room == nil {
		room = map[string]*member{}
		h.rooms[roomID] = room
	}
	if old := room[peerID]; old != nil && old.close != nil {
		old.close()
	}
	room[peerID] = m
	h.mu.Unlock()
	h.notify(roomID)
	return m
}

// leave removes m, but not a newer session that has replaced it.
func (h *hub) leave(m *member) {
	h.mu.Lock()
	room := h.rooms[m.roomID]
	left := room[m.peerID] == m
	if left {
		delete(room, m.peerID)
		for _, o := range room {
			delete(o.wants, m.id)
		}
	}
	if len(room) == 0 {
		delete(h.rooms, m.roomID)
	}
	h.mu.Unlock()
	if left {
		h.notify(m.roomID)
	}
}

func (h *hub) withholds(to, from *member, audio bool) bool {
	return h.withheld != nil && h.withheld(from.roomID, to.peerID, from.peerID, audio)
}

func (h *hub) notify(roomID string) {
	if h.changed != nil {
		h.changed(roomID)
	}
}

// senders is who sends under which id in a room, by peer.
func (h *hub) senders(roomID string) map[string]uint32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]uint32{}
	for peerID, m := range h.rooms[roomID] {
		out[peerID] = m.id
	}
	return out
}

// drop closes a peer's session when it leaves voice over the WebSocket.
func (h *hub) drop(peerID string) {
	h.mu.Lock()
	var found []*member
	for _, room := range h.rooms {
		if m := room[peerID]; m != nil {
			found = append(found, m)
		}
	}
	h.mu.Unlock()
	for _, m := range found {
		if m.close != nil {
			m.close()
		}
		h.leave(m)
	}
}

// forward sends one datagram from m to everyone else in its room, or drops it. The room manager is asked who is
// withheld outside h.mu, so its locks never nest inside the hub's.
func (h *hub) forward(m *member, b []byte, now time.Time) {
	if h.kind.controls && len(b) > 0 && b[0] == controlVersion {
		h.request(m, b, now)
		return
	}
	h.mu.Lock()
	if !h.kind.valid(b) {
		h.dropped.malformed++
		h.mu.Unlock()
		return
	}
	if h.allowed != nil && !m.virtual && !h.allowed(m.peerID, b) {
		h.dropped.refused++
		h.mu.Unlock()
		return
	}
	if !m.allow(h.kind, b, now) {
		h.dropped.rate++
		h.mu.Unlock()
		return
	}
	others := make([]*member, 0, len(h.rooms[m.roomID]))
	for _, o := range h.rooms[m.roomID] {
		if o != m && !(o.virtual && m.virtual) && (!h.kind.controls || o.wantsPiece(m.id, b)) {
			others = append(others, o)
		}
	}
	out := make([]byte, senderBytes+len(b))
	binary.BigEndian.PutUint32(out, m.id)
	copy(out[senderBytes:], b)
	if h.kind.controls {
		if m.video == nil {
			m.video = newVideoMember()
		}
		m.video.keep(pieceOf(b), out)
	}
	h.mu.Unlock()
	audio := !h.kind.controls || b[2]&audioTrack != 0
	kept := others[:0]
	for _, o := range others {
		if !h.withholds(o, m, audio) {
			kept = append(kept, o)
		}
	}
	others = kept
	if h.kind.controls {
		h.mu.Lock()
		for _, o := range others {
			o.resendCredit = min(o.resendCredit+len(out), resendCreditMax)
		}
		h.mu.Unlock()
	}
	bytes := metrics.ForRoom(m.roomID)
	bytes.In.Add(float64(len(b)))
	bytes.Out.Add(float64(len(out) * len(others)))
	for _, o := range others {
		// A full or closed session loses this packet; neither audio nor video waits.
		_ = o.out.SendDatagram(out)
	}
}

// request answers a viewer's control datagram about one sender, unless the viewer mustn't get that sender's track.
func (h *hub) request(m *member, b []byte, now time.Time) {
	h.mu.Lock()
	if !m.controls.allowAt(now, controlRatePerSecond, controlRateBurst) {
		h.dropped.rate++
		h.mu.Unlock()
		return
	}
	if !validControl(b) {
		h.dropped.malformed++
		h.mu.Unlock()
		return
	}
	var sender *member
	for _, o := range h.rooms[m.roomID] {
		if o.id == binary.BigEndian.Uint32(b[4:]) && o != m {
			sender = o
		}
	}
	h.mu.Unlock()
	if sender == nil || h.withholds(m, sender, b[2]&audioTrack != 0) {
		return
	}
	h.mu.Lock()
	sends := h.control(m, sender, b, now)
	h.mu.Unlock()
	for _, send := range sends {
		send()
	}
}
