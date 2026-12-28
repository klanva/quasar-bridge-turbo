package device

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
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
	pct, muted, ok := ParseVolumeFrame(Frame{ID: 198, WT: 2, Payload: sp})
	if !ok || muted || pct != 42 {
		t.Fatalf("ParseVolumeFrame = (%d, %v, %v), want (42, false, true)", pct, muted, ok)
	}

	// Verify muted=true is preserved even when float level is nonzero.
	volMuted := append(protoFixed32(6, math.Float32bits(50.0)), protoVarint(3, 1)...)
	spMuted := protoBytes(1, protoBytes(11, volMuted))
	pct, muted, ok = ParseVolumeFrame(Frame{ID: 198, WT: 2, Payload: spMuted})
	if !ok || !muted || pct != 0 {
		t.Fatalf("ParseVolumeFrame(muted) = (%d, %v, %v), want (0, true, true)", pct, muted, ok)
	}

	// Verify SetVolumeSilent sends exact byte-for-byte frame ID 88 readable by quasarc/protocol.NewBus.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	gotFrame := make(chan protocol.Frame, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
		f, err := bus.ReadFrame()
		if err == nil {
			gotFrame <- *f
		}
	}()
	if err := SetVolumeSilent(t.Context(), ln.Addr().String(), 55); err != nil {
		t.Fatalf("SetVolumeSilent failed: %v", err)
	}
	f := <-gotFrame
	if f.ID != 88 {
		t.Fatalf("silent volume frame ID = %d, want 88", f.ID)
	}
	wantPayload := BuildSilentVolumeFrame(55).Payload
	if !bytes.Equal(f.Payload, wantPayload) {
		t.Fatalf("silent volume wire payload mismatch:\ngot  %x\nwant %x", f.Payload, wantPayload)
	}
}

func TestWireParityWithQuasarcProtocol(t *testing.T) {
	// Verify our zero-alloc envelope matches quasarc/protocol.Frame.EncodeEnvelope byte-for-byte.
	frames, err := BuildVocalizeFrames("Проверка совместимости протокола", true)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range frames {
		got := appendWireEnvelope(nil, f.ID, f.Payload)
		wantMsg := (protocol.Frame{ID: f.ID, WT: f.WT, Payload: f.Payload}).EncodeEnvelope()
		want := make([]byte, 4+len(wantMsg))
		binary.LittleEndian.PutUint32(want[:4], uint32(len(wantMsg)))
		copy(want[4:], wantMsg)
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %d wire mismatch:\ngot  %x\nwant %x", i, got, want)
		}
	}

	// Verify SetVolumeSilent wire template matches quasarc/protocol for 0, 55, 100.
	for _, p := range []int{0, 55, 100} {
		f := BuildSilentVolumeFrame(p)
		wantMsg := (protocol.Frame{ID: f.ID, WT: f.WT, Payload: f.Payload}).EncodeEnvelope()
		want := make([]byte, 4+len(wantMsg))
		binary.LittleEndian.PutUint32(want[:4], uint32(len(wantMsg)))
		copy(want[4:], wantMsg)

		got := silentVolumeWireTemplate
		binary.LittleEndian.PutUint32(got[silentVolumeWireFloatOffset:silentVolumeWireFloatOffset+4], math.Float32bits(float32(p)))
		if !bytes.Equal(got[:], want) {
			t.Fatalf("silent volume %d wire mismatch:\ngot  %x\nwant %x", p, got[:], want)
		}
	}
}

func TestParseQuasarPortsLiveConfig(t *testing.T) {
	cfgPath := writeFixtureQuasarCfg(t)
	ports, err := loadQuasarPortsFromFile(cfgPath)
	if err != nil {
		t.Fatalf("loadQuasarPortsFromFile(%s): %v", cfgPath, err)
	}
	if ports.aliced != "127.0.0.1:9875" || ports.iohubClients != "127.0.0.1:9910" || ports.stereoPair != "127.0.0.1:9921" || ports.volumeSetd != "" {
		t.Fatalf("unexpected ports: %+v", ports)
	}
}

func TestReadVolumePreservesMutedViaConfig(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
		vol := append(protoFixed32(6, math.Float32bits(60.0)), protoVarint(3, 1)...)
		sp := protoBytes(1, protoBytes(11, vol))
		_ = bus.WriteFrame(protocol.Frame{ID: 198, WT: 2, Payload: sp})
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	cfgPath := writePatchedQuasarCfg(t, map[string]int{"stereo_pair": port})
	t.Setenv("QUASAR_CFG", cfgPath)
	pct, muted, err := ReadVolume(t.Context(), "")
	if err != nil || !muted || pct != 0 {
		t.Fatalf("ReadVolume = (%d, %v, %v), want (0, true, nil)", pct, muted, err)
	}
}

func TestStationMaxVolumeFallbackOverQuasarcDirectBus(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	gotWrite := make(chan protocol.Frame, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				bus := protocol.NewBus(c, protocol.Direct, protocol.Direct)
				// Publish VolumeState (ID 42, field 7 = 4 -> 40%)
				_ = bus.WriteFrame(protocol.Frame{ID: 42, WT: 2, Payload: protoVarint(7, 4)})
				f, err := bus.ReadFrame()
				if err == nil && f.ID == 78 {
					gotWrite <- *f
					// Confirm new level (6 -> 60%)
					_ = bus.WriteFrame(protocol.Frame{ID: 42, WT: 2, Payload: protoVarint(7, 6)})
				}
			}(conn)
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	cfg := filepath.Join(t.TempDir(), "quasar.cfg")
	if err := os.WriteFile(cfg, []byte(`{"volume_setd":{"port":`+strconv.Itoa(port)+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUASAR_CFG", cfg)

	pct, muted, err := ReadVolume(t.Context(), "")
	if err != nil || muted || pct != 40 {
		t.Fatalf("Max ReadVolume = (%d, %v, %v), want (40, false, nil)", pct, muted, err)
	}
	if err := SetVolumeSilent(t.Context(), "", 60); err != nil {
		t.Fatalf("Max SetVolumeSilent failed: %v", err)
	}
	wf := <-gotWrite
	if wf.ID != 78 || !bytes.Equal(wf.Payload, []byte{8, 60, 16, 100, 24, 6}) {
		t.Fatalf("unexpected Max write frame: ID=%d payload=%x", wf.ID, wf.Payload)
	}
}

func TestVocalizeClampsDeadlineAndHonorsCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Never send an ack; keep socket open.
		buf := make([]byte, 512)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_ = Vocalize(ctx, ln.Addr().String(), "Тест", false)
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("Vocalize overran ctx deadline: took %v", elapsed)
	}
}

func TestReadVolumeHandlesBurstBeyond16FramesAndTightDeadline(t *testing.T) {
	t.Run("burst_25_frames", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
			for range 25 {
				_ = bus.WriteFrame(protocol.Frame{ID: 77, WT: 2, Payload: []byte{8, 1}})
			}
			vol := append(protoFixed32(6, math.Float32bits(73.0)), protoVarint(3, 0)...)
			sp := protoBytes(1, protoBytes(11, vol))
			_ = bus.WriteFrame(protocol.Frame{ID: 198, WT: 2, Payload: sp})
		}()
		pct, muted, err := ReadVolume(t.Context(), ln.Addr().String())
		if err != nil || muted || pct != 73 {
			t.Fatalf("ReadVolume = (%d, %v, %v), want (73, false, nil)", pct, muted, err)
		}
	})

	t.Run("tight_500ms_deadline", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		done := make(chan struct{})
		defer close(done)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			<-done
		}()
		start := time.Now()
		if _, _, err := ReadVolume(t.Context(), ln.Addr().String()); err == nil {
			t.Fatal("expected deadline error")
		}
		if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
			t.Fatalf("ReadVolume took %v, expected <= ~500ms deadline", elapsed)
		}
	})
}
