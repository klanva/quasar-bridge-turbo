//go:build nomcp

package assistant

import (
	"context"
	"errors"
)

type MCPStatus struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"`
	Tools     int      `json:"tools"`
	ToolNames []string `json:"tool_names,omitempty"`
	Error     string   `json:"error,omitempty"`
}

func (t *Tools) ForRequest(_ context.Context) (Toolset, func()) {
	return t, func() {}
}

func CheckMCP(_ context.Context, _ []MCPServerConfig) ([]MCPStatus, error) {
	return []MCPStatus{}, errors.New("MCP support is disabled in this build")
}
