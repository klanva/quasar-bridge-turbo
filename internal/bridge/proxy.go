package bridge

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/netproxy"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/encoding/protowire"
)

var (
	serverEventFieldNum       protowire.Number
	aliceResponseFieldNum     protowire.Number
	deferredAliceRespFieldNum protowire.Number
)

func init() {
	smDesc := (&server.TServerMessage{}).ProtoReflect().Descriptor()
	if f := smDesc.Fields().ByName("Event"); f != nil {
		serverEventFieldNum = f.Number()
	}
	evDesc := (&server.TServerMessage_TEvent{}).ProtoReflect().Descriptor()
	if f := evDesc.Fields().ByName("AliceResponse"); f != nil {
		aliceResponseFieldNum = f.Number()
	}
	if f := evDesc.Fields().ByName("DeferredAliceResponse"); f != nil {
		deferredAliceRespFieldNum = f.Number()
	}
}

// isDeliveredJournalCandidate peeks top-level protobuf tags without allocating
// so downSend skips full proto.Unmarshal on AsrResult, TtsSpeak, StreamControl,
// Push, and InputStartAck frames that trace.server(..., true) ignores.
func isDeliveredJournalCandidate(data []byte) bool {
	if len(data) > 4 && data[0] == 'A' && data[1] == 'A' && data[2] == 'P' && data[3] == 'I' {
		data = data[4:]
	}
	if serverEventFieldNum == 0 || (aliceResponseFieldNum == 0 && deferredAliceRespFieldNum == 0) {
		return true
	}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return false
		}
		data = data[n:]
		if num == serverEventFieldNum && typ == protowire.BytesType {
			evBytes, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return false
			}
			for len(evBytes) > 0 {
				eNum, eTyp, en := protowire.ConsumeTag(evBytes)
				if en < 0 {
					return false
				}
				evBytes = evBytes[en:]
				if eNum == aliceResponseFieldNum || eNum == deferredAliceRespFieldNum {
					return true
				}
				em := protowire.ConsumeFieldValue(eNum, eTyp, evBytes)
				if em < 0 {
					return false
				}
				evBytes = evBytes[em:]
			}
			return false
		}
		m := protowire.ConsumeFieldValue(num, typ, data)
		if m < 0 {
			return false
		}
		data = data[m:]
	}
	return false
}

type Proxy struct {
	Voice         func() (VoicePolicy, <-chan struct{})
	Journal       *journal.Writer
	Subscriptions *SubscriptionMonitor
	Upstream      string
	HTTPClient    *http.Client // Optional custom HTTP client/transport for upstream WebSocket dial.
	Observer      func(direction string, kind websocket.MessageType, data []byte)
	FrameObserver func(direction string, kind websocket.MessageType, data []byte, frame wire.Frame)
	NewSession    func(context.Context, Sender, Sender) Session
	OnConnect     func(context.Context)

	httpOnce   sync.Once
	httpClient *http.Client
	cacheOnce  sync.Once
	opusPrimer *opusPrimerCache
	fastAudio  *ttsAudioCache
}

func (p *Proxy) sharedAudioCaches() (*opusPrimerCache, *ttsAudioCache) {
	p.cacheOnce.Do(func() {
		p.opusPrimer = &opusPrimerCache{}
		p.fastAudio = newTTSAudioCache(maxFastAudioCacheEntries)
	})
	return p.opusPrimer, p.fastAudio
}

func (p *Proxy) upstreamHTTPClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	p.httpOnce.Do(func() {
		dialer := &net.Dialer{
			Timeout: 6 * time.Second,
			KeepAliveConfig: net.KeepAliveConfig{
				Enable:   true,
				Idle:     15 * time.Second,
				Interval: 3 * time.Second,
				Count:    3,
			},
			FallbackDelay: -1, // Skip Happy Eyeballs IPv6 probe stall on IPv4-first speakers.
		}
		p.httpClient = &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           netproxy.NewCachingDialer(dialer, 5*time.Minute),
				ForceAttemptHTTP2:     false, // WebSocket Upgrade requires HTTP/1.1.
				MaxIdleConns:          8,
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   6 * time.Second,
				ExpectContinueTimeout: 0,
				TLSClientConfig: &tls.Config{
					MinVersion:         tls.VersionTLS12,
					ClientSessionCache: tls.NewLRUClientSessionCache(32),
				},
			},
		}
	})
	return p.httpClient
}

type Sender func(context.Context, websocket.MessageType, []byte) error
type Session interface {
	Client(context.Context, websocket.MessageType, []byte) error
	Server(context.Context, websocket.MessageType, []byte) error
	Close()
}
type frameSession interface {
	ClientFrame(context.Context, websocket.MessageType, []byte, wire.Frame) error
	ServerFrame(context.Context, websocket.MessageType, []byte, wire.Frame) error
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(p.Upstream)
	if err != nil || u.Host == "" {
		http.Error(w, "invalid upstream", http.StatusBadGateway)
		return
	}
	if r.URL.RawQuery != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += r.URL.RawQuery
	}
	headers := r.Header.Clone()
	for _, key := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol"} {
		headers.Del(key)
	}
	var protocols []string
	for value := range strings.SplitSeq(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			protocols = append(protocols, value)
		}
	}
	var policy VoicePolicy
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	if p.Voice != nil && p.NewSession != nil {
		var changed <-chan struct{}
		policy, changed = p.Voice()
		policy = policy.Prepare()
		go func() {
			select {
			case <-changed:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	if policy.Offline() {
		down, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: protocols, OriginPatterns: []string{u.Hostname()}})
		if err != nil {
			return
		}
		defer down.CloseNow()
		down.SetReadLimit(8 << 20)
		session := p.NewSession(ctx, func(context.Context, websocket.MessageType, []byte) error { return nil }, down.Write)
		defer session.Close()
		if n, ok := session.(*Native); ok {
			n.voice = policy
			primer, fastAudio := p.sharedAudioCaches()
			n.opusPrimer = primer
			n.fastAudio = fastAudio
		}
		for {
			k, data, err := down.Read(ctx)
			if err != nil || session.Client(ctx, k, data) != nil {
				return
			}
		}
	}
	if p.OnConnect != nil {
		p.OnConnect(r.Context())
	}
	dialCtx, dialCancel := context.WithTimeout(r.Context(), 15*time.Second)
	up, _, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{
		HTTPClient:   p.upstreamHTTPClient(),
		HTTPHeader:   headers,
		Subprotocols: protocols,
	})
	dialCancel()
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer up.CloseNow()
	var selected []string
	if proto := up.Subprotocol(); proto != "" {
		selected = []string{proto}
	}
	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: selected, OriginPatterns: []string{u.Hostname()}})
	if err != nil {
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(8 << 20)
	up.SetReadLimit(8 << 20)
	var session Session
	var nativeSession *Native
	var private privatePrompts
	var trace *conversation
	downSend := Sender(down.Write)
	if p.Journal != nil {
		p.Journal.EnableAsync()
		trace = newConversation(p.Journal)
		if p.NewSession != nil {
			trace.initialRoute = ""
		}
		downSend = func(ctx context.Context, k websocket.MessageType, data []byte) error {
			if err := down.Write(ctx, k, data); err != nil {
				return err
			}
			if trace.writer.Enabled() && !isRawBinaryStreamFrame(k, data) && isDeliveredJournalCandidate(data) && !private.hidden(data, wire.ServerToClient) {
				trace.server(data, true)
			}
			return nil
		}
	}
	if p.NewSession != nil {
		session = p.NewSession(ctx, up.Write, downSend)
		if n, ok := session.(*Native); ok {
			nativeSession = n
			n.voice = policy
			primer, fastAudio := p.sharedAudioCaches()
			n.opusPrimer = primer
			n.fastAudio = fastAudio
			if trace != nil {
				n.OnRoute = trace.route
				n.onLocalText = func(id, text string) {
					trace.emit(id, journal.Event{Event: "transcript", Kind: "AsrResult", Text: text})
				}
			}
		}
	}
	if p.Subscriptions != nil {
		session = p.Subscriptions.NewSession(up.Write, downSend, session)
	}
	if session != nil {
		defer session.Close()
	}
	fastSession, _ := session.(frameSession)
	copyMessages := func(dst, src *websocket.Conn, direction string) {
		defer cancel()
		dir := wire.ServerToClient
		if direction == "client" {
			dir = wire.ClientToServer
		}
		for {
			kind, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			rawAudio := isRawBinaryStreamFrame(kind, data)
			if rawAudio {
				visible := !(direction == "client" && policy.privateInput())
				if visible && p.Observer != nil && p.FrameObserver == nil {
					if !private.hiddenFrame(data, dir, wire.Frame{Raw: data}) {
						p.Observer(direction, kind, data)
					}
				}
				if session != nil {
					if direction == "client" {
						if nativeSession != nil {
							err = nativeSession.Client(ctx, kind, data)
						} else {
							err = session.Client(ctx, kind, data)
						}
					} else {
						if nativeSession != nil {
							err = nativeSession.Server(ctx, kind, data)
						} else {
							err = session.Server(ctx, kind, data)
						}
					}
					if err != nil {
						return
					}
					continue
				}
				send := Sender(dst.Write)
				if direction == "server" {
					send = downSend
				}
				if err := send(ctx, kind, data); err != nil {
					return
				}
				continue
			}

			// Decode non-audio protobuf frames ONCE and share across journal, observer,
			// subscription monitor, and native session (cuts ARM64 decode CPU ~3.5x).
			decoded := wire.Decode(data, dir)
			visible := true
			if direction == "client" && policy.privateInput() {
				switch decoded.Kind() {
				case "VoiceInput", "SpeechInput", "LogSpotter", "MatchedUser", "opaque":
					visible = false
				}
			}
			// Register/check private confirmation speech BEFORE forwarding so upstream
			// replies cannot race registration; costs 1 atomic load when inactive.
			hidden := private.hiddenFrame(data, dir, decoded)
			if !hidden {
				if trace != nil {
					if direction == "client" {
						trace.clientFrame(decoded)
					} else {
						trace.serverFrame(decoded, false)
					}
				}
				if visible && p.Observer != nil && p.FrameObserver == nil {
					p.Observer(direction, kind, data)
				}
			}
			if session != nil {
				if fastSession != nil {
					if direction == "client" {
						err = fastSession.ClientFrame(ctx, kind, data, decoded)
					} else {
						err = fastSession.ServerFrame(ctx, kind, data, decoded)
					}
				} else if direction == "client" {
					err = session.Client(ctx, kind, data)
				} else {
					err = session.Server(ctx, kind, data)
				}
			} else {
				send := Sender(dst.Write)
				if direction == "server" {
					send = downSend
				}
				err = send(ctx, kind, data)
			}
			// Run heavy FrameObserver (packet cloning + stderr slog) AFTER forwarding
			// so logging never adds latency before the frame leaves the socket.
			if !hidden && visible && p.FrameObserver != nil {
				p.FrameObserver(direction, kind, data, decoded)
			}
			if err != nil {
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { copyMessages(up, down, "client") })
	wg.Go(func() { copyMessages(down, up, "server") })
	wg.Wait()
}

// isRawBinaryStreamFrame identifies UniProxy binary audio stream frames:
// either [4-byte streamID]["OggS"...] or any binary frame whose 4-byte
// big-endian header is a small UniProxy stream ID (1..65535, i.e. 0x00000001..0x0000FFFF).
// Never matches "AAPI" (0x41415049) or valid bare protobuf (field 0 tag 0x00 is illegal),
// so hot-path handlers skip failing protobuf unmarshals on mic/TTS/continuation packets.
func isRawBinaryStreamFrame(k websocket.MessageType, data []byte) bool {
	if k != websocket.MessageBinary {
		return false
	}
	if len(data) >= 8 && data[4] == 'O' && data[5] == 'g' && data[6] == 'g' && data[7] == 'S' {
		return true
	}
	return len(data) >= 4 && data[0] == 0 && data[1] == 0 && (data[2] != 0 || data[3] != 0)
}
