package device

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestEncodeVocalizeFramesAndRoundTrip(t *testing.T) {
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
		count := 0
		var lenBuf [4]byte
		for range 3 {
			if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
				break
			}
			sz := binary.LittleEndian.Uint32(lenBuf[:])
			buf := make([]byte, sz)
			if _, err := io.ReadFull(conn, buf); err != nil {
				break
			}
			count++
		}
		// Send back TTS_STARTED (event=6)
		ev := appendVarintField(nil, 1, 6)
		remote := appendBytesField(nil, 7, []byte("AliceCapability"))
		remote = appendBytesField(remote, 18, ev)
		env := appendBytesField(nil, 252, remote)
		env = appendVarintField(env, 253, 210)
		_, _ = conn.Write(frameIPC(env))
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

func TestVolumeReadAndSilentWrite(t *testing.T) {
	// Build a StereoPair (field 198 -> 1 -> 11 VolumeManager.State: field 6 = 42.0)
	var vol []byte
	vol = appendFixed32Field(vol, 6, math.Float32bits(42.0))
	vol = appendVarintField(vol, 3, 0)
	state := appendBytesField(nil, 11, vol)
	sp := appendBytesField(nil, 1, state)
	var env []byte
	env = appendBytesField(env, 252, sp)
	env = appendVarintField(env, 253, 198)

	pct, muted, ok := ParseVolumeFrame(env)
	if !ok || muted || pct != 42 {
		t.Fatalf("ParseVolumeFrame = (%d, %v, %v), want (42, false, true)", pct, muted, ok)
	}

	// Test SetVolumeSilent wire encoding
	frames := EncodeSilentVolumeFrames(55)
	if len(frames) < 100 {
		t.Fatalf("expected two framed messages, got %d bytes", len(frames))
	}
	firstLen := binary.LittleEndian.Uint32(frames[:4])
	num, typ, _ := protowire.ConsumeTag(frames[4 : 4+firstLen])
	if num != 88 || typ != protowire.BytesType {
		t.Fatalf("first frame tag = (%d, %d), want (88, bytes)", num, typ)
	}
}
