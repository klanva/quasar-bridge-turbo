package device

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/skrashevich/quasarc/protocol"
)

const testMini2QuasarCfgFixture = `{"aliced":{"port":9875,"experiments":{"alice":true}},"iohub_clients":{"port":9910},"stereo_pair":{"port":9921,"role":"none"},"mediad":{"port":9877},"platformd":{"port":9876},"common":{"device_type":"yandexmini_2"}}`

func loadLiveQuasarCfgBytes(tb testing.TB) []byte {
	tb.Helper()
	path := filepath.Join("..", "..", "dist", "quasar.cfg.live")
	if data, err := os.ReadFile(path); err == nil {
		return data
	}
	return []byte(testMini2QuasarCfgFixture)
}

func writeFixtureQuasarCfg(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join("..", "..", "dist", "quasar.cfg.live")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	out := filepath.Join(tb.TempDir(), "quasar.cfg")
	if err := os.WriteFile(out, []byte(testMini2QuasarCfgFixture), 0o600); err != nil {
		tb.Fatalf("write fixture quasar.cfg: %v", err)
	}
	return out
}

func writePatchedQuasarCfg(tb testing.TB, replacements map[string]int) string {
	tb.Helper()
	raw := string(loadLiveQuasarCfgBytes(tb))
	for svc, port := range replacements {
		var old, repl string
		switch svc {
		case "aliced":
			old = `"port":9875`
			repl = `"port":` + strconv.Itoa(port)
		case "iohub_clients":
			old = `"iohub_clients":{"port":9910}`
			repl = `"iohub_clients":{"port":` + strconv.Itoa(port) + `}`
		case "stereo_pair":
			old = `"stereo_pair":{"port":9921`
			repl = `"stereo_pair":{"port":` + strconv.Itoa(port)
		default:
			tb.Fatalf("unsupported service %q", svc)
		}
		if !strings.Contains(raw, old) {
			tb.Fatalf("pattern %q not found in quasar.cfg.live", old)
		}
		raw = strings.Replace(raw, old, repl, 1)
	}
	out := filepath.Join(tb.TempDir(), "quasar.cfg")
	if err := os.WriteFile(out, []byte(raw), 0o600); err != nil {
		tb.Fatalf("write temp quasar.cfg: %v", err)
	}
	return out
}

func encodeWireEnvelope(f protocol.Frame) []byte {
	msg := f.EncodeEnvelope()
	out := make([]byte, 4+len(msg))
	binary.LittleEndian.PutUint32(out[:4], uint32(len(msg)))
	copy(out[4:], msg)
	return out
}

func drainFrames(c net.Conn, count int) bool {
	var hdr [4]byte
	var buf [512]byte
	for range count {
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return false
		}
		n := int(binary.LittleEndian.Uint32(hdr[:]))
		if n <= 0 || n > len(buf) {
			return false
		}
		if _, err := io.ReadFull(c, buf[:n]); err != nil {
			return false
		}
	}
	return true
}

func startMockIOHubServer(tb testing.TB) (addr string, port int, stop func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = drainFrames(c, 1)
			}(conn)
		}
	}()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	return ln.Addr().String(), tcpAddr.Port, func() { _ = ln.Close() }
}

func startMockStereoPairServer(tb testing.TB) (addr string, port int, stop func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	vol := append(protoFixed32(6, math.Float32bits(42.0)), protoVarint(3, 0)...)
	sp := protoBytes(1, protoBytes(11, vol))
	wireSnapshot := encodeWireEnvelope(protocol.Frame{ID: 198, WT: 2, Payload: sp})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write(wireSnapshot)
			}(conn)
		}
	}()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	return ln.Addr().String(), tcpAddr.Port, func() { _ = ln.Close() }
}

func startMockAliceServer(tb testing.TB) (addr string, port int, stop func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	ev := protoVarint(1, 6) // TTS_STARTED
	ackBody := append(protoBytes(7, []byte("AliceCapability")), protoBytes(18, ev)...)
	wireAck := encodeWireEnvelope(protocol.Frame{ID: 210, WT: 2, Payload: ackBody})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if drainFrames(c, 3) {
					_, _ = c.Write(wireAck)
				}
			}(conn)
		}
	}()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	return ln.Addr().String(), tcpAddr.Port, func() { _ = ln.Close() }
}

func BenchmarkResolveServiceAddr(b *testing.B) {
	cfgPath := writeFixtureQuasarCfg(b)
	b.Setenv("QUASAR_CFG", cfgPath)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if got := resolveServiceAddr("", "aliced", DefaultAliceIPCAddr); got != "127.0.0.1:9875" {
			b.Fatalf("got %q", got)
		}
	}
}

func BenchmarkColdParseQuasarCfg(b *testing.B) {
	cfgPath := writeFixtureQuasarCfg(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ports, err := loadQuasarPortsFromFile(cfgPath)
		if err != nil || ports.aliced != "127.0.0.1:9875" {
			b.Fatalf("ports=%+v err=%v", ports, err)
		}
	}
}

func BenchmarkBuildSilentVolumeFrame(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f := BuildSilentVolumeFrame(55)
		if f.ID != 88 {
			b.Fatalf("unexpected frame id %d", f.ID)
		}
	}
}

func BenchmarkBuildVocalizeFrames(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		frames, err := BuildVocalizeFrames("Привет, это тестовое уведомление для колонки.", true)
		if err != nil || len(frames) != 3 {
			b.Fatalf("unexpected result: len=%d err=%v", len(frames), err)
		}
	}
}

func BenchmarkSetVolumeSilentDirectLoopback(b *testing.B) {
	addr, _, stop := startMockIOHubServer(b)
	defer stop()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := SetVolumeSilent(ctx, addr, 55); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSetVolumeSilentWithConfig(b *testing.B) {
	_, port, stop := startMockIOHubServer(b)
	defer stop()
	cfgPath := writePatchedQuasarCfg(b, map[string]int{"iohub_clients": port})
	b.Setenv("QUASAR_CFG", cfgPath)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := SetVolumeSilent(ctx, "", 55); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadVolumeDirectLoopback(b *testing.B) {
	addr, _, stop := startMockStereoPairServer(b)
	defer stop()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		pct, muted, err := ReadVolume(ctx, addr)
		if err != nil || muted || pct != 42 {
			b.Fatalf("ReadVolume = (%d, %v, %v)", pct, muted, err)
		}
	}
}

func BenchmarkReadVolumeWithConfig(b *testing.B) {
	_, port, stop := startMockStereoPairServer(b)
	defer stop()
	cfgPath := writePatchedQuasarCfg(b, map[string]int{"stereo_pair": port})
	b.Setenv("QUASAR_CFG", cfgPath)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		pct, muted, err := ReadVolume(ctx, "")
		if err != nil || muted || pct != 42 {
			b.Fatalf("ReadVolume = (%d, %v, %v)", pct, muted, err)
		}
	}
}

func BenchmarkVocalizeDirectLoopback(b *testing.B) {
	addr, _, stop := startMockAliceServer(b)
	defer stop()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := Vocalize(ctx, addr, "Тест уведомления", true); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVocalizeWithConfig(b *testing.B) {
	_, port, stop := startMockAliceServer(b)
	defer stop()
	cfgPath := writePatchedQuasarCfg(b, map[string]int{"aliced": port})
	b.Setenv("QUASAR_CFG", cfgPath)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := Vocalize(ctx, "", "Тест уведомления", true); err != nil {
			b.Fatal(err)
		}
	}
}
