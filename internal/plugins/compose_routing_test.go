package plugins

import (
	"context"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestComposePluginBeatsYandexActions(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
	dir := t.TempDir()
	s := &Store{
		root:    dir,
		Catalog: newCatalog(dir, NewGitHub(), Yandex, true),
		broken:  map[string]string{},
		running: map[string]invocation{},
		state: Registry{
			Schema:     1,
			Generation: 1,
			Installed: []Installation{{
				Instance: "ABCDEFGHIJKLMNOPQRSTUVWXYZ",
				Snapshot: Snapshot{
					Enabled: true,
					Package: Package{
						Source: Source{
							Target: "linux-arm64",
							Manifest: Manifest{
								Schema:   1,
								Protocol: 1,
								ID:       "airplay",
								Name:     "AirPlay",
								Version:  "1.4.0",
								Service:  "stdio",
								Media:    true,
								Actions: map[string]Action{
									"start": {Title: "Включить", Exact: true, TimeoutMS: 10000},
									"stop":  {Title: "Выключить", Exact: true, TimeoutMS: 10000},
								},
								Aliases: map[string][]string{
									"airplay": {"эйрплей", "эйрплэй"},
								},
							},
						},
					},
					Bindings: []Binding{
						{Action: "start", Prefixes: []string{"включи airplay"}},
						{Action: "stop", Prefixes: []string{"отключи airplay", "выключи airplay"}},
					},
				},
			}},
		},
	}

	base := bridge.RoutingConfig{
		DefaultRoute: "llm",
		Classifier:   bridge.DefaultRoutingConfig().Classifier,
		Refusal:      bridge.DefaultRoutingConfig().Refusal,
		Rules: []bridge.RoutingRule{
			{
				Name:  "yandex_actions",
				Route: "yandex",
				Match: bridge.RoutingMatch{
					Regex: bridge.TurboYandexActionsPattern,
				},
			},
			{
				Name:  "yandex_services",
				Route: "yandex",
				Match: bridge.RoutingMatch{
					ContainsAny: []string{"музыку", "погода"},
				},
			},
		},
	}

	composed := s.Compose(base)
	eng := &bridge.Engine{}
	if err := eng.SetRouting(composed); err != nil {
		t.Fatalf("SetRouting failed: %v", err)
	}

	for _, tc := range []struct {
		query       string
		wantRoute   string
		wantCommand string
		wantRule    string
	}{
		{"включи airplay", "command", "p.airplay.start", "p.airplay.start"},
		{"включи эйрплей", "command", "p.airplay.start", "p.airplay.start"},
		{"отключи airplay", "command", "p.airplay.stop", "p.airplay.stop"},
		{"выключи эйрплей", "command", "p.airplay.stop", "p.airplay.stop"},
		{"включи музыку", "yandex", "", "yandex_actions"},
	} {
		dec := eng.Decide(context.Background(), tc.query)
		if dec.Route != tc.wantRoute || dec.Command != tc.wantCommand || dec.Rule != tc.wantRule {
			t.Errorf("Decide(%q) = {route:%q cmd:%q rule:%q}, want {route:%q cmd:%q rule:%q}",
				tc.query, dec.Route, dec.Command, dec.Rule, tc.wantRoute, tc.wantCommand, tc.wantRule)
		}
	}
}
