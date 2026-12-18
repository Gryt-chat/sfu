package audiotransport

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// UDPOffer is the native engine's way in (GRYT-1822): plain UDP, every packet sealed with a key that only the
// signalling WebSocket ever carried. No handshake: a packet that opens with the key is the proof.
type UDPOffer struct {
	Addrs   []string `json:"addrs"`
	Session uint32   `json:"session"`
	Key     string   `json:"key"`
}

// An offered session that never sends a valid packet is forgotten after this, like a ticket.
const udpSessionTTL = 30 * time.Second

// The UDP socket's receive and send buffers: several keyframes' worth of pieces.
const socketBuffer = 8 << 20

type udpSession struct {
	id             uint32
	aead           cipher.AEAD
	peerID, roomID string
	created        time.Time
	in             replay
	conn           *net.UDPConn
	hub            *hub
	header         int
	spent          func(peerID string)

	mu     sync.Mutex
	addr   *net.UDPAddr
	out    uint32
	member *member
	// heard is when addr last sent a genuine packet; past addrTTL it has to answer a challenge again.
	heard time.Time
	// pending is an address the session's newest packet came from, waiting for a pong to one of nonces.
	pending    *net.UDPAddr
	nonces     []uint32
	issued     time.Time
	challenged time.Time
	// guesses spends a token on every pong checked against nonces, so they can't be guessed at the packet rate.
	guesses bucket
}

// SendDatagram seals a forwarded packet (sender id, header, Opus) for this receiver and sends it to the address that
// last answered a challenge, so a phone that changes network is followed. Nothing goes out before one has.
func (s *udpSession) SendDatagram(b []byte) error {
	addr := s.at(time.Now())
	if addr == nil {
		return errors.New("no address yet")
	}
	return s.sendTo(addr, b)
}

func (s *udpSession) at(now time.Time) *net.UDPAddr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.heard) > addrTTL {
		return nil
	}
	return s.addr
}

func (s *udpSession) sendTo(addr *net.UDPAddr, b []byte) error {
	clear := senderBytes + s.header
	if len(b) < clear {
		return errors.New("short datagram")
	}
	s.mu.Lock()
	if s.out == math.MaxUint32 {
		m := s.member
		s.mu.Unlock()
		s.end(m)
		return errors.New("counter spent")
	}
	s.out++
	counter := s.out
	s.mu.Unlock()
	_, err := s.conn.WriteToUDP(seal(s.aead, dirFromSFU, s.id, counter, b[:clear], b[clear:]), addr)
	return err
}

// end drops a session whose counter has run out rather than reuse a nonce, and has its peer join again.
func (s *udpSession) end(m *member) {
	if m != nil {
		m.close()
		s.hub.leave(m)
	}
	if s.spent != nil {
		s.spent(s.peerID)
	}
}

func (s *udpSession) joined() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.member != nil
}

type udpListener struct {
	conn  *net.UDPConn
	hosts []string
	port  int
	hub   *hub
	// video is nil unless the server turned video on.
	video *hub
	spent func(peerID string)

	mu       sync.Mutex
	sessions map[uint32]*udpSession
	// Counters, for metrics and tests.
	dropped struct{ unknown, forged uint64 }
}

// ListenUDP opens the native engine's listener on port next to WebTransport, sharing its rooms. Blocks.
func (s *Server) ListenUDP(port int) error {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		return err
	}
	// A keyframe lands as a few hundred pieces at once while this loop is still writing the last one out.
	// The OS default buffer holds far fewer, and a piece lost here is one no resend can bring back.
	_ = conn.SetReadBuffer(socketBuffer)
	_ = conn.SetWriteBuffer(socketBuffer)
	u := &udpListener{conn: conn, hosts: s.hosts, port: port, hub: s.hub, video: s.video, spent: s.spent, sessions: map[uint32]*udpSession{}}
	s.mu.Lock()
	s.udp = u
	s.mu.Unlock()
	return u.serve()
}

func (u *udpListener) offer(peerID, roomID string, now time.Time) (*UDPOffer, error) {
	return u.offerOn(u.hub, peerID, roomID, now)
}

// offerVideo is a second session for the same peer, on the video hub. Nil when video is off.
func (u *udpListener) offerVideo(peerID, roomID string, now time.Time) (*UDPOffer, error) {
	if u.video == nil {
		return nil, nil
	}
	return u.offerOn(u.video, peerID, roomID, now)
}

func (u *udpListener) offerOn(h *hub, peerID, roomID string, now time.Time) (*UDPOffer, error) {
	key := make([]byte, chacha20poly1305.KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for id, s := range u.sessions {
		if !s.joined() && now.Sub(s.created) > udpSessionTTL {
			delete(u.sessions, id)
		}
	}
	var id uint32
	for id == 0 || u.sessions[id] != nil {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		id = binary.BigEndian.Uint32(b[:])
	}
	u.sessions[id] = &udpSession{id: id, aead: aead, peerID: peerID, roomID: roomID, created: now, conn: u.conn, hub: h, header: h.kind.header, spent: u.spent}
	addrs := make([]string, 0, len(u.hosts))
	for _, h := range u.hosts {
		addrs = append(addrs, net.JoinHostPort(h, strconv.Itoa(u.port)))
	}
	return &UDPOffer{Addrs: addrs, Session: id, Key: base64.StdEncoding.EncodeToString(key)}, nil
}

// forget removes a peer's sessions that never joined; joined ones go with hub.drop.
func (u *udpListener) forget(peerID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for id, s := range u.sessions {
		if s.peerID == peerID && !s.joined() {
			delete(u.sessions, id)
		}
	}
}

func (u *udpListener) serve() error {
	buf := make([]byte, 2048)
	for {
		n, addr, err := u.conn.ReadFromUDP(buf)
		if err != nil {
			return err
		}
		u.receive(buf[:n], addr, time.Now())
	}
}

// receive opens one datagram and forwards it. Nothing is read before the tag holds except the session id.
func (u *udpListener) receive(b []byte, addr *net.UDPAddr, now time.Time) {
	if len(b) < sealPrefix+tagBytes {
		return
	}
	u.mu.Lock()
	s := u.sessions[binary.BigEndian.Uint32(b)]
	u.mu.Unlock()
	if s == nil {
		u.mu.Lock()
		u.dropped.unknown++
		u.mu.Unlock()
		return
	}
	s.mu.Lock()
	newest := !s.in.started || binary.BigEndian.Uint32(b[4:]) > s.in.top
	clear, secret, ok := open(s.aead, dirToSFU, b, s.header, &s.in)
	if !ok {
		s.mu.Unlock()
		u.mu.Lock()
		u.dropped.forged++
		u.mu.Unlock()
		return
	}
	if now.Sub(s.heard) > addrTTL {
		s.addr = nil
	}
	home := sameAddr(s.addr, addr)
	if home {
		s.heard = now
	}
	m := s.member
	header := s.header
	s.mu.Unlock()
	if home && len(secret) == 0 {
		// The engine only counts a path as up once something comes back, and a muted room forwards nothing.
		_ = s.sendTo(addr, make([]byte, senderBytes+header))
	}
	if !home && newest && u.follow(s, addr, clear, secret, now) {
		return
	}
	if m == nil {
		m = s.hub.join(s.roomID, s.peerID, s, func() {
			u.mu.Lock()
			delete(u.sessions, s.id)
			u.mu.Unlock()
		})
		s.mu.Lock()
		s.member = m
		s.mu.Unlock()
	}
	s.hub.forward(m, append(append([]byte{}, clear...), secret...), now)
}

// follow points s at addr once addr answers: audio on a pong to the SFU's ping, which it reports so it goes no further,
// and video, which has no ping, once the peer's audio session is at the same IP.
func (u *udpListener) follow(s *udpSession, addr *net.UDPAddr, clear, secret []byte, now time.Time) bool {
	if s.hub.kind.controls {
		if u.audioAt(s.peerID, addr.IP, now) {
			s.mu.Lock()
			s.addr, s.heard = addr, now
			s.mu.Unlock()
		}
		return false
	}
	s.mu.Lock()
	if nonce, ok := pongNonce(clear, secret); ok && sameAddr(s.pending, addr) && s.guesses.allowAt(now, guessRate, guessRate) {
		if slices.Contains(s.nonces, nonce) {
			s.addr, s.heard, s.pending, s.nonces = addr, now, nil, nil
			s.mu.Unlock()
			return true
		}
	}
	if now.Sub(s.challenged) < challengeGap {
		s.mu.Unlock()
		return false
	}
	if !sameAddr(s.pending, addr) {
		s.pending, s.nonces = addr, nil
	}
	// The same nonce is pinged again until it's challengeLife old, so a pong slower than challengeGap still counts.
	if len(s.nonces) == 0 || now.Sub(s.issued) >= challengeLife {
		var n [4]byte
		_, _ = rand.Read(n[:])
		if s.nonces = append(s.nonces, binary.BigEndian.Uint32(n[:])); len(s.nonces) > keptNonces {
			s.nonces = s.nonces[1:]
		}
		s.issued = now
	}
	s.challenged = now
	nonce := s.nonces[len(s.nonces)-1]
	s.mu.Unlock()
	_ = s.sendTo(addr, ping(nonce))
	return false
}

// audioAt is whether the peer's audio session is sent to at ip.
func (u *udpListener) audioAt(peerID string, ip net.IP, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, s := range u.sessions {
		if s.peerID != peerID || s.hub != u.hub {
			continue
		}
		if at := s.at(now); at != nil && at.IP.Equal(ip) {
			return true
		}
	}
	return false
}

func sameAddr(a, b *net.UDPAddr) bool {
	return a != nil && b != nil && a.Port == b.Port && a.IP.Equal(b.IP)
}

// The voice engine's round-trip probe (@gryt/voice native/core/engine.c): flag 2 on the header, then ping 1 and a
// nonce, or pong 2, the nonce and a u16 hold time. The engine answers a ping from anyone, sender id 0 included.
const (
	probeFlag     = 2
	probePing     = 1
	probePong     = 2
	challengeGap  = 250 * time.Millisecond
	challengeLife = 2 * time.Second
	keptNonces    = 4
	guessRate     = 20
	// The voice engine keeps alive every 2 s, so an address quiet this long has gone.
	addrTTL = 30 * time.Second
)

func ping(nonce uint32) []byte {
	b := make([]byte, senderBytes+headerBytes+5)
	b[senderBytes], b[senderBytes+1] = packetVersion, probeFlag
	b[senderBytes+headerBytes] = probePing
	binary.BigEndian.PutUint32(b[senderBytes+headerBytes+1:], nonce)
	return b
}

func pongNonce(clear, secret []byte) (uint32, bool) {
	if len(clear) != headerBytes || clear[1]&probeFlag == 0 || len(secret) != 7 || secret[0] != probePong {
		return 0, false
	}
	return binary.BigEndian.Uint32(secret[1:]), true
}
