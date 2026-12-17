package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/scheduler"
	"github.com/rustic-ai/forge/forge-go/telemetry"
	"github.com/rustic-ai/forge/forge-go/version"
)

type NodeRegistrationRequest struct {
	NodeID                  string                     `json:"node_id"`
	Capacity                scheduler.ResourceCapacity `json:"capacity"`
	ReadyDependencyProfiles []string                   `json:"ready_dependency_profiles"`
	Capabilities            []string                   `json:"capabilities"`
	// ForgeVersion is the node binary's Forge version. A server refuses a node that sends none or
	// an older one (compatibility-policy.md, "Nodes and servers").
	ForgeVersion string `json:"forge_version,omitempty"`
}

type NodeHeartbeatRequest struct {
	ReadyDependencyProfiles []string `json:"ready_dependency_profiles"`
}

func RegisterNodeHandler(w http.ResponseWriter, r *http.Request) {
	var req NodeRegistrationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, "invalid request body")
		return
	}

	if req.NodeID == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "node_id is required")
		return
	}

	if !app.NodeForgeVersionAccepted(req.ForgeVersion, version.Version) {
		refuseOlderNode(w, req.NodeID, req.ForgeVersion)
		return
	}

	scheduler.GlobalNodeRegistry.RegisterWithCapabilities(req.NodeID, req.Capacity, req.ReadyDependencyProfiles, req.Capabilities)
	slog.Default().Info("Node registered", "node_id", req.NodeID, "cpus", req.Capacity.CPUs, "memory", req.Capacity.Memory)

	w.WriteHeader(http.StatusCreated)
}

// nodeVersionRefusals remembers each node and version already refused, so a node that keeps
// retrying is logged once.
var nodeVersionRefusals sync.Map

func resetNodeVersionRefusals() { nodeVersionRefusals = sync.Map{} }

// refuseOlderNode answers 426 naming both versions. Nothing is registered, so nothing is placed on
// the node; its running agents are left alone (agent-state-authority.md, "Upgrade order").
func refuseOlderNode(w http.ResponseWriter, nodeID, nodeVersion string) {
	named := nodeVersion
	if named == "" {
		named = "with no version"
	}
	message := fmt.Sprintf("Forge node %s is older than this server (%s). Upgrade nodes before servers.", named, version.Version)
	telemetry.AddNodeVersionRefusal()
	if _, logged := nodeVersionRefusals.LoadOrStore(nodeID+"\x00"+nodeVersion, struct{}{}); !logged {
		slog.Default().Warn("Refused an older Forge node", "node_id", nodeID, "node_version", nodeVersion, "server_version", version.Version)
	}
	ReplyError(w, http.StatusUpgradeRequired, message)
}

func NodeHeartbeatHandler(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("node_id")
	if nodeID == "" {
		ReplyError(w, http.StatusBadRequest, "node_id is required")
		return
	}

	var req NodeHeartbeatRequest
	updateReadiness := r.ContentLength != 0
	if updateReadiness {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid request body")
			return
		}
	}

	if ok := scheduler.GlobalNodeRegistry.HeartbeatWithReadiness(nodeID, req.ReadyDependencyProfiles, updateReadiness); !ok {
		ReplyError(w, http.StatusNotFound, "unknown node")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func NodeDeregisterHandler(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("node_id")
	if nodeID == "" {
		ReplyError(w, http.StatusBadRequest, "node_id is required")
		return
	}

	scheduler.GlobalNodeRegistry.Deregister(nodeID)
	slog.Default().Info("Node deregistered", "node_id", nodeID)
	w.WriteHeader(http.StatusNoContent)
}

func ListNodesHandler(w http.ResponseWriter, r *http.Request) {
	nodes := scheduler.GlobalNodeRegistry.ListHealthy()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(nodes); err != nil {
		ReplyError(w, http.StatusInternalServerError, "failed to encode response")
	}
}
