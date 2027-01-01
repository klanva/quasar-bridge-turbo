package main

import (
	"errors"
	"reflect"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/journal"
)

func reloadRouting(path string, initial config, engine *bridge.Engine, logs ...*journal.Writer) error {
	next, policy, err := readConfigCompiled(path)
	if err != nil {
		return err
	}
	return applyReloadPolicy(next, initial, engine, policy, logs...)
}

func applyReload(next, initial config, engine *bridge.Engine, logs ...*journal.Writer) error {
	return applyReloadPolicy(next, initial, engine, nil, logs...)
}

func applyReloadPolicy(next, initial config, engine *bridge.Engine, policy *bridge.RoutingPolicy, logs ...*journal.Writer) error {
	// Listener, credentials, backend clients and warm-up jobs remain bound to the
	// original deployment. Do not silently pretend those settings were reloaded.
	a, b := initial, next
	a.Routing = bridge.RoutingConfig{}
	b.Routing = bridge.RoutingConfig{}
	a.Diagnostics.NetworkAccess, b.Diagnostics.NetworkAccess = false, false
	if len(logs) > 0 {
		a.ConversationLog = journal.Config{}
		b.ConversationLog = journal.Config{}
	}
	if !reflect.DeepEqual(a, b) {
		return errors.New("non-routing settings changed; restart required")
	}
	if len(logs) > 0 {
		if err := logs[0].Configure(next.ConversationLog); err != nil {
			return err
		}
	}
	if policy != nil {
		engine.PublishRouting(policy)
		return nil
	}
	return engine.SetRouting(next.Routing)
}
