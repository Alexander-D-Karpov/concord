package udp

import (
	"net"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/voice/protocol"
)

// helloPacketFor builds a Hello carrying an explicit observer flag, so these tests
// can create both participant and listen-only sessions.
func helloPacketFor(t *testing.T, token string, observer bool) []byte {
	t.Helper()
	data, err := protocol.BuildJSONPacket(protocol.PacketTypeHello, protocol.HelloPayload{
		Token:    token,
		Protocol: protocol.ProtocolVersion,
		Codec:    "opus",
		Observer: observer,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func speakingPacket(t *testing.T, ssrc uint32, speaking bool) []byte {
	t.Helper()
	data, err := protocol.BuildJSONPacket(protocol.PacketTypeSpeaking, protocol.SpeakingPayload{
		SSRC:     ssrc,
		Speaking: speaking,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mediaStatePacket(t *testing.T, ssrc uint32, screenSharing bool) []byte {
	t.Helper()
	data, err := protocol.BuildJSONPacket(protocol.PacketTypeMediaState, protocol.MediaStatePayload{
		SSRC:          ssrc,
		ScreenSharing: screenSharing,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestControlPacketsRequireMatchingSourceAddress locks the anti-spoof guard on the
// unauthenticated JSON control lane. SPEAKING and MEDIA_STATE carry a client-chosen
// SSRC, so without the source-address check any participant could drive another
// participant's indicators. Positive controls prove the guard is not simply
// dropping everything.
func TestControlPacketsRequireMatchingSourceAddress(t *testing.T) {
	h, sm, jm := newTestHandler(t)
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	tokA, err := jm.GenerateVoiceToken("user-a", "room-1", "srv-1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tokB, err := jm.GenerateVoiceToken("user-b", "room-1", "srv-1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	addrA := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41001}
	addrB := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41002}

	h.HandlePacket(helloPacketFor(t, tokA, false), addrA, conn)
	h.HandlePacket(helloPacketFor(t, tokB, false), addrB, conn)

	sessA := sm.GetSessionByUserInRoom("user-a", "room-1")
	if sessA == nil {
		t.Fatal("expected a session for user-a")
	}
	if sm.GetSessionByUserInRoom("user-b", "room-1") == nil {
		t.Fatal("expected a session for user-b")
	}

	// B forges A's SSRC from B's own address.
	h.HandlePacket(speakingPacket(t, sessA.SSRC, true), addrB, conn)
	if sessA.Speaking {
		t.Error("a SPEAKING packet carrying another session's SSRC must be dropped")
	}

	h.HandlePacket(mediaStatePacket(t, sessA.SSRC, true), addrB, conn)
	if sessA.ScreenSharing {
		t.Error("a MEDIA_STATE packet carrying another session's SSRC must be dropped")
	}

	// Positive controls: the same packets from A's own address are honored.
	h.HandlePacket(speakingPacket(t, sessA.SSRC, true), addrA, conn)
	if !sessA.Speaking {
		t.Error("a SPEAKING packet from the session's own address must be applied")
	}

	h.HandlePacket(mediaStatePacket(t, sessA.SSRC, true), addrA, conn)
	if !sessA.ScreenSharing {
		t.Error("a MEDIA_STATE packet from the session's own address must be applied")
	}
}

// TestObserverSessionHasNoRoutableSSRC pins the invariant that makes an observer
// unable to drive room state: it is allocated no SSRCs and is therefore absent from
// the SSRC index, so GetBySSRC can never resolve to it.
//
// handleSpeaking and handleMediaState additionally reject sess.IsObserver. That
// guard is unreachable while this invariant holds; it exists so that granting
// observers SSRCs later cannot silently hand them the ability to broadcast
// speaking/mute/screen-share state. If this test ever fails, those guards become
// load-bearing and must be re-verified rather than removed.
func TestObserverSessionHasNoRoutableSSRC(t *testing.T) {
	h, sm, jm := newTestHandler(t)
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	tok, err := jm.GenerateVoiceToken("watcher", "room-2", "srv-1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41010}

	h.HandlePacket(helloPacketFor(t, tok, true), addr, conn)

	sess := sm.GetSessionByUserInRoom("watcher", "room-2")
	if sess == nil {
		t.Fatal("expected an observer session")
	}
	if !sess.IsObserver {
		t.Fatal("session created from an observer Hello must be marked as an observer")
	}
	if sess.SSRC != 0 || sess.VideoSSRC != 0 || sess.ScreenSSRC != 0 {
		t.Fatalf("an observer must be allocated no SSRCs, got audio=%d video=%d screen=%d",
			sess.SSRC, sess.VideoSSRC, sess.ScreenSSRC)
	}
	if got := sm.GetBySSRC(0); got != nil {
		t.Error("SSRC 0 must not resolve to any session")
	}
}
