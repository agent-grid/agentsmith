package runner

import (
	"context"

	"github.com/agent-grid/agentsmith/internal/api"
)

// AdminRequest is local IPC. The token travels only in the authenticated
// frame. File paths and arbitrary argv are never accepted from this channel.
type AdminRequest struct {
	Op                               string
	URL                              string
	DisplayName                      string
	AllowHTTP, ReEnroll, JSON, Check bool
	Token, Name, Digest              string
	Spec                             api.RunnerSpec
}
type AdminReply struct {
	Code   int
	Output string
	Added  []api.AddedRunner
	List   []api.LocalRunner
}
type AdminHandler func(context.Context, AdminRequest) (AdminReply, error)
