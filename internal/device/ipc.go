package device

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	DefaultAliceIPCAddr   = "127.0.0.1:9875"
	DefaultIOHubAddr      = "127.0.0.1:9910"
	DefaultStereoPairAddr = "127.0.0.1:9921"
	maxVocalizeRunes      = 2000

	fieldEnvelopePayload = 252
	fieldEnvelopeID      = 253
	ipcMaxPayload      = 1 << 22
	ipcReadBufSize     = 4096
	ipcDialTimeout     = 500 * time.Millisecond
	vocalizeAckTimeout = 400 * time.Millisecond
	readVolumeTimeout  = 500 * time.Millisecond
)

// Frame is a Quasar IPC bus message compatible with github.com/skrashevich/quasarc/protocol.Frame.
type Frame struct {
	ID      uint64
	WT      uint64
	Payload []byte
}

func appendVarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func decodeVarintLen(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		if i == 9 && b[i] > 1 {
			return 0, 0
		}
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}

func decodeVarint(b []byte) (uint64, bool) {
	v, n := decodeVarintLen(b)
	return v, n != 0
}

func appendProtoBytes(dst []byte, id uint64, body []byte) []byte {
	dst = appendVarint(dst, id<<3|2)
	dst = appendVarint(dst, uint64(len(body)))
	return append(dst, body...)
}

func appendProtoVarint(dst []byte, id, val uint64) []byte {
	dst = appendVarint(dst, id<<3)
	return appendVarint(dst, val)
}

func appendProtoFixed32(dst []byte, id uint64, val uint32) []byte {
	dst = appendVarint(dst, id<<3|5)
	return binary.LittleEndian.AppendUint32(dst, val)
}

func protoBytes(id uint64, body []byte) []byte {
	return appendProtoBytes(make([]byte, 0, len(body)+4), id, body)
}

func protoVarint(id, val uint64) []byte {
	return appendProtoVarint(make([]byte, 0, 12), id, val)
}

func protoFixed32(id uint64, val uint32) []byte {
	return appendProtoFixed32(make([]byte, 0, 8), id, val)
}

func skipWireBytes(b []byte, wt uint64) (int, error) {
	switch wt {
	case 0:
		_, n := decodeVarintLen(b)
		if n == 0 {
			return 0, errors.New("bad varint")
		}
		return n, nil
	case 1:
		if len(b) < 8 {
			return 0, errors.New("short fixed64")
		}
		return 8, nil
	case 2:
		l, n := decodeVarintLen(b)
		if n == 0 {
			return 0, errors.New("bad length")
		}
		if l > uint64(len(b)-n) {
			return 0, errors.New("length overrun")
		}
		return n + int(l), nil
	case 5:
		if len(b) < 4 {
			return 0, errors.New("short fixed32")
		}
		return 4, nil
	default:
		return 0, fmt.Errorf("unsupported wire type %d", wt)
	}
}

func walkFields(data []byte, visit func(Frame) error) error {
	for len(data) > 0 {
		key, n := decodeVarintLen(data)
		if n == 0 || key>>3 == 0 || key>>3 >= 1<<29 {
			return errors.New("invalid protobuf field")
		}
		data = data[n:]
		wt := key & 7
		size, err := skipWireBytes(data, wt)
		if err != nil {
			return err
		}
		value := data[:size]
		if wt == 2 {
			_, prefix := decodeVarintLen(value)
			value = value[prefix:]
		}
		if err := visit(Frame{ID: key >> 3, WT: wt, Payload: value}); err != nil {
			return err
		}
		data = data[size:]
	}
	return nil
}

// appendWireEnvelope appends a 4-byte LE length prefix followed by the
// {field 252: Payload, field 253: ID} Quasar Envelope frame directly into dst.
func appendWireEnvelope(dst []byte, id uint64, payload []byte) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0)
	dst = append(dst, 0xe2, 0x0f) // field 252, wire type 2
	dst = appendVarint(dst, uint64(len(payload)))
	dst = append(dst, payload...)
	dst = append(dst, 0xe8, 0x0f) // field 253, wire type 0 (253<<3 = 2024 = 0xe8, 0x0f)
	dst = appendVarint(dst, id)
	binary.LittleEndian.PutUint32(dst[start:start+4], uint32(len(dst)-start-4))
	return dst
}

// appendWireDirect appends a 4-byte LE length prefix followed by a Direct oneof frame.
func appendWireDirect(dst []byte, f Frame) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0)
	wt := f.WT
	if wt == 0 && len(f.Payload) == 0 {
		wt = 2
	}
	dst = appendVarint(dst, f.ID<<3|wt)
	if wt == 2 {
		dst = appendVarint(dst, uint64(len(f.Payload)))
	}
	dst = append(dst, f.Payload...)
	binary.LittleEndian.PutUint32(dst[start:start+4], uint32(len(dst)-start-4))
	return dst
}

func decodeEnvelope(b []byte) (Frame, error) {
	var f Frame
	f.WT = 2
	seen := false
	for len(b) > 0 {
		key, n := decodeVarintLen(b)
		if n == 0 {
			return f, errors.New("bad tag varint")
		}
		b = b[n:]
		fn, wt := key>>3, key&7
		switch {
		case fn == fieldEnvelopePayload && wt == 2:
			l, m := decodeVarintLen(b)
			if m == 0 {
				return f, errors.New("bad payload length")
			}
			b = b[m:]
			if l > uint64(len(b)) {
				return f, errors.New("payload length overrun")
			}
			f.Payload = b[:int(l)]
			b = b[int(l):]
			seen = true
		case fn == fieldEnvelopeID && wt == 0:
			v, m := decodeVarintLen(b)
			if m == 0 {
				return f, errors.New("bad id varint")
			}
			b = b[m:]
			f.ID = v
		default:
			k, err := skipWireBytes(b, wt)
			if err != nil {
				return f, err
			}
			b = b[k:]
		}
	}
	if !seen && f.ID == 0 {
		return f, errors.New("no field 252 and no id in message")
	}
	return f, nil
}

// ipcReader pools a 4 KiB bufio.Reader plus reusable header/payload scratch buffers.
type ipcReader struct {
	br  *bufio.Reader
	hdr [4]byte
	buf []byte
}

var ipcReaderPool = sync.Pool{
	New: func() any {
		return &ipcReader{
			br:  bufio.NewReaderSize(nil, ipcReadBufSize),
			buf: make([]byte, 0, 512),
		}
	},
}

func acquireIPCReader(r io.Reader) *ipcReader {
	ir := ipcReaderPool.Get().(*ipcReader)
	ir.br.Reset(r)
	return ir
}

func releaseIPCReader(ir *ipcReader) {
	ir.br.Reset(nil)
	if cap(ir.buf) > 16<<10 {
		ir.buf = make([]byte, 0, 512)
	}
	ipcReaderPool.Put(ir)
}

func (ir *ipcReader) readRawMessage() ([]byte, error) {
	if _, err := io.ReadFull(ir.br, ir.hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(ir.hdr[:])
	if n == 0 || n > ipcMaxPayload {
		return nil, fmt.Errorf("message length %d out of range", n)
	}
	if cap(ir.buf) < int(n) {
		ir.buf = make([]byte, int(n))
	} else {
		ir.buf = ir.buf[:int(n)]
	}
	if _, err := io.ReadFull(ir.br, ir.buf); err != nil {
		return nil, err
	}
	return ir.buf, nil
}

func (ir *ipcReader) readEnvelopeFrame() (Frame, error) {
	raw, err := ir.readRawMessage()
	if err != nil {
		return Frame{}, err
	}
	f, err := decodeEnvelope(raw)
	if err != nil {
		return Frame{}, fmt.Errorf("in %d byte message: %w", len(raw), err)
	}
	return f, nil
}

var ipcWriteBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 512)
		return &b
	},
}

// servicePorts holds pre-formatted loopback addresses parsed once from quasar.cfg.
type servicePorts struct {
	aliced       string
	iohubClients string
	stereoPair   string
	volumeSetd   string
}

var portCache struct {
	mu     sync.RWMutex
	loaded bool
	envKey string
	ports  servicePorts
}

var defaultQuasarCfgPaths = [...]string{
	"/system/vendor/quasar/quasar.cfg",
	"/vendor/quasar/quasar.cfg",
	"./quasar.cfg",
}

func loadQuasarPortsFromFile(path string) (servicePorts, error) {
	f, err := os.Open(path)
	if err != nil {
		return servicePorts{}, err
	}
	defer f.Close()
	ir := acquireIPCReader(f)
	defer releaseIPCReader(ir)
	return parseQuasarPorts(ir.br)
}

// parseQuasarPorts performs a single streaming pass over quasar.cfg using jsontext.Decoder,
// extracting only the 4 IPC service ports we need and skipping all other keys (including
// non-object top-level values such as capabilitySettingsStorageDir).
func parseQuasarPorts(r io.Reader) (servicePorts, error) {
	dec := jsontext.NewDecoder(r)
	tok, err := dec.ReadToken()
	if err != nil {
		return servicePorts{}, err
	}
	if tok.Kind() != '{' {
		return servicePorts{}, errors.New("quasar.cfg: expected top-level JSON object")
	}
	var ports servicePorts
	for dec.PeekKind() != '}' {
		kt, err := dec.ReadToken()
		if err != nil {
			return servicePorts{}, err
		}
		key := kt.String()
		var target *string
		switch key {
		case "aliced":
			target = &ports.aliced
		case "iohub_clients":
			target = &ports.iohubClients
		case "stereo_pair":
			target = &ports.stereoPair
		case "volume_setd":
			target = &ports.volumeSetd
		}
		if target == nil || dec.PeekKind() != '{' {
			if err := dec.SkipValue(); err != nil {
				return servicePorts{}, err
			}
			continue
		}
		if _, err := dec.ReadToken(); err != nil { // '{'
			return servicePorts{}, err
		}
		for dec.PeekKind() != '}' {
			ft, err := dec.ReadToken()
			if err != nil {
				return servicePorts{}, err
			}
			if ft.String() == "port" && dec.PeekKind() == '0' {
				pt, err := dec.ReadToken()
				if err != nil {
					return servicePorts{}, err
				}
				if p, err := pt.Int(); err == nil && p > 0 && p < 65536 {
					*target = "127.0.0.1:" + strconv.Itoa(int(p))
				}
			} else {
				if err := dec.SkipValue(); err != nil {
					return servicePorts{}, err
				}
			}
		}
		if _, err := dec.ReadToken(); err != nil { // '}'
			return servicePorts{}, err
		}
	}
	return ports, nil
}

func discoverQuasarPorts(envPath string) servicePorts {
	if envPath != "" {
		ports, err := loadQuasarPortsFromFile(envPath)
		if err == nil {
			return ports
		}
		return servicePorts{}
	}
	for _, candidate := range defaultQuasarCfgPaths {
		ports, err := loadQuasarPortsFromFile(candidate)
		if err == nil {
			return ports
		}
	}
	return servicePorts{}
}

func cachedQuasarPorts() servicePorts {
	envKey := os.Getenv("QUASAR_CFG")
	portCache.mu.RLock()
	if portCache.loaded && portCache.envKey == envKey {
		ports := portCache.ports
		portCache.mu.RUnlock()
		return ports
	}
	portCache.mu.RUnlock()

	ports := discoverQuasarPorts(envKey)

	portCache.mu.Lock()
	portCache.envKey = envKey
	portCache.ports = ports
	portCache.loaded = true
	portCache.mu.Unlock()
	return ports
}

func resolveServiceAddr(explicit, service, fallback string) string {
	if explicit != "" {
		return explicit
	}
	ports := cachedQuasarPorts()
	switch service {
	case "aliced":
		if ports.aliced != "" {
			return ports.aliced
		}
	case "iohub_clients":
		if ports.iohubClients != "" {
			return ports.iohubClients
		}
	case "stereo_pair":
		if ports.stereoPair != "" {
			return ports.stereoPair
		}
	case "volume_setd":
		if ports.volumeSetd != "" {
			return ports.volumeSetd
		}
	}
	return fallback
}

// Precomputed constant payloads and wire frames (zero runtime allocation).
var (
	aliceCapabilityNameBytes = []byte("AliceCapability")

	vocalizeSubscribePayload = append(
		protoBytes(7, aliceCapabilityNameBytes),
		protoBytes(20, protoBytes(1, aliceCapabilityNameBytes))...,
	)
	vocalizeCancelPayload = append(
		protoBytes(7, aliceCapabilityNameBytes),
		protoBytes(8, protoVarint(1, 6))...,
	)
	vocalizeSubscribeWire          = appendWireEnvelope(nil, 210, vocalizeSubscribePayload)
	vocalizeSubscribeAndCancelWire = appendWireEnvelope(append([]byte(nil), vocalizeSubscribeWire...), 210, vocalizeCancelPayload)

	silentVolumePayloadTemplate     [50]byte
	silentVolumePayloadFloatOffset  int
	silentVolumeWireTemplate        [60]byte
	silentVolumeWireFloatOffset     int
)

func init() {
	const sentinel = uint32(0x12345678)
	payload := appendProtoFixed32(make([]byte, 0, 10), 1, sentinel)
	payload = appendProtoVarint(payload, 2, 0)    // Mode = Default
	payload = appendProtoVarint(payload, 3, 1000) // Source = ESourceOther

	dir := appendProtoBytes(make([]byte, 0, 43), 1, []byte("client_action"))
	dir = appendProtoBytes(dir, 2, []byte("volume_set"))
	dir = appendProtoVarint(dir, 4, 1) // IgnoreAnswer = true
	dir = appendProtoVarint(dir, 8, 1) // IsLedSilent = true
	dir = appendProtoBytes(dir, 15, payload)

	inner1 := appendProtoBytes(make([]byte, 0, 45), 1, dir)
	inner2 := appendProtoBytes(make([]byte, 0, 47), 1, inner1)
	ioCmd := appendProtoBytes(make([]byte, 0, 50), 95, inner2)
	if len(ioCmd) != len(silentVolumePayloadTemplate) {
		panic("unexpected silent volume payload length")
	}
	copy(silentVolumePayloadTemplate[:], ioCmd)

	wire := appendWireEnvelope(make([]byte, 0, 60), 88, ioCmd)
	if len(wire) != len(silentVolumeWireTemplate) {
		panic("unexpected silent volume wire length")
	}
	copy(silentVolumeWireTemplate[:], wire)

	var marker [4]byte
	binary.LittleEndian.PutUint32(marker[:], sentinel)
	silentVolumePayloadFloatOffset = bytes.Index(silentVolumePayloadTemplate[:], marker[:])
	silentVolumeWireFloatOffset = bytes.Index(silentVolumeWireTemplate[:], marker[:])
	if silentVolumePayloadFloatOffset < 0 || silentVolumeWireFloatOffset < 0 {
		panic("silent volume sentinel not found")
	}
}

func appendAliceVocalizePayload(dst []byte, text string) []byte {
	// TVocalizeDirective: field 1 = text, field 2 = Append(1)
	dirLen := 1 + varintSize(uint64(len(text))) + len(text) + 2
	// START_VOCALIZE = 18 (2B), events = true (2B), field 13 = dir
	reqLen := 4 + 1 + varintSize(uint64(dirLen)) + dirLen

	dst = appendProtoBytes(dst, 7, aliceCapabilityNameBytes)
	dst = appendVarint(dst, 8<<3|2)
	dst = appendVarint(dst, uint64(reqLen))
	dst = appendProtoVarint(dst, 1, 18)
	dst = appendProtoVarint(dst, 3, 1)
	dst = appendVarint(dst, 13<<3|2)
	dst = appendVarint(dst, uint64(dirLen))
	dst = appendVarint(dst, 1<<3|2)
	dst = appendVarint(dst, uint64(len(text)))
	dst = append(dst, text...)
	dst = appendProtoVarint(dst, 2, 1)
	return dst
}

func varintSize(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// BuildVocalizeFrames constructs the Quasar IPC frames for AliceCapability
// subscription, optional dialog cancellation, and START_VOCALIZE (method 18).
func BuildVocalizeFrames(text string, interrupt bool) ([]Frame, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("text is empty")
	}
	if utf8.RuneCountInString(text) > maxVocalizeRunes {
		return nil, fmt.Errorf("text exceeds %d characters", maxVocalizeRunes)
	}
	n := 2
	if interrupt {
		n = 3
	}
	frames := make([]Frame, 0, n)
	frames = append(frames, Frame{ID: 210, WT: 2, Payload: vocalizeSubscribePayload})
	if interrupt {
		frames = append(frames, Frame{ID: 210, WT: 2, Payload: vocalizeCancelPayload})
	}
	payload := appendAliceVocalizePayload(make([]byte, 0, len(text)+48), text)
	frames = append(frames, Frame{ID: 210, WT: 2, Payload: payload})
	return frames, nil
}

func watchContextClose(ctx context.Context, conn net.Conn) func() {
	if ctx.Done() == nil {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func() { stop() }
}

// Vocalize speaks text through the local aliced AliceCapability IPC.
func Vocalize(ctx context.Context, addr, text string, interrupt bool) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("text is empty")
	}
	if utf8.RuneCountInString(text) > maxVocalizeRunes {
		return fmt.Errorf("text exceeds %d characters", maxVocalizeRunes)
	}
	addr = resolveServiceAddr(addr, "aliced", DefaultAliceIPCAddr)

	d := net.Dialer{Timeout: ipcDialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect alice ipc %s: %w", addr, err)
	}
	defer conn.Close()
	defer watchContextClose(ctx, conn)()

	deadline := time.Now().Add(4 * time.Second)
	if dl, ok := ctx.Deadline(); ok {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	// Coalesce subscribe (+ optional cancel) + START_VOCALIZE into one write(2) syscall.
	wbufPtr := ipcWriteBufPool.Get().(*[]byte)
	wbuf := (*wbufPtr)[:0]
	if interrupt {
		wbuf = append(wbuf, vocalizeSubscribeAndCancelWire...)
	} else {
		wbuf = append(wbuf, vocalizeSubscribeWire...)
	}
	// Reserve 4-byte length prefix + envelope header + START_VOCALIZE payload directly in wbuf.
	payloadStart := len(wbuf)
	// Build payload in a small tail slice, then wrap in place via temporary scratch?
	// Even cleaner: compute exact payload length first so zero extra buffer is needed!
	dirLen := 1 + varintSize(uint64(len(text))) + len(text) + 2
	reqLen := 4 + 1 + varintSize(uint64(dirLen)) + dirLen
	payloadLen := (1 + 1 + len(aliceCapabilityNameBytes)) + 1 + varintSize(uint64(reqLen)) + reqLen
	envLen := 2 + varintSize(uint64(payloadLen)) + payloadLen + 2 + varintSize(210)

	wbuf = binary.LittleEndian.AppendUint32(wbuf, uint32(envLen))
	wbuf = append(wbuf, 0xe2, 0x0f)
	wbuf = appendVarint(wbuf, uint64(payloadLen))
	wbuf = appendAliceVocalizePayload(wbuf, text)
	wbuf = append(wbuf, 0xe8, 0x0f)
	wbuf = appendVarint(wbuf, 210)
	_ = payloadStart

	_, writeErr := conn.Write(wbuf)
	if cap(wbuf) <= 16<<10 {
		*wbufPtr = wbuf[:0]
		ipcWriteBufPool.Put(wbufPtr)
	}
	if writeErr != nil {
		return fmt.Errorf("write alice ipc: %w", writeErr)
	}

	// Best-effort wait bounded by min(ctx.Deadline, vocalizeAckTimeout) for TTS_STARTED (6) or ON_ALICE_ERROR (4).
	ackDeadline := time.Now().Add(vocalizeAckTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(ackDeadline) {
		ackDeadline = dl
	}
	_ = conn.SetReadDeadline(ackDeadline)

	ir := acquireIPCReader(conn)
	defer releaseIPCReader(ir)
	for {
		f, err := ir.readEnvelopeFrame()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		if ev, ok := parseAliceEventCode(f); ok {
			switch ev {
			case 6, 1: // TTS_STARTED or TTS_COMPLETED
				return nil
			case 4: // ON_ALICE_ERROR
				return errors.New("speaker voice service reported TTS error")
			}
		}
	}
}

func parseAliceEventCode(f Frame) (uint64, bool) {
	if f.ID != 3 && f.ID != 210 {
		return 0, false
	}
	var capBytes []byte
	var evBody []byte
	if err := walkFields(f.Payload, func(part Frame) error {
		switch {
		case part.ID == 7 && part.WT == 2:
			capBytes = part.Payload
		case part.ID == 18 && part.WT == 2:
			evBody = part.Payload
		}
		return nil
	}); err != nil {
		return 0, false
	}
	if f.ID == 210 && !bytes.Equal(capBytes, aliceCapabilityNameBytes) {
		return 0, false
	}
	var code uint64
	var found bool
	_ = walkFields(evBody, func(part Frame) error {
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

func clampPercent(percent int) int {
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}

// BuildSilentVolumeFrame constructs an iohub_clients volume_set directive with
// IgnoreAnswer=true and IsLedSilent=true (silent volume adjustment without waking the LED ring).
func BuildSilentVolumeFrame(percent int) Frame {
	percent = clampPercent(percent)
	buf := make([]byte, len(silentVolumePayloadTemplate))
	copy(buf, silentVolumePayloadTemplate[:])
	binary.LittleEndian.PutUint32(
		buf[silentVolumePayloadFloatOffset:silentVolumePayloadFloatOffset+4],
		math.Float32bits(float32(percent)),
	)
	return Frame{ID: 88, WT: 2, Payload: buf}
}

// SetVolumeSilent adjusts the logical Quasar volume (0..100%) silently via iohub_clients,
// falling back to Station Max volume_setd when iohub_clients is absent.
func SetVolumeSilent(ctx context.Context, addr string, percent int) error {
	percent = clampPercent(percent)
	if addr == "" {
		ports := cachedQuasarPorts()
		if ports.iohubClients == "" && ports.volumeSetd != "" {
			_, err := maxVolume(ctx, ports.volumeSetd, &percent)
			return err
		}
		addr = ports.iohubClients
	}
	if addr == "" {
		addr = DefaultIOHubAddr
	}
	d := net.Dialer{Timeout: ipcDialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect iohub %s: %w", addr, err)
	}
	defer conn.Close()
	defer watchContextClose(ctx, conn)()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	}

	// Zero-allocation fixed 60-byte stack frame.
	wire := silentVolumeWireTemplate
	binary.LittleEndian.PutUint32(
		wire[silentVolumeWireFloatOffset:silentVolumeWireFloatOffset+4],
		math.Float32bits(float32(percent)),
	)
	if _, err := conn.Write(wire[:]); err != nil {
		return fmt.Errorf("write volume_set: %w", err)
	}
	return nil
}

// ParseVolumeFrame decodes a Quasar StereoPair (field 198 -> 1 -> 11) volume snapshot.
func ParseVolumeFrame(f Frame) (percent int, muted bool, ok bool) {
	if f.ID != 198 {
		return 0, false, false
	}
	data := f.Payload
	for _, id := range [2]uint64{1, 11} {
		var child []byte
		if err := walkFields(data, func(part Frame) error {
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
	if err := walkFields(data, func(part Frame) error {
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

// ReadVolume reads the speaker's logical playback volume (supports Linux Stations
// via stereo_pair and Android Station Max via volume_setd).
func ReadVolume(ctx context.Context, addr string) (int, bool, error) {
	if addr == "" {
		ports := cachedQuasarPorts()
		if ports.stereoPair == "" && ports.volumeSetd != "" {
			pct, err := maxVolume(ctx, ports.volumeSetd, nil)
			if err != nil {
				return 0, false, err
			}
			p := int(math.Round(pct))
			return p, p == 0, nil
		}
		addr = ports.stereoPair
		if addr == "" {
			addr = DefaultStereoPairAddr
		}
	}
	d := net.Dialer{Timeout: ipcDialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, false, fmt.Errorf("connect stereo_pair %s: %w", addr, err)
	}
	defer conn.Close()
	defer watchContextClose(ctx, conn)()

	deadline := time.Now().Add(readVolumeTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	ir := acquireIPCReader(conn)
	defer releaseIPCReader(ir)
	for {
		f, err := ir.readEnvelopeFrame()
		if err != nil {
			return 0, false, fmt.Errorf("read volume state: %w", err)
		}
		if pct, muted, ok := ParseVolumeFrame(f); ok {
			return pct, muted, nil
		}
	}
}

// maxVolume reads or sets Alice volume on Station Max (volume_setd, Direct framing).
func maxVolume(ctx context.Context, addr string, target *int) (float64, error) {
	d := net.Dialer{Timeout: ipcDialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	defer watchContextClose(ctx, conn)()

	deadline := time.Now().Add(8 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	ir := acquireIPCReader(conn)
	defer releaseIPCReader(ir)

	var wanted int
	if target != nil {
		wanted = (*target + 5) / 10
	}
	sent := false
	for {
		raw, err := ir.readRawMessage()
		if err != nil {
			return 0, fmt.Errorf("volume_setd: %w", err)
		}
		level := -1
		err = walkFields(raw, func(part Frame) error {
			if part.ID != 42 || part.WT != 2 {
				return nil
			}
			return walkFields(part.Payload, func(sub Frame) error {
				if sub.ID == 7 && sub.WT == 0 {
					v, ok := decodeVarint(sub.Payload)
					if !ok || v > 10 {
						return errors.New("volume_setd: invalid Alice volume level")
					}
					level = int(v)
				}
				return nil
			})
		})
		if err != nil {
			return 0, err
		}
		if level < 0 {
			continue
		}
		if target == nil || level == wanted {
			return float64(level * 10), nil
		}
		if !sent {
			var wire [16]byte
			body := [6]byte{8, byte(wanted * 10), 16, 100, 24, byte(wanted)}
			pkt := appendWireDirect(wire[:0], Frame{ID: 78, WT: 2, Payload: body[:]})
			if _, err := conn.Write(pkt); err != nil {
				return 0, err
			}
			sent = true
		}
	}
}
