//go:build !noairplay

package main

import (
	"net/http"
	"strings"
	"testing"

	airplay "github.com/skrashevich/station-airplay"
)

func TestDiagnosticAPIDecideRecognizesAirPlayWithoutStarting(t *testing.T) {
	c := configurationFixture(t, `{"airplay":{"disabled":true},"routing":{"rules":[],"default_route":"llm"}}`)
	r := &fakeAirPlayReceiver{state: airplay.StateStopped}
	c.engine.AirPlay = &airPlayControl{receiver: r, app: t.Context()}
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{Engine: c.engine})
	response := diagnosticAPIRequest(mux, "POST", "decide", `{"text":"Включи AirPlay"}`, "application/json")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"source":"airplay"`) || r.state != airplay.StateStopped || r.starts != 0 {
		t.Fatalf("special live route executed action or was not recognized: status=%d body=%s receiver=%+v", response.Code, response.Body, r)
	}
}

func TestDiagnosticAPIAirPlayUsesRealControl(t *testing.T) {
	c := configurationFixture(t, `{"mode":"observe","airplay":{"disabled":true},"routing":{"rules":[],"default_route":"llm"}}`)
	r := &fakeAirPlayReceiver{state: airplay.StateStopped}
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{
		AirPlay: &airPlayControl{receiver: r, app: t.Context()},
		Engine:  c.engine,
		Status:  func() map[string]any { return map[string]any{"mode": "observe", "client_frames": 7} },
	})
	response := diagnosticAPIRequest(mux, "POST", "airplay", `{"action":"start"}`, "application/json")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"state":"running"`) {
		t.Fatalf("start did not change reported state: status=%d body=%s", response.Code, response.Body)
	}
	response = diagnosticAPIRequest(mux, "POST", "airplay", `{"action":"invalid"}`, "application/json")
	if response.Code != 400 || r.state != airplay.StateRunning {
		t.Fatalf("invalid action changed receiver: status=%d body=%s", response.Code, response.Body)
	}
}
