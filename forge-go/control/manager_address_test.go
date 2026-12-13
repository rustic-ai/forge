package control

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

// A node gives the guild managers it starts its own address of Forge, whatever replica built the
// spawn (agent-state-authority.md, "A guild manager calls Forge at its node's address").
func TestManagerAddress_TheNodesAddressReplacesTheSpawns(t *testing.T) {
	spec := protocol.AgentSpec{ID: "g1#manager_agent", Properties: map[string]interface{}{
		"manager_api_base_url": "http://10.0.0.1:3001", "organization_id": "org",
	}}
	got := withNodeManagerAddress(spec, "g1", "http://forge.internal:3001/")
	assert.Equal(t, "http://forge.internal:3001", got.Properties["manager_api_base_url"])
	assert.Equal(t, "org", got.Properties["organization_id"])
	assert.Equal(t, "http://10.0.0.1:3001", spec.Properties["manager_api_base_url"], "the spawn's spec is not changed")
}

func TestManagerAddress_OtherAgentsAndNoAddressKeepTheSpec(t *testing.T) {
	member := protocol.AgentSpec{ID: "echo", Properties: map[string]interface{}{"manager_api_base_url": "x"}}
	assert.Equal(t, "x", withNodeManagerAddress(member, "g1", "http://forge:3001").Properties["manager_api_base_url"])

	manager := protocol.AgentSpec{ID: "g1#manager_agent", Properties: map[string]interface{}{"manager_api_base_url": "x"}}
	assert.Equal(t, "x", withNodeManagerAddress(manager, "g1", "").Properties["manager_api_base_url"])
}
