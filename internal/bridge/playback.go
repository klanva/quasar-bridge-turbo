package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"

	device "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/common/device_state"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	"google.golang.org/protobuf/proto"

	"github.com/skrashevich/quasar-bridge/internal/sound"
)

type turnMomentKey struct{}

// turnMoment carries lightweight ambient playback context from the speaker's
// device_state so the LLM understands music/pause context without losing
// longer dialogue memory.
type turnMoment struct {
	MusicPlaying bool
	TrackTitle   string
	TrackArtist  string
}

func withTurnMoment(ctx context.Context, m turnMoment) context.Context {
	return context.WithValue(ctx, turnMomentKey{}, m)
}

func turnMomentFrom(ctx context.Context) turnMoment {
	m, _ := ctx.Value(turnMomentKey{}).(turnMoment)
	return m
}

func nativeTurnMomentFrom(state *device.TDeviceState, now time.Time) turnMoment {
	playing := nativeMusicPlayingFrom(state, now)
	m := turnMoment{MusicPlaying: playing}
	if !playing || state == nil {
		return m
	}
	if p := state.GetAudioPlayer(); p != nil {
		if cp := p.GetCurrentlyPlaying(); cp != nil {
			m.TrackTitle = strings.TrimSpace(cp.GetTitle())
			m.TrackArtist = strings.TrimSpace(cp.GetSubTitle())
		}
	}
	return m
}

func formatTurnMomentNote(moment turnMoment, lastTurnAt, now time.Time) string {
	var parts []string
	if !lastTurnAt.IsZero() {
		if gap := now.Sub(lastTurnAt); gap >= 3*time.Minute {
			mins := int(gap / time.Minute)
			parts = append(parts, fmt.Sprintf("с прошлой реплики прошло %d мин", mins))
		}
	}
	if moment.MusicPlaying {
		switch {
		case moment.TrackTitle != "" && moment.TrackArtist != "":
			parts = append(parts, fmt.Sprintf("сейчас на колонке играет трек «%s» — %s", moment.TrackTitle, moment.TrackArtist))
		case moment.TrackTitle != "":
			parts = append(parts, fmt.Sprintf("сейчас на колонке играет трек «%s»", moment.TrackTitle))
		default:
			parts = append(parts, "сейчас на колонке играет музыка")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Фон: " + strings.Join(parts, "; ") + ". Учитывай это только если реплика касается музыки или новой темы, не отвлекайся от сути вопроса.]\n"
}

func decodeDeviceState(req *request.TAliceRequestProto) *device.TDeviceState {
	r := req.GetRequest()
	state := r.GetDeviceState()
	if state == nil {
		raw := r.GetDeviceStateRaw()
		if len(raw) == 0 || len(raw) > 1<<20 {
			return nil
		}
		state = new(device.TDeviceState)
		if proto.Unmarshal(raw, state) != nil {
			return nil
		}
	}
	return state
}

func nativePlaybackState(req *request.TAliceRequestProto) sound.PlaybackState {
	return nativePlaybackStateFrom(decodeDeviceState(req))
}

func nativePlaybackStateFrom(state *device.TDeviceState) sound.PlaybackState {
	if state == nil {
		return sound.PlaybackState{}
	}
	p := state.GetAudioPlayer()
	return sound.PlaybackState{Present: true, OffsetKnown: p != nil && p.OffsetMs != nil, StreamID: p.GetCurrentlyPlaying().GetStreamId(), OffsetMS: max(0, int64(p.GetOffsetMs())), PlayerState: p.GetPlayerState().String()}
}

// nativeMusicPlaying detects active or just-ducked/paused music across AudioPlayer,
// legacy DeviceState.Music, and Bluetooth playback.
func nativeMusicPlaying(req *request.TAliceRequestProto) bool {
	return nativeMusicPlayingAt(req, time.Now())
}

func nativeMusicPlayingAt(req *request.TAliceRequestProto, now time.Time) bool {
	return nativeMusicPlayingFrom(decodeDeviceState(req), now)
}

func nativeMusicPlayingFrom(state *device.TDeviceState, now time.Time) bool {
	if state == nil {
		return false
	}
	if p := state.GetAudioPlayer(); p != nil {
		switch p.GetPlayerState() {
		case device.TDeviceState_TAudioPlayer_Playing, device.TDeviceState_TAudioPlayer_Buffering:
			return true
		case device.TDeviceState_TAudioPlayer_Paused:
			lastPlay := p.GetLastPlayTimestamp()
			lastStop := p.GetLastStopTimestamp()
			hasCurrent := p.GetCurrentlyPlaying() != nil
			if lastPlay > 0 && lastPlay > lastStop {
				playTime := deviceTimestampToTime(lastPlay)
				maxWindow := 5 * time.Second
				if hasCurrent {
					maxWindow = 2 * time.Hour
				}
				if delta := now.Sub(playTime); delta >= -2*time.Second && delta <= maxWindow {
					return true
				}
			}
			if hasCurrent && lastStop > 0 {
				stopTime := deviceTimestampToTime(lastStop)
				if delta := now.Sub(stopTime); delta >= -2*time.Second && delta <= 5*time.Second {
					return true
				}
			}
		}
	}
	if m := state.GetMusic(); m != nil && m.GetCurrentlyPlaying() != nil && !m.GetPlayer().GetPause() {
		return true
	}
	if bt := state.GetBluetooth(); bt != nil && bt.GetCurrentlyPlaying() != nil {
		return true
	}
	return false
}

func deviceTimestampToTime(ts float64) time.Time {
	if ts > 1e12 {
		return time.UnixMilli(int64(ts))
	}
	sec := int64(ts)
	nsec := int64((ts - float64(sec)) * 1e9)
	return time.Unix(sec, nsec)
}
