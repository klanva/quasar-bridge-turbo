//go:build noairplay

package main

import (
	"context"
	"errors"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
)

type airPlayConfig struct {
	Disabled        bool     `json:"disabled"`
	Name            string   `json:"name"`
	Interface       string   `json:"interface"`
	ListenAddress   string   `json:"listen_address"`
	DataDir         string   `json:"data_dir"`
	Aplay           string   `json:"aplay"`
	Device          string   `json:"device"`
	OutputDelayMS   *int     `json:"output_delay_ms"`
	InitialVolumeDB *float64 `json:"initial_volume_db"`
}

func (c *airPlayConfig) defaults() {}

func (c airPlayConfig) receiverConfig() (struct{}, error) {
	if c.OutputDelayMS != nil && (*c.OutputDelayMS < 0 || *c.OutputDelayMS > 5000) {
		return struct{}{}, errors.New("airplay.output_delay_ms must be between 0 and 5000")
	}
	return struct{}{}, nil
}

type airPlayControl struct{}

func newAirPlayControl(_ context.Context, _ airPlayConfig) (*airPlayControl, error) {
	return nil, nil
}

func (c *airPlayControl) Control(_ context.Context, _ string) (string, error) {
	return "AirPlay отключён в этой сборке.", nil
}

func (c *airPlayControl) Status(_ context.Context) (assistant.AirPlayStatus, error) {
	return assistant.AirPlayStatus{Enabled: false, State: "disabled"}, nil
}

func airPlayHealth(_ *airPlayControl) map[string]any {
	return map[string]any{"enabled": false, "state": "disabled"}
}

func (c *airPlayControl) Active(_ context.Context) bool {
	return false
}

func (c *airPlayControl) ControlMedia(_ context.Context, _ string) (string, error) {
	return "", errors.New("AirPlay is disabled in this build")
}

func shutdownAirPlay(cancel context.CancelFunc, _ *airPlayControl) {
	cancel()
}
