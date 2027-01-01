package plugins

import (
	"path/filepath"
	"testing"
)

func TestStoreZeroPluginsDefersCatalogAndAtomicFlags(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	s := Open(cfgPath)
	if s.Problem != "" {
		t.Fatalf("unexpected store problem: %s", s.Problem)
	}
	if s.HasMedia() || s.HasProviders() || s.HasTTS() {
		t.Fatalf("zero-plugin store reported active services: media=%v providers=%v tts=%v", s.HasMedia(), s.HasProviders(), s.HasTTS())
	}
	if defs := s.Definitions(); defs != nil {
		t.Fatalf("zero-plugin store returned definitions: %+v", defs)
	}
	if chat, mem := s.DialogueProviders(); chat != nil || mem != nil {
		t.Fatal("zero-plugin store returned dialogue providers")
	}
	if s.Catalog.loaded.Load() {
		t.Fatal("zero-plugin startup eagerly loaded catalog instead of deferring")
	}
	// First panel/catalog query loads lazily.
	if status := s.Catalog.Status(); status == "" {
		t.Fatal("empty catalog status after lazy load")
	}
	if !s.Catalog.loaded.Load() {
		t.Fatal("catalog did not mark loaded after Status()")
	}
}
