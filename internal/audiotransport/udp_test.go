package audiotransport

import (
	"bytes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// The same inputs through @gryt/voice's native/core/seal.c gave these bytes, so Go and C seal alike.
func TestSealMatchesTheNativeEngine(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	aead, _ := chacha20poly1305.New(key)
	opus := []byte("opus-bytes")
	for _, c := range []struct {
		dir     byte
		counter uint32
		clear   string
		want    string
	}{
		{dirToSFU, 5, "0102030405060708", "01020304000000050102030405060708a3b8966f0ffde047ccfdc15fc608cb7d42ee1146daf42a5e9964"},
		{dirFromSFU, 9, "000000070102030405060708", "010203040000000900000007010203040506070808b927d4b10d2e2494c787421cf73624f3b7f78f1086a9385c89"},
	} {
		clear, _ := hex.DecodeString(c.clear)
		if got := hex.EncodeToString(seal(aead, c.dir, 0x01020304, c.counter, clear, opus)); got != c.want {
			t.Fatalf("dir %d: Go sealed %s, C sealed %s", c.dir, got, c.want)
		}
	}
}

func TestOpenRefusesForgeriesReplaysAndTheWrongDirection(t *testing.T) {
	aead, _ := chacha20poly1305.New(make([]byte, 32))
	clear := []byte{1, 0, 0, 1, 0, 0, 0, 0}
	b := seal(aead, dirToSFU, 1, 100, clear, []byte{9, 9, 9})
	var r replay
	if _, _, ok := open(aead, dirFromSFU, b, 8, &r); ok {
		t.Fatal("opened under the wrong direction")
	}
	bad := append([]byte{}, b...)
	bad[len(bad)-1] ^= 1
	if _, _, ok := open(aead, dirToSFU, bad, 8, &r); ok {
		t.Fatal("opened a tampered packet")
	}
	if _, secret, ok := open(aead, dirToSFU, b, 8, &r); !ok || !bytes.Equal(secret, []byte{9, 9, 9}) {
		t.Fatal("refused a genuine packet")
	}
	if _, _, ok := open(aead, dirToSFU, b, 8, &r); ok {
		t.Fatal("accepted a replay")
	}
	if _, _, ok := open(aead, dirToSFU, seal(aead, dirToSFU, 1, 30, clear, []byte{1}), 8, &r); ok {
		t.Fatal("accepted a counter more than 64 behind")
	}
}

func dialOffer(t *testing.T, o *UDPOffer) (*net.UDPConn, *net.UDPAddr, []byte) {
	t.Helper()
	key, _ := base64.StdEncoding.DecodeString(o.Key)
	sfu, err := net.ResolveUDPAddr("udp", o.Addrs[0])
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, sfu, key
}

// answer reads the SFU's ping on c and sends back its pong, as the voice engine does.
func answer(t *testing.T, c *net.UDPConn, sfu *net.UDPAddr, aead cipher.AEAD, session, counter uint32) {
	t.Helper()
	buf := make([]byte, 2048)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("no ping: %v", err)
	}
	var r replay
	clear, secret, ok := open(aead, dirFromSFU, buf[:n], senderBytes+headerBytes, &r)
	if !ok || binary.BigEndian.Uint32(clear) != 0 || clear[senderBytes+1]&probeFlag == 0 || len(secret) != 5 || secret[0] != probePing {
		t.Fatalf("not a ping: %x", buf[:n])
	}
	pong := append(packet(0), probePong, 0, 0, 0, 0, 0, 0)
	pong[1] = probeFlag
	copy(pong[headerBytes+1:], secret[1:])
	_, _ = c.WriteToUDP(seal(aead, dirToSFU, session, counter, pong[:headerBytes], pong[headerBytes:]), sfu)
	time.Sleep(30 * time.Millisecond)
}

// Two clients in a room over real UDP: A's packet reaches B with A's sender id, sealed for B; nothing else does.
func TestUDPForwardsSealedForEachReceiver(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}}
	go func() { _ = u.serve() }()

	oa, _ := u.offer("a", "room", time.Now())
	ob, _ := u.offer("b", "room", time.Now())
	ca, sfu, keyA := dialOffer(t, oa)
	cb, _, keyB := dialOffer(t, ob)
	aeadA, _ := chacha20poly1305.New(keyA)
	aeadB, _ := chacha20poly1305.New(keyB)

	// B says something first, so the SFU knows where B is; it goes nowhere, A hasn't joined.
	hello := packet(10)
	if _, err := cb.WriteToUDP(seal(aeadB, dirToSFU, ob.Session, 1, hello[:headerBytes], hello[headerBytes:]), sfu); err != nil {
		t.Fatal(err)
	}
	answer(t, cb, sfu, aeadB, ob.Session, 2)

	// Garbage, an unknown session and a forged packet are dropped unread.
	_, _ = ca.WriteToUDP([]byte("not a packet at all, but long enough"), sfu)
	forged := seal(aeadB, dirToSFU, oa.Session, 1, hello[:headerBytes], hello[headerBytes:])
	_, _ = ca.WriteToUDP(forged, sfu)

	pkt := packet(20)
	if _, err := ca.WriteToUDP(seal(aeadA, dirToSFU, oa.Session, 1, pkt[:headerBytes], pkt[headerBytes:]), sfu); err != nil {
		t.Fatal(err)
	}
	_ = cb.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := cb.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("B heard nothing: %v", err)
	}
	var r replay
	clear, secret, ok := open(aeadB, dirFromSFU, buf[:n], senderBytes+headerBytes, &r)
	if !ok {
		t.Fatal("B couldn't open what the SFU sent it")
	}
	if binary.BigEndian.Uint32(buf) != ob.Session {
		t.Fatal("sealed under the wrong session")
	}
	if !bytes.Equal(clear[senderBytes:], pkt[:headerBytes]) || !bytes.Equal(secret, pkt[headerBytes:]) {
		t.Fatal("the packet changed on the way")
	}
	if binary.BigEndian.Uint32(clear) == 0 {
		t.Fatal("no sender id in front")
	}
	u.mu.Lock()
	unknown, forgedCount := u.dropped.unknown, u.dropped.forged
	u.mu.Unlock()
	if unknown != 1 || forgedCount != 1 {
		t.Fatalf("dropped %d unknown and %d forged, want 1 and 1", unknown, forgedCount)
	}

	// After a drop, A's session is gone: its packets aren't forwarded.
	u.hub.drop("a")
	u.forget("a")
	if _, err := ca.WriteToUDP(seal(aeadA, dirToSFU, oa.Session, 2, pkt[:headerBytes], pkt[headerBytes:]), sfu); err != nil {
		t.Fatal(err)
	}
	_ = cb.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := cb.ReadFromUDP(buf); err == nil {
		t.Fatal("a dropped peer's packet still reached B")
	}
}

// GRYT-2691: a session moves to a new address only once a pong to the SFU's ping comes back from it, and a late
// packet from somewhere else doesn't start a move.
func TestUDPSessionMovesOnlyAfterAPong(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}}
	go func() { _ = u.serve() }()
	oa, _ := u.offer("a", "room", time.Now())
	ob, _ := u.offer("b", "room", time.Now())
	ca, sfu, keyA := dialOffer(t, oa)
	old, _, keyB := dialOffer(t, ob)
	moved, _, _ := dialOffer(t, ob)
	late, _, _ := dialOffer(t, ob)
	aeadA, _ := chacha20poly1305.New(keyA)
	aeadB, _ := chacha20poly1305.New(keyB)
	sendB := func(c *net.UDPConn, counter uint32, p []byte) {
		_, _ = c.WriteToUDP(seal(aeadB, dirToSFU, ob.Session, counter, p[:headerBytes], p[headerBytes:]), sfu)
		time.Sleep(30 * time.Millisecond)
	}
	var fromA uint32
	speak := func() {
		fromA++
		p := packet(20)
		_, _ = ca.WriteToUDP(seal(aeadA, dirToSFU, oa.Session, fromA, p[:headerBytes], p[headerBytes:]), sfu)
	}
	var r replay
	heard := func(c *net.UDPConn) []byte {
		buf := make([]byte, 2048)
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			return nil
		}
		clear, secret, ok := open(aeadB, dirFromSFU, buf[:n], senderBytes+headerBytes, &r)
		if !ok {
			t.Fatal("B couldn't open what the SFU sent")
		}
		return append(append([]byte{}, clear...), secret...)
	}

	sendB(old, 4, packet(10))
	answer(t, old, sfu, aeadB, ob.Session, 5)
	sendB(late, 3, packet(10))
	if heard(late) != nil {
		t.Fatal("a late packet from a new address was answered")
	}
	sendB(moved, 6, packet(10))
	challenge := heard(moved)
	if challenge == nil || binary.BigEndian.Uint32(challenge) != 0 || challenge[senderBytes+1]&probeFlag == 0 {
		t.Fatalf("no ping at the new address: %x", challenge)
	}
	speak()
	if heard(old) == nil || heard(moved) != nil {
		t.Fatal("B moved before it answered the ping")
	}
	pong := append(packet(0), probePong, 0, 0, 0, 0, 0, 0)
	pong[1] = probeFlag
	copy(pong[headerBytes+1:], challenge[senderBytes+headerBytes+1:senderBytes+headerBytes+5])
	sendB(moved, 7, pong)
	speak()
	if heard(moved) == nil || heard(old) != nil {
		t.Fatal("B answered the ping but A's audio didn't follow it")
	}
}

// A video session has no ping to answer, so it only follows its peer to the IP the audio session is at.
func TestUDPVideoFollowsTheAudioSessionsAddress(t *testing.T) {
	u := &udpListener{hub: newHub(), video: newVideoHub(), sessions: map[uint32]*udpSession{}}
	audio := &udpSession{peerID: "a", hub: u.hub, addr: &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 5}, heard: time.Now()}
	video := &udpSession{peerID: "a", hub: u.video, addr: &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 6}}
	u.sessions[1], u.sessions[2] = audio, video
	u.follow(video, &net.UDPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 7}, nil, nil, time.Now())
	if !video.addr.IP.Equal(net.IPv4(10, 0, 0, 2)) {
		t.Fatal("video followed to an IP its audio isn't at")
	}
	u.follow(video, &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 9}, nil, nil, time.Now())
	if video.addr.Port != 9 {
		t.Fatal("video didn't follow to its audio's IP")
	}
}

// GRYT-2691: the last counter is used once, then the session ends, and says so, rather than seal under one again.
func TestUDPSessionEndsBeforeItsCounterWraps(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var spent string
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}, spent: func(p string) { spent = p }}
	go func() { _ = u.serve() }()
	o, _ := u.offer("a", "room", time.Now())
	c, sfu, key := dialOffer(t, o)
	aead, _ := chacha20poly1305.New(key)
	p := packet(10)
	_, _ = c.WriteToUDP(seal(aead, dirToSFU, o.Session, 1, p[:headerBytes], p[headerBytes:]), sfu)
	answer(t, c, sfu, aead, o.Session, 2)

	u.mu.Lock()
	s := u.sessions[o.Session]
	u.mu.Unlock()
	s.mu.Lock()
	s.out = math.MaxUint32 - 1
	s.mu.Unlock()
	out := append(make([]byte, senderBytes), packet(10)...)
	if err := s.SendDatagram(out); err != nil {
		t.Fatalf("the last counter was refused: %v", err)
	}
	if err := s.SendDatagram(out); err == nil {
		t.Fatal("sent past the last counter")
	}
	u.mu.Lock()
	_, still := u.sessions[o.Session]
	u.mu.Unlock()
	if still || len(u.hub.senders("room")) != 0 {
		t.Fatal("the spent session is still in the hub")
	}
	if spent != "a" {
		t.Fatalf("told %q its session was spent, want a", spent)
	}
}

// GRYT-2691: an address gets nothing but the ping until it answers, and again once it has been quiet past addrTTL.
func TestUDPSendsOnlyAPingToAnAddressThatHasntAnswered(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}}
	go func() { _ = u.serve() }()
	oa, _ := u.offer("a", "room", time.Now())
	ob, _ := u.offer("b", "room", time.Now())
	ca, sfu, keyA := dialOffer(t, oa)
	cb, _, keyB := dialOffer(t, ob)
	aeadA, _ := chacha20poly1305.New(keyA)
	aeadB, _ := chacha20poly1305.New(keyB)
	p := packet(20)
	var fromA, fromB uint32
	speak := func() {
		fromA++
		_, _ = ca.WriteToUDP(seal(aeadA, dirToSFU, oa.Session, fromA, p[:headerBytes], p[headerBytes:]), sfu)
	}
	sendB := func() {
		fromB++
		_, _ = cb.WriteToUDP(seal(aeadB, dirToSFU, ob.Session, fromB, p[:headerBytes], p[headerBytes:]), sfu)
		time.Sleep(30 * time.Millisecond)
	}
	silent := func() bool {
		_ = cb.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		_, _, err := cb.ReadFromUDP(make([]byte, 2048))
		return err != nil
	}

	sendB()
	speak()
	fromB++
	answer(t, cb, sfu, aeadB, ob.Session, fromB)
	if !silent() {
		t.Fatal("A's audio reached B before B answered the ping")
	}
	speak()
	if silent() {
		t.Fatal("B answered the ping but heard nothing")
	}

	u.mu.Lock()
	s := u.sessions[ob.Session]
	u.mu.Unlock()
	s.mu.Lock()
	s.heard = time.Now().Add(-addrTTL - time.Second)
	s.mu.Unlock()
	speak()
	if !silent() {
		t.Fatal("an address quiet past addrTTL still got audio")
	}
	time.Sleep(challengeGap)
	sendB()
	answer(t, cb, sfu, aeadB, ob.Session, fromB+1)
}

// Checking pongs costs a token each, so the nonce can't be guessed at the packet rate.
func TestPongGuessesAreRateLimited(t *testing.T) {
	u := &udpListener{hub: newHub(), sessions: map[uint32]*udpSession{}}
	at := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 5}
	now := time.Now()
	s := &udpSession{hub: u.hub, pending: at, nonces: []uint32{7}, challenged: now}
	pong := func(nonce byte) ([]byte, []byte) {
		clear := packet(0)
		clear[1] = probeFlag
		return clear, []byte{probePong, 0, 0, 0, nonce, 0, 0}
	}
	for i := 0; i < guessRate; i++ {
		clear, secret := pong(byte(100 + i))
		u.follow(s, at, clear, secret, now)
	}
	clear, secret := pong(7)
	if u.follow(s, at, clear, secret, now) || s.addr != nil {
		t.Fatal("a pong was checked past the guess budget")
	}
	if !u.follow(s, at, clear, secret, now.Add(time.Second/guessRate)) || s.addr != at {
		t.Fatal("the right pong didn't count once the budget refilled")
	}
}

// GRYT-2691: a pong slower than challengeGap, or one to a nonce a few challenges back, still proves the address.
func TestUDPPongCountsAfterARechallenge(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}}
	o, _ := u.offer("a", "room", time.Now())
	c, _, key := dialOffer(t, o)
	aead, _ := chacha20poly1305.New(key)
	u.mu.Lock()
	s := u.sessions[o.Session]
	u.mu.Unlock()
	at := c.LocalAddr().(*net.UDPAddr)
	var r replay
	pinged := func() []byte {
		buf := make([]byte, 2048)
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("no ping: %v", err)
		}
		_, secret, _ := open(aead, dirFromSFU, buf[:n], senderBytes+headerBytes, &r)
		return secret[1:5]
	}
	pongTo := func(nonce []byte) ([]byte, []byte) {
		clear := packet(0)
		clear[1] = probeFlag
		return clear, append([]byte{probePong}, append(append([]byte{}, nonce...), 0, 0)...)
	}
	start := time.Now()
	audio := packet(20)
	u.follow(s, at, audio[:headerBytes], audio[headerBytes:], start)
	first := pinged()
	u.follow(s, at, audio[:headerBytes], audio[headerBytes:], start.Add(300*time.Millisecond))
	if again := pinged(); !bytes.Equal(again, first) {
		t.Fatal("a re-challenge inside challengeLife changed the nonce")
	}
	for i := 1; i < keptNonces; i++ {
		u.follow(s, at, audio[:headerBytes], audio[headerBytes:], start.Add(time.Duration(i)*challengeLife))
		if bytes.Equal(pinged(), first) {
			t.Fatal("the nonce outlived challengeLife")
		}
	}
	clear, secret := pongTo(first)
	if !u.follow(s, at, clear, secret, start.Add(time.Duration(keptNonces)*challengeLife)) || s.at(start.Add(time.Duration(keptNonces)*challengeLife)) == nil {
		t.Fatal("a pong to the oldest kept nonce didn't prove the address")
	}
}

// challengeRig is a session on a real socket with follow driven by hand, and a way to read the ping a client got.
func challengeRig(t *testing.T) (*udpListener, *udpSession, func() *net.UDPConn, func(c *net.UDPConn) []byte) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}}
	o, _ := u.offer("a", "room", time.Now())
	key, _ := base64.StdEncoding.DecodeString(o.Key)
	aead, _ := chacha20poly1305.New(key)
	s := u.sessions[o.Session]
	client := func() *net.UDPConn { c, _, _ := dialOffer(t, o); return c }
	var r replay
	pinged := func(c *net.UDPConn) []byte {
		buf := make([]byte, 2048)
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("no ping: %v", err)
		}
		_, secret, _ := open(aead, dirFromSFU, buf[:n], senderBytes+headerBytes, &r)
		return secret[1:5]
	}
	return u, s, client, pinged
}

func pongFor(nonce []byte) ([]byte, []byte) {
	clear := packet(0)
	clear[1] = probeFlag
	return clear, append([]byte{probePong}, append(append([]byte{}, nonce...), 0, 0)...)
}

// GRYT-2691: a nonce sent to one address proves nothing when its pong comes from another.
func TestPongFromAnotherAddressDoesntProveIt(t *testing.T) {
	u, s, client, pinged := challengeRig(t)
	mine, victim := client(), client()
	a, b := mine.LocalAddr().(*net.UDPAddr), victim.LocalAddr().(*net.UDPAddr)
	audio := packet(20)
	now := time.Now()
	u.follow(s, a, audio[:headerBytes], audio[headerBytes:], now)
	nonce := pinged(mine)
	u.follow(s, b, audio[:headerBytes], audio[headerBytes:], now.Add(challengeGap))
	pinged(victim)
	clear, secret := pongFor(nonce)
	if u.follow(s, b, clear, secret, now.Add(challengeGap+time.Millisecond)) || s.at(now.Add(challengeGap)) != nil {
		t.Fatal("a pong to the nonce sent to one address proved another")
	}
}

// A pong to the third-newest nonce sent to the address still proves it.
func TestPongToAnOlderNonceProvesTheAddress(t *testing.T) {
	u, s, client, pinged := challengeRig(t)
	c := client()
	at := c.LocalAddr().(*net.UDPAddr)
	audio := packet(20)
	now := time.Now()
	var sent [][]byte
	for i := 0; i < 3; i++ {
		u.follow(s, at, audio[:headerBytes], audio[headerBytes:], now.Add(time.Duration(i)*challengeLife))
		sent = append(sent, pinged(c))
	}
	clear, secret := pongFor(sent[0])
	if !u.follow(s, at, clear, secret, now.Add(3*challengeLife)) {
		t.Fatal("a pong to the third-newest nonce didn't count")
	}
}

// A keep-alive at a proven address is answered with an empty packet from sender 0, so an engine alone in a room
// still finds its route; one from an address that hasn't answered a ping gets the ping instead.
func TestUDPAnswersAKeepAlive(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u := &udpListener{conn: conn, hosts: []string{"127.0.0.1"}, port: conn.LocalAddr().(*net.UDPAddr).Port, hub: newHub(), sessions: map[uint32]*udpSession{}}
	go func() { _ = u.serve() }()

	o, _ := u.offer("a", "room", time.Now())
	c, sfu, key := dialOffer(t, o)
	aead, _ := chacha20poly1305.New(key)
	if _, err := c.WriteToUDP(seal(aead, dirToSFU, o.Session, 1, make([]byte, headerBytes), nil), sfu); err != nil {
		t.Fatal(err)
	}
	answer(t, c, sfu, aead, o.Session, 2)
	if _, err := c.WriteToUDP(seal(aead, dirToSFU, o.Session, 3, make([]byte, headerBytes), nil), sfu); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("no answer to a keep-alive: %v", err)
	}
	var r replay
	clear, secret, ok := open(aead, dirFromSFU, buf[:n], senderBytes+headerBytes, &r)
	if !ok || len(secret) != 0 || !bytes.Equal(clear, make([]byte, senderBytes+headerBytes)) {
		t.Fatalf("want an empty packet from sender 0, got ok=%v clear=%x secret=%d bytes", ok, clear, len(secret))
	}

	pkt := packet(20)
	_, _ = c.WriteToUDP(seal(aead, dirToSFU, o.Session, 4, pkt[:headerBytes], pkt[headerBytes:]), sfu)
	_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := c.ReadFromUDP(buf); err == nil {
		t.Fatal("a packet with audio came back to its sender")
	}
}
