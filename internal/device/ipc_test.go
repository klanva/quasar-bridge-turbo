package device

import (
	"context"
	"math"
	"net"
	"testing"
	"time"

	"github.com/skrashevich/quasarc/protocol"
)

func TestVocalizeRoundTripOverQuasarcBus(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	gotFrames := make(chan int, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
		count := 0
		for range 3 {
			f, err := bus.ReadFrame()
			if err != nil || f.ID != 210 {
				break
			}
			count++
		}
		// Send back TTS_STARTED (event=6) over Envelope bus.
		ev := protoVarint(1, 6)
		body := append(protoBytes(7, []byte("AliceCapability")), protoBytes(18, ev)...)
		_ = bus.WriteFrame(protocol.Frame{ID: 210, WT: 2, Payload: body})
		gotFrames <- count
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := Vocalize(ctx, ln.Addr().String(), "Тест уведомления", true); err != nil {
		t.Fatalf("Vocalize failed: %v", err)
	}
	if n := <-gotFrames; n != 3 {
		t.Fatalf("expected 3 IPC frames (subscribe+cancel+vocalize), got %d", n)
	}
}

func TestVolumeReadAndSilentWriteOverQuasarcBus(t *testing.T) {
	// Build a StereoPair (field 198 -> 1 -> 11 VolumeManager.State: field 6 = 42.0)
	vol := append(protoFixed32(6, math.Float32bits(42.0)), protoVarint(3, 0)...)
	sp := protoBytes(1, protoBytes(11, vol))
	pct, muted, ok := ParseVolumeFrame(protocol.Frame{ID: 198, WT: 2, Payload: sp})
	if !ok || muted || pct != 42 {
		t.Fatalf("ParseVolumeFrame = (%d, %v, %v), want (42, false, true)", pct, muted, ok)
	}

	// Verify SetVolumeSilent sends frame ID 88 over quasarc Envelope bus.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	gotID := make(chan uint64, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
		f, err := bus.ReadFrame()
		if err == nil {
			gotID <- f.ID
		}
	}()
	if err := SetVolumeSilent(t.Context(), ln.Addr().String(), 55); err != nil {
		t.Fatalf("SetVolumeSilent failed: %v", err)
	}
	if id := <-gotID; id != 88 {
		t.Fatalf("silent volume frame ID = %d, want 88", id)
	}
}
