//go:build !nomcp

package assistant

import "testing"

func TestUpdateToolsRespectHistoryPrivacyMCP(t *testing.T) {
	tools := &Tools{Config: DefaultConfig(), Updater: new(testUpdater)}
	mcpTools := &mcpRequestTools{Tools: tools}
	for _, name := range []string{"check_quasar_bridge_update", "install_quasar_bridge_update", "p_airplay_media"} {
		if mcpTools.AllowedAfterHistory(name) {
			t.Fatalf("network tool %s allowed after private history in MCP toolset", name)
		}
	}
}
