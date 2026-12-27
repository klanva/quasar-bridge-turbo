package device

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	DefaultAliceIPCAddr  = "127.0.0.1:9875"
	DefaultIOHubAddr     = "127.0.0.1:9910"
	DefaultStereoPairAddr = "127.0.0.1:9921"
	maxVocalizeRunes     = 2000
	maxIPCFrameSize      = 512 * 1024
)

func appendVarintField(b []byte, num protowire.Number, v uint64) []byte {
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func appendBytesField(b []byte, num protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func appendFixed32Field(b []byte, num protowire.Number, v uint32) []byte {
	b = protowire.AppendTag(b, num, protowire.Fixed32Type)
	return protowire.AppendFixed32(b, v)
}

func frameIPC(payload []byte) []byte {
	out := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(out[:4], uint32(len(payload)))
	copy(out[4:], payload)
	return out
}

func aliceRPCFrame(field protowire.Number, payload []byte) []byte {
	var remote []byte
	remote = appendBytesField(remote, 7, []byte("AliceCapability"))
	remote = appendBytesField(remote, field, payload)
	var env []byte
	env = appendBytesField(env, 252, remote)
	env = appendVarintField(env, 253, 210)
	return frameIPC(env)
}

// EncodeVocalizeFrames returns the framed protobuf IPC messages for AliceCapability
// subscription, optional dialog cancellation, and START_VOCALIZE (method 18).
func EncodeVocalizeFrames(text string, interrupt bool) ([]byte, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("text is empty")
	}
	if utf8.RuneCountInString(text) > maxVocalizeRunes {
		return nil, fmt.Errorf("text exceeds %d characters", maxVocalizeRunes)
	}
	var out []byte
	sub := appendBytesField(nil, 1, []byte("AliceCapability"))
	out = append(out, aliceRPCFrame(20, sub)...)
	if interrupt {
		// CANCEL_DIALOG_AND_CLEAR_QUEUE = 6
		out = append(out, aliceRPCFrame(8, appendVarintField(nil, 1, 6))...)
	}
	// TVocalizeDirective: field 1 = text, field 2 = Append(1)
	var dir []byte
	dir = appendBytesField(dir, 1, []byte(text))
	dir = appendVarintField(dir, 2, 1)
	// START_VOCALIZE = 18, events = true (field 3 = 1), directive (field 13)
	var req []byte
	req = appendVarintField(req, 1, 18)
	req = appendVarintField(req, 3, 1)
	req = appendBytesField(req, 13, dir)
	out = append(out, aliceRPCFrame(8, req)...)
	return out, nil
}

// Vocalize speaks text through the speaker's local maind AliceCapability IPC (127.0.0.1:9875).
// It waits briefly for TTS_STARTED confirmation (event=6) or returns cleanly once dispatched.
func Vocalize(ctx context.Context, addr, text string, interrupt bool) error {
	if addr == "" {
		addr = DefaultAliceIPCAddr
	}
	frames, err := EncodeVocalizeFrames(text, interrupt)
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
	if _, err := conn.Write(frames); err != nil {
		return fmt.Errorf("write alice ipc: %w", err)
	}
	// Best-effort wait up to 1.5s for TTS_STARTED (6) or ON_ALICE_ERROR (4).
	_ = conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	var lenBuf [4]byte
	for {
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			// Timeout after successful write is non-fatal on firmware variants that
			// do not emit TTS_STARTED back over unsubscribed IPC sockets.
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil
			}
			return nil
		}
		sz := binary.LittleEndian.Uint32(lenBuf[:])
		if sz == 0 || sz > maxIPCFrameSize {
			return nil
		}
		buf := make([]byte, sz)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return nil
		}
		if ev, ok := parseAliceEventCode(buf); ok {
			switch ev {
			case 6, 1: // TTS_STARTED or TTS_COMPLETED
				return nil
			case 4: // ON_ALICE_ERROR
				return errors.New("speaker voice service reported TTS error")
			}
		}
	}
}

func parseAliceEventCode(env []byte) (uint64, bool) {
	var tag uint64
	var remote []byte
	for b := env; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, false
		}
		b = b[n:]
		switch {
		case num == 253 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0, false
			}
			tag = v
			b = b[m:]
		case num == 252 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return 0, false
			}
			remote = v
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return 0, false
			}
			b = b[m:]
		}
	}
	if len(remote) == 0 || (tag != 3 && tag != 210) {
		return 0, false
	}
	var capName string
	var evBody []byte
	for b := remote; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, false
		}
		b = b[n:]
		switch {
		case num == 7 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return 0, false
			}
			capName = string(v)
			b = b[m:]
		case num == 18 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return 0, false
			}
			evBody = v
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return 0, false
			}
			b = b[m:]
		}
	}
	if tag == 210 && capName != "AliceCapability" {
		return 0, false
	}
	for b := evBody; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, false
		}
		b = b[n:]
		if num == 1 && typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0, false
			}
			return v, true
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return 0, false
		}
		b = b[m:]
	}
	return 0, false
}

// EncodeSilentVolumeFrames builds both direct (field 88) and SharedMessage (field 252/253=88)
// silent volume_set frames for Quasar iohub_clients (127.0.0.1:9910).
func EncodeSilentVolumeFrames(percent int) []byte {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	var payload []byte
	payload = appendFixed32Field(payload, 1, math.Float32bits(float32(percent)))
	payload = appendVarintField(payload, 2, 0)    // Mode = Default
	payload = appendVarintField(payload, 3, 1000) // Source = ESourceOther

	var dir []byte
	dir = appendBytesField(dir, 1, []byte("client_action"))
	dir = appendBytesField(dir, 2, []byte("volume_set"))
	dir = appendVarintField(dir, 4, 1) // IgnoreAnswer = true
	dir = appendVarintField(dir, 8, 1) // IsLedSilent = true
	dir = appendBytesField(dir, 15, payload)

	dirList := appendBytesField(nil, 1, dir)
	extDirs := appendBytesField(nil, 1, dirList)
	ioCmd := appendBytesField(nil, 95, extDirs)

	direct := frameIPC(appendBytesField(nil, 88, ioCmd))
	var wrappedEnv []byte
	wrappedEnv = appendBytesField(wrappedEnv, 252, ioCmd)
	wrappedEnv = appendVarintField(wrappedEnv, 253, 88)
	wrapped := frameIPC(wrappedEnv)

	return append(direct, wrapped...)
}

// SetVolumeSilent sets the logical Quasar volume (0..100%) silently via iohub_clients (127.0.0.1:9910).
func SetVolumeSilent(ctx context.Context, addr string, percent int) error {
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
	if _, err := conn.Write(EncodeSilentVolumeFrames(percent)); err != nil {
		return fmt.Errorf("write volume_set: %w", err)
	}
	return nil
}

// ParseVolumeFrame parses a Quasar StereoPair (field 198 -> 1 -> 11 VolumeManager.State) frame.
func ParseVolumeFrame(frame []byte) (percent int, muted bool, ok bool) {
	var spBody []byte
	var msgType uint64
	var f252 []byte
	for b := frame; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, false, false
		}
		b = b[n:]
		switch {
		case num == 198 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return 0, false, false
			}
			spBody = v
			b = b[m:]
		case num == 252 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return 0, false, false
			}
			f252 = v
			b = b[m:]
		case num == 253 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0, false, false
			}
			msgType = v
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return 0, false, false
			}
			b = b[m:]
		}
	}
	if len(spBody) == 0 && msgType == 198 {
		spBody = f252
	}
	if len(spBody) == 0 {
		return 0, false, false
	}
	stateBody := findBytesField(spBody, 1)
	if len(stateBody) == 0 {
		return 0, false, false
	}
	volBody := findBytesField(stateBody, 11)
	if len(volBody) == 0 {
		return 0, false, false
	}
	var hasPct, hasMute bool
	var pctFloat float32
	for b := volBody; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, false, false
		}
		b = b[n:]
		switch {
		case num == 6 && typ == protowire.Fixed32Type:
			v, m := protowire.ConsumeFixed32(b)
			if m < 0 {
				return 0, false, false
			}
			pctFloat = math.Float32frombits(v)
			hasPct = true
			b = b[m:]
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0, false, false
			}
			muted = v != 0
			hasMute = true
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return 0, false, false
			}
			b = b[m:]
		}
	}
	if !hasPct && !hasMute {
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

func findBytesField(msg []byte, target protowire.Number) []byte {
	for b := msg; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil
		}
		b = b[n:]
		if num == target && typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil
			}
			return v
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return nil
		}
		b = b[m:]
	}
	return nil
}

// ReadVolume connects to Quasar stereo_pair (127.0.0.1:9921) and reads the current logical volume.
func ReadVolume(ctx context.Context, addr string) (int, bool, error) {
	if addr == "" {
		addr = DefaultStereoPairAddr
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
	var lenBuf [4]byte
	for range 16 {
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return 0, false, fmt.Errorf("read volume state: %w", err)
		}
		sz := binary.LittleEndian.Uint32(lenBuf[:])
		if sz == 0 || sz > maxIPCFrameSize {
			return 0, false, errors.New("invalid ipc frame length")
		}
		buf := make([]byte, sz)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return 0, false, err
		}
		if pct, muted, ok := ParseVolumeFrame(buf); ok {
			return pct, muted, nil
		}
	}
	return 0, false, errors.New("volume state not received")
}
