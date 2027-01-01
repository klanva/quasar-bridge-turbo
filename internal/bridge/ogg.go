package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"time"
)

// defaultAudioLeadInFrames prepends 4 × 20ms (80ms) of standard Opus silence
// before the first live speech packet so cold speaker DAC / ALSA dmix buffers
// wake up cleanly without swallowing the opening syllables.
const defaultAudioLeadInFrames = 4

// oggSpeech joins independently synthesized Opus segments into one Ogg stream.
// Container timing follows RFC 7845; Opus frame durations follow RFC 6716.
// A Station ends playback on Ogg EOS as well as StreamControl.Close, so both
// must be delayed until the final segment. Never use this for pass-through audio.
type oggSpeech struct {
	pending          []byte
	hasPending       bool
	pendingSamples   uint64
	serial, sequence uint32
	granule          uint64
	leadInFrames     int
	head             []byte
	tags             []byte
	source           *oggSource
	trim             uint64
}
type oggSource struct {
	discardAudio   bool
	ended          bool
	buffer, packet []byte
	headers        int
	samples        uint64
}

// frameAudio builds a single-allocation [4-byte big-endian streamID][payload] frame.
func frameAudio(streamID uint32, payload []byte) []byte {
	buf := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(buf[:4], streamID)
	copy(buf[4:], payload)
	return buf
}

func (o *oggSpeech) next() { o.source = new(oggSource); o.trim = 0 }

// duration returns total audio duration encoded so far (including any held
// pending packet) on the 48 kHz Opus clock.
func (o *oggSpeech) duration() time.Duration {
	return time.Duration(o.granule+o.pendingSamples) * time.Second / 48000
}

// feedWithPrefix feeds raw Ogg bytes and directly builds a single-allocation
// [4-byte streamID][Ogg pages...] frame (returns nil if no output pages emitted).
func (o *oggSpeech) feedWithPrefix(streamID uint32, b []byte) ([]byte, error) {
	out, err := o.feedTo(nil, streamID, true, b)
	if err != nil || len(out) <= 4 {
		return nil, err
	}
	return out, nil
}

func (o *oggSpeech) feed(b []byte) ([]byte, error) {
	return o.feedTo(nil, 0, false, b)
}

func (o *oggSpeech) feedTo(out []byte, streamID uint32, withPrefix bool, b []byte) ([]byte, error) {
	if o.source == nil {
		o.next()
	}
	s := o.source
	if len(s.buffer)+len(b) > 2<<20 {
		return nil, errors.New("oversized Ogg input")
	}
	var src []byte
	fromInput := false
	if len(s.buffer) == 0 {
		src = b
		fromInput = true
	} else {
		s.buffer = append(s.buffer, b...)
		src = s.buffer
	}
	initOut := func() {
		if out != nil {
			return
		}
		if withPrefix {
			out = make([]byte, 4, 4+len(b)+64)
			binary.BigEndian.PutUint32(out[:4], streamID)
		} else {
			out = make([]byte, 0, len(b)+64)
		}
	}
	for len(src) >= 27 {
		p := src
		if string(p[:4]) != "OggS" || p[4] != 0 {
			return nil, errors.New("invalid Ogg page")
		}
		count := int(p[26])
		if len(p) < 27+count {
			break
		}
		size := 27 + count
		for _, n := range p[27 : 27+count] {
			size += int(n)
		}
		if len(p) < size {
			break
		}
		page := p[:size]
		if oggChecksum(page) != binary.LittleEndian.Uint32(page[22:26]) {
			return nil, errors.New("invalid Ogg checksum")
		}
		// UniProxy can return a chain of logical Opus streams for one
		// TtsGenerate, for example a sound followed by spoken text.
		if page[5]&2 != 0 && s.headers > 0 {
			if !s.ended || len(s.packet) != 0 {
				return nil, errors.New("new Opus segment before previous EOS")
			}
			s.headers = 0
			s.samples = 0
			o.trim = 0
		}
		if len(o.head) == 0 {
			o.serial = binary.LittleEndian.Uint32(page[14:18])
		}
		pos := 27 + count
		for _, n := range page[27 : 27+count] {
			seg := page[pos : pos+int(n)]
			pos += int(n)
			var packet []byte
			if len(s.packet) == 0 && n != 255 {
				// Fast path: 99% of Opus frames fit in a single lacing segment (<255 bytes).
				packet = seg
			} else {
				s.packet = append(s.packet, seg...)
				if len(s.packet) > 1<<20 {
					return nil, errors.New("oversized Ogg packet")
				}
				if n == 255 {
					continue
				}
				packet = s.packet
				s.packet = nil
			}
			if len(packet) > 65024 {
				return nil, errors.New("oversized Opus packet")
			}
			switch s.headers {
			case 0:
				if len(packet) < 19 || !bytes.HasPrefix(packet, []byte("OpusHead")) {
					return nil, errors.New("missing OpusHead")
				}
				if len(o.head) == 0 {
					o.head = bytes.Clone(packet)
					initOut()
					out = o.appendPage(out, packet, 2, 0)
				} else if packet[9] != o.head[9] || !bytes.Equal(packet[18:], o.head[18:]) {
					return nil, errors.New("incompatible Opus segments")
				}
			case 1:
				if !bytes.HasPrefix(packet, []byte("OpusTags")) {
					return nil, errors.New("missing OpusTags")
				}
				if len(o.tags) == 0 {
					o.tags = bytes.Clone(packet)
				}
				if o.sequence == 1 {
					initOut()
					out = o.appendPage(out, packet, 0, 0)
					if o.leadInFrames > 0 && !s.discardAudio {
						for range o.leadInFrames {
							o.granule += 960
							out = o.appendPage(out, []byte{0xf8, 0xff, 0xfe}, 0, o.granule)
						}
					}
				}
			default:
				samples, err := opusSamples(packet)
				if err != nil {
					return nil, err
				}
				if !s.discardAudio {
					s.samples += samples
					if o.hasPending {
						initOut()
						out = o.appendFlushPending(out, 0, 0)
					}
					o.pending = append(o.pending[:0], packet...)
					o.hasPending = true
					o.pendingSamples = samples
				}
			}
			s.headers++
		}
		s.ended = page[5]&4 != 0
		if s.ended && !s.discardAudio {
			end := binary.LittleEndian.Uint64(page[6:14])
			if end <= s.samples {
				o.trim = s.samples - end
			}
		}
		src = src[size:]
	}
	if fromInput {
		if len(src) > 0 {
			s.buffer = append(s.buffer[:0], src...)
		}
	} else if len(src) == 0 {
		s.buffer = s.buffer[:0]
	} else if len(src) < len(s.buffer) {
		n := copy(s.buffer, src)
		s.buffer = s.buffer[:n]
	}
	return out, nil
}
func (o *oggSpeech) endSource() error {
	if o.source == nil || len(o.source.buffer) != 0 || len(o.source.packet) != 0 || o.source.headers < 3 {
		return errors.New("incomplete Opus segment")
	}
	if o.trim > o.pendingSamples {
		return errors.New("unsupported Opus end trim")
	}
	return nil
}
func (o *oggSpeech) silence() []byte {
	return o.appendSilence(make([]byte, 0, 5*36))
}

func (o *oggSpeech) silenceWithPrefix(streamID uint32) []byte {
	out := make([]byte, 4, 4+5*36+64)
	binary.BigEndian.PutUint32(out[:4], streamID)
	return o.appendSilence(out)
}

func (o *oggSpeech) appendSilence(dst []byte) []byte {
	// RFC 6716: one 20ms CELT frame, with the standard Opus silence payload.
	out := o.appendFlushPending(dst, 0, 0)
	for range 5 {
		o.granule += 960
		out = o.appendPage(out, []byte{0xf8, 0xff, 0xfe}, 0, o.granule)
	}
	return out
}
func (o *oggSpeech) finish() []byte { return o.flushPending(4, o.trim) }
func (o *oggSpeech) finishSilence() []byte {
	out := o.appendFlushPending(nil, 0, 0)
	o.granule += 960
	return o.appendPage(out, []byte{0xf8, 0xff, 0xfe}, 4, o.granule)
}
func (o *oggSpeech) flushPending(flags byte, trim uint64) []byte {
	return o.appendFlushPending(nil, flags, trim)
}
func (o *oggSpeech) appendFlushPending(dst []byte, flags byte, trim uint64) []byte {
	if !o.hasPending {
		return dst
	}
	o.granule += o.pendingSamples
	dst = o.appendPage(dst, o.pending, flags, o.granule-trim)
	o.pending = o.pending[:0]
	o.hasPending = false
	o.pendingSamples = 0
	return dst
}
func (o *oggSpeech) page(packet []byte, flags byte, granule uint64) []byte {
	return o.appendPage(nil, packet, flags, granule)
}
func (o *oggSpeech) appendPage(dst []byte, packet []byte, flags byte, granule uint64) []byte {
	count := len(packet)/255 + 1
	if packet == nil {
		count = 0
	}
	pageLen := 27 + count + len(packet)
	start := len(dst)
	if cap(dst)-start < pageLen {
		grown := make([]byte, start, max(start+pageLen, cap(dst)*2))
		copy(grown, dst)
		dst = grown
	}
	dst = dst[:start+pageLen]
	b := dst[start:]
	b[0], b[1], b[2], b[3] = 'O', 'g', 'g', 'S'
	b[4] = 0
	b[5] = flags
	binary.LittleEndian.PutUint64(b[6:], granule)
	binary.LittleEndian.PutUint32(b[14:], o.serial)
	binary.LittleEndian.PutUint32(b[18:], o.sequence)
	b[22], b[23], b[24], b[25] = 0, 0, 0, 0
	o.sequence++
	b[26] = byte(count)
	for i := range count - 1 {
		b[27+i] = 255
	}
	if count > 0 {
		b[26+count] = byte(len(packet) % 255)
	}
	copy(b[27+count:], packet)
	binary.LittleEndian.PutUint32(b[22:], oggChecksum(b))
	return dst
}

var oggCRCTable4 = func() [4][256]uint32 {
	var t [4][256]uint32
	for i := range 256 {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[0][i] = r
	}
	for i := range 256 {
		c := t[0][i]
		for k := 1; k < 4; k++ {
			c = (c << 8) ^ t[0][byte(c>>24)]
			t[k][i] = c
		}
	}
	return t
}()

func oggCRCUpdate(crc uint32, b []byte) uint32 {
	i := 0
	for ; i+4 <= len(b); i += 4 {
		c := crc ^ (uint32(b[i])<<24 | uint32(b[i+1])<<16 | uint32(b[i+2])<<8 | uint32(b[i+3]))
		crc = oggCRCTable4[3][byte(c>>24)] ^
			oggCRCTable4[2][byte(c>>16)] ^
			oggCRCTable4[1][byte(c>>8)] ^
			oggCRCTable4[0][byte(c)]
	}
	for ; i < len(b); i++ {
		crc = (crc << 8) ^ oggCRCTable4[0][byte(crc>>24)^b[i]]
	}
	return crc
}

func oggChecksum(b []byte) uint32 {
	if len(b) < 26 {
		return oggCRCUpdate(0, b)
	}
	crc := oggCRCUpdate(0, b[:22])
	// Bytes 22..25 are treated as zero during Ogg CRC calculation.
	crc = oggCRCTable4[3][byte(crc>>24)] ^
		oggCRCTable4[2][byte(crc>>16)] ^
		oggCRCTable4[1][byte(crc>>8)] ^
		oggCRCTable4[0][byte(crc)]
	return oggCRCUpdate(crc, b[26:])
}
func opusSamples(p []byte) (uint64, error) {
	if len(p) == 0 {
		return 0, errors.New("empty Opus packet")
	}
	config := p[0] >> 3
	var frame uint64
	switch {
	case config >= 16:
		frame = 120 << uint(config&3)
	case config >= 12:
		frame = 480 << uint(config&1)
	default:
		frame = 480 << uint(config&3)
		if frame == 3840 {
			frame = 2880
		}
	}
	count := uint64(1)
	switch p[0] & 3 {
	case 1, 2:
		count = 2
	case 3:
		if len(p) < 2 {
			return 0, errors.New("short Opus frame count")
		}
		count = uint64(p[1] & 63)
	}
	if count == 0 || count*frame > 5760 {
		return 0, errors.New("invalid Opus duration")
	}
	return count * frame, nil
}
