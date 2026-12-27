package device

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skrashevich/quasarc/protocol"
	"github.com/skrashevich/quasarc/station"
)

const (
	DefaultAliceIPCAddr   = "127.0.0.1:9875"
	DefaultIOHubAddr      = "127.0.0.1:9910"
	DefaultStereoPairAddr = "127.0.0.1:9921"
	maxVocalizeRunes      = 2000
)

func protoBytes(id uint64, body []byte) []byte {
	return (protocol.Frame{ID: id, WT: 2, Payload: body}).EncodeDirect()
}

func protoVarint(id, val uint64) []byte {
	out := protocol.AppendVarint(nil, id<<3)
	return protocol.AppendVarint(out, val)
}

func decodeVarint(b []byte) (uint64, bool) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, true
		}
	}
	return 0, false
}

func protoFixed32(id uint64, val uint32) []byte {
	out := protocol.AppendVarint(nil, id<<3|5)
	return binary.LittleEndian.AppendUint32(out, val)
}

func resolveServiceAddr(explicit, service, fallback string) string {
	if explicit != "" {
		return explicit
	}
	if _, ports, err := station.LoadConfig(""); err == nil {
		if port := ports[service]; port > 0 {
			return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		}
	}
	return fallback
}

func aliceCapabilityFrame(field uint64, payload []byte) protocol.Frame {
	body := append(protoBytes(7, []byte("AliceCapability")), protoBytes(field, payload)...)
	return protocol.Frame{ID: 210, WT: 2, Payload: body}
}

// BuildVocalizeFrames constructs the Quasar IPC frames for AliceCapability
// subscription, optional dialog cancellation, and START_VOCALIZE (method 18).
func BuildVocalizeFrames(text string, interrupt bool) ([]protocol.Frame, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("text is empty")
	}
	if utf8.RuneCountInString(text) > maxVocalizeRunes {
		return nil, fmt.Errorf("text exceeds %d characters", maxVocalizeRunes)
	}
	frames := []protocol.Frame{
		aliceCapabilityFrame(20, protoBytes(1, []byte("AliceCapability"))),
	}
	if interrupt {
		// CANCEL_DIALOG_AND_CLEAR_QUEUE = 6
		frames = append(frames, aliceCapabilityFrame(8, protoVarint(1, 6)))
	}
	// TVocalizeDirective: field 1 = text, field 2 = Append(1)
	dir := append(protoBytes(1, []byte(text)), protoVarint(2, 1)...)
	// START_VOCALIZE = 18, events = true (field 3 = 1), directive (field 13)
	req := protoVarint(1, 18)
	req = append(req, protoVarint(3, 1)...)
	req = append(req, protoBytes(13, dir)...)
	frames = append(frames, aliceCapabilityFrame(8, req))
	return frames, nil
}

// Vocalize speaks text through the local aliced AliceCapability IPC via quasarc/protocol.
func Vocalize(ctx context.Context, addr, text string, interrupt bool) error {
	addr = resolveServiceAddr(addr, "aliced", DefaultAliceIPCAddr)
	frames, err := BuildVocalizeFrames(text, interrupt)
	if err != nil {
		return err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect alice ipc %s: %w", addr, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	}
	bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
	for _, f := range frames {
		if err := bus.WriteFrame(f); err != nil {
			return fmt.Errorf("write alice ipc: %w", err)
		}
	}
	// Best-effort wait up to 1.5s for TTS_STARTED (6) or ON_ALICE_ERROR (4).
	_ = bus.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	for {
		f, err := bus.ReadFrame()
		if err != nil {
			return nil
		}
		if ev, ok := parseAliceEventCode(*f); ok {
			switch ev {
			case 6, 1: // TTS_STARTED or TTS_COMPLETED
				return nil
			case 4: // ON_ALICE_ERROR
				return errors.New("speaker voice service reported TTS error")
			}
		}
	}
}

func parseAliceEventCode(f protocol.Frame) (uint64, bool) {
	if f.ID != 3 && f.ID != 210 {
		return 0, false
	}
	var capName string
	var evBody []byte
	if err := protocol.WalkFields(f.Payload, func(part protocol.Frame) error {
		switch {
		case part.ID == 7 && part.WT == 2:
			capName = string(part.Payload)
		case part.ID == 18 && part.WT == 2:
			evBody = part.Payload
		}
		return nil
	}); err != nil {
		return 0, false
	}
	if f.ID == 210 && capName != "AliceCapability" {
		return 0, false
	}
	var code uint64
	var found bool
	_ = protocol.WalkFields(evBody, func(part protocol.Frame) error {
		if part.ID == 1 && part.WT == 0 {
			if v, ok := decodeVarint(part.Payload); ok {
				code = v
				found = true
			}
		}
		return nil
	})
	return code, found
}

// BuildSilentVolumeFrame constructs an iohub_clients volume_set directive with
// IgnoreAnswer=true and IsLedSilent=true (silent volume adjustment without waking the LED ring).
func BuildSilentVolumeFrame(percent int) protocol.Frame {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	payload := protoFixed32(1, math.Float32bits(float32(percent)))
	payload = append(payload, protoVarint(2, 0)...)    // Mode = Default
	payload = append(payload, protoVarint(3, 1000)...) // Source = ESourceOther

	dir := protoBytes(1, []byte("client_action"))
	dir = append(dir, protoBytes(2, []byte("volume_set"))...)
	dir = append(dir, protoVarint(4, 1)...) // IgnoreAnswer = true
	dir = append(dir, protoVarint(8, 1)...) // IsLedSilent = true
	dir = append(dir, protoBytes(15, payload)...)

	ioCmd := protoBytes(95, protoBytes(1, protoBytes(1, dir)))
	return protocol.Frame{ID: 88, WT: 2, Payload: ioCmd}
}

// SetVolumeSilent adjusts the logical Quasar volume (0..100%) silently via iohub_clients
// using quasarc/protocol, falling back to quasarc/station.SetVolume on Station Max builds.
func SetVolumeSilent(ctx context.Context, addr string, percent int) error {
	if addr == "" {
		if _, ports, err := station.LoadConfig(""); err == nil {
			if ports["iohub_clients"] == 0 && ports["volume_setd"] != 0 {
				_, err := station.SetVolume(ctx, percent)
				return err
			}
			if p := ports["iohub_clients"]; p > 0 {
				addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
			}
		}
	}
	if addr == "" {
		addr = DefaultIOHubAddr
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect iohub %s: %w", addr, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	}
	frame := BuildSilentVolumeFrame(percent)
	bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
	if err := bus.WriteFrame(frame); err != nil {
		return fmt.Errorf("write volume_set: %w", err)
	}
	return nil
}

// ParseVolumeFrame decodes a Quasar StereoPair (field 198 -> 1 -> 11) volume snapshot.
func ParseVolumeFrame(f protocol.Frame) (percent int, muted bool, ok bool) {
	if f.ID != 198 {
		return 0, false, false
	}
	data := f.Payload
	for _, id := range []uint64{1, 11} {
		var child []byte
		if err := protocol.WalkFields(data, func(part protocol.Frame) error {
			if part.ID == id && part.WT == 2 {
				child = part.Payload
			}
			return nil
		}); err != nil || child == nil {
			return 0, false, false
		}
		data = child
	}
	var hasPct, hasMute bool
	var pctFloat float32
	if err := protocol.WalkFields(data, func(part protocol.Frame) error {
		switch {
		case part.ID == 6 && part.WT == 5 && len(part.Payload) == 4:
			pctFloat = math.Float32frombits(binary.LittleEndian.Uint32(part.Payload))
			hasPct = true
		case part.ID == 3 && part.WT == 0:
			if v, ok := decodeVarint(part.Payload); ok {
				muted = v != 0
				hasMute = true
			}
		}
		return nil
	}); err != nil || (!hasPct && !hasMute) {
		return 0, false, false
	}
	p := int(math.Round(float64(pctFloat)))
	if p < 0 {
		p = 0
	}
	if p > 100 {
		p = 100
	}
	if muted {
		p = 0
	}
	return p, muted, true
}

// ReadVolume reads the speaker's logical playback volume. When addr is empty,
// delegates directly to github.com/skrashevich/quasarc/station.Volume (supports
// both Linux Stations via stereo_pair and Android Station Max via volume_setd).
func ReadVolume(ctx context.Context, addr string) (int, bool, error) {
	if addr == "" {
		pct, err := station.Volume(ctx)
		if err != nil {
			return 0, false, err
		}
		p := int(math.Round(pct))
		return p, p == 0, nil
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, false, fmt.Errorf("connect stereo_pair %s: %w", addr, err)
	}
	defer conn.Close()
	deadline := time.Now().Add(1500 * time.Millisecond)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
	for range 16 {
		f, err := bus.ReadFrame()
		if err != nil {
			return 0, false, fmt.Errorf("read volume state: %w", err)
		}
		if pct, muted, ok := ParseVolumeFrame(*f); ok {
			return pct, muted, nil
		}
	}
	return 0, false, errors.New("volume state not received")
}
