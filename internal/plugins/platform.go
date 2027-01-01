package plugins

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/platform"
)

// SetPlatformEngine is called before the first SyncServices in a hybrid server.
// Tools and CLI probes with no engine cannot launch an adapter.
func (s *Store) SetPlatformEngine(engine *bridge.Engine, listen bool) {
	s.services.engine, s.services.listen = engine, listen
}

func (s *Store) PlatformDevices(id string) int32 {
	if r := s.service(id); r != nil {
		if n := r.ready.Load(); n != nil {
			return n.Load()
		}
	}
	return 0
}

func (r *service) servePlatform(c *child) {
	if c.platform == nil || c.serving {
		return
	}
	c.serving = true
	g, m := r.item.Platform, r.item.Package.Manifest
	p := &r.store.services
	cfg := platform.Config{Plugin: m.ID, Instance: r.item.Instance, Spec: *m.Platform,
		Endpoints: g.Endpoints, Microphone: g.Microphone, Native: g.Native, Listen: p.listen,
		Players: &p.outputs, Engine: p.engine, Ready: new(atomic.Int32)}
	r.ready.Store(cfg.Ready)
	go func() {
		platform.Serve(r.lifetime, c.platform, cfg)
		if r.lifetime.Err() == nil && !c.closing.Load() {
			// Protocol loss invalidates this generation, including its stdio service.
			_ = c.cmd.Process.Kill()
		}
	}()
}

// Only autostart adapters recover from a crash. A manual stop or a registry
// edit cancels recovery. Never replay turns from an earlier process.
func (r *service) supervisePlatform() {
	for attempts := 0; attempts < 6; attempts++ {
		started := time.Now()
		r.lock <- struct{}{}
		if r.manualStop || r.lifetime.Err() != nil {
			<-r.lock
			return
		}
		action := r.item.Package.Manifest.Actions["start"]
		ctx, cancel := context.WithTimeout(r.lifetime, time.Duration(action.TimeoutMS)*time.Millisecond)
		if r.child == nil {
			_, _ = r.callLocked(ctx, Request{Method: "start"})
		}
		c := r.child
		cancel()
		<-r.lock
		if c != nil {
			select {
			case <-r.lifetime.Done():
				return
			case <-c.done:
			}
			r.lock <- struct{}{}
			if r.child == c {
				c.close(false)
				r.child = nil
				r.failure = "Адаптер завершил работу."
			}
			<-r.lock
		}
		if time.Since(started) > time.Minute {
			attempts = 0
		}
		select {
		case <-r.lifetime.Done():
			return
		case <-time.After(time.Second << attempts):
		}
	}
}

func (s *Store) UsesStationPlayer() bool {
	return s.Catalog.ecosystem == Yandex || s.Catalog.ecosystem == ""
}
func (s *Store) WithPlatformPlayer(ctx context.Context) context.Context {
	if p := s.services.outputs.Single(); p != nil {
		return p.WithContext(ctx)
	}
	return ctx
}
