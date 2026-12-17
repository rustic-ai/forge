package control

import (
	"maps"
	"strings"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// withNodeManagerAddress returns the agent's spec with the node's address of Forge as the guild
// manager's manager_api_base_url. The spawn names the replica that built it, which may be gone
// when a placement re-sends it, and that address can't name a load balancer; the node's own
// address of Forge serves the manager from any replica (agent-state-authority.md, "A guild manager
// calls Forge at its node's address"). Other agents, and a node with no address, keep the spec.
func withNodeManagerAddress(spec protocol.AgentSpec, guildID, address string) protocol.AgentSpec {
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" || spec.ID != guildID+"#manager_agent" {
		return spec
	}
	props := maps.Clone(spec.Properties)
	if props == nil {
		props = map[string]interface{}{}
	}
	props["manager_api_base_url"] = address
	spec.Properties = props
	return spec
}

// WithManagerAPIAddress sets the address the node reaches Forge at, given to the guild managers it
// starts.
func WithManagerAPIAddress(address string) HandlerOption {
	return func(h *ControlQueueHandler) { h.managerAPIAddress = address }
}
