package scheduler

import (
	"fmt"
	"time"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/telemetry"
)

type Scheduler struct {
	registry *NodeRegistry
}

func NewScheduler(reg *NodeRegistry) *Scheduler {
	return &Scheduler{
		registry: reg,
	}
}

func (s *Scheduler) Schedule(agentSpec protocol.AgentSpec) (string, error) {
	return s.schedule(agentSpec, nil, "")
}

func (s *Scheduler) ScheduleForCapability(agentSpec protocol.AgentSpec, capability string) (string, error) {
	return s.schedule(agentSpec, nil, capability)
}

func (s *Scheduler) ScheduleWithDependencyProfiles(agentSpec protocol.AgentSpec, dependencyProfiles []string) (string, error) {
	return s.schedule(agentSpec, dependencyProfiles, "")
}

func (s *Scheduler) ScheduleForCapabilityWithDependencyProfiles(agentSpec protocol.AgentSpec, dependencyProfiles []string, capability string) (string, error) {
	return s.schedule(agentSpec, dependencyProfiles, capability)
}

// ScheduleExcluding places an agent on a node outside exclude, as ScheduleWithDependencyProfiles
// does otherwise.
func (s *Scheduler) ScheduleExcluding(agentSpec protocol.AgentSpec, dependencyProfiles []string, exclude []string) (string, error) {
	return s.scheduleExcluding(agentSpec, dependencyProfiles, "", exclude)
}

// ScheduleForCapabilityExcluding places an agent on a node with capability outside exclude.
func (s *Scheduler) ScheduleForCapabilityExcluding(agentSpec protocol.AgentSpec, dependencyProfiles []string, capability string, exclude []string) (string, error) {
	return s.scheduleExcluding(agentSpec, dependencyProfiles, capability, exclude)
}

func (s *Scheduler) schedule(agentSpec protocol.AgentSpec, dependencyProfiles []string, capability string) (string, error) {
	return s.scheduleExcluding(agentSpec, dependencyProfiles, capability, nil)
}

func (s *Scheduler) scheduleExcluding(agentSpec protocol.AgentSpec, dependencyProfiles []string, capability string, exclude []string) (string, error) {
	start := time.Now()
	defer func() {
		telemetry.ObserveSchedulerPlacementDuration(time.Since(start))
	}()

	requested := RequestedCapacity(agentSpec)
	reqCPUs, reqMem, reqGPUs := requested.CPUs, requested.Memory, requested.GPUs

	nodes := s.registry.ListHealthy()
	if len(nodes) == 0 {
		telemetry.AddSchedulerPlacementError()
		return "", fmt.Errorf("no healthy nodes available in the cluster")
	}

	var bestNode string
	bestFitScore := -1
	requiredProfiles := normalizedProfileKeys(dependencyProfiles)

	excluded := make(map[string]bool, len(exclude))
	for _, nodeID := range exclude {
		excluded[nodeID] = true
	}
	for _, n := range nodes {
		if excluded[n.NodeID] {
			continue
		}
		if capability != "" && !s.registry.Supports(n.NodeID, capability) {
			continue
		}
		if !nodeReadyFor(&n, requiredProfiles) {
			continue
		}
		remCPUs := n.TotalCapacity.CPUs - n.UsedCapacity.CPUs
		remMem := n.TotalCapacity.Memory - n.UsedCapacity.Memory
		remGPUs := n.TotalCapacity.GPUs - n.UsedCapacity.GPUs

		if remCPUs >= reqCPUs && remMem >= reqMem && remGPUs >= reqGPUs {
			score := remMem + (remCPUs * 1024)

			if bestNode == "" || score > bestFitScore {
				bestFitScore = score
				bestNode = n.NodeID
			}
		}
	}

	if bestNode == "" {
		telemetry.AddSchedulerPlacementError()
		return "", fmt.Errorf("no node with sufficient capacity [%d cpus, %d mem, %d gpus]", reqCPUs, reqMem, reqGPUs)
	}

	s.registry.AllocateCapacity(bestNode, requested)

	return bestNode, nil
}

func RequestedCapacity(agentSpec protocol.AgentSpec) ResourceCapacity {
	var requested ResourceCapacity
	if agentSpec.Resources.NumCPUs != nil {
		requested.CPUs = int(*agentSpec.Resources.NumCPUs)
	}
	if agentSpec.Resources.NumGPUs != nil {
		requested.GPUs = int(*agentSpec.Resources.NumGPUs)
	}
	if agentSpec.Resources.CustomResources != nil {
		if memory, ok := agentSpec.Resources.CustomResources["memory"].(float64); ok {
			requested.Memory = int(memory)
		}
	}
	return requested
}

func (r *NodeRegistry) AllocateCapacity(nodeID string, cap ResourceCapacity) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if state, exists := r.nodes[nodeID]; exists {
		state.UsedCapacity.CPUs += cap.CPUs
		state.UsedCapacity.Memory += cap.Memory
		state.UsedCapacity.GPUs += cap.GPUs
	}
	r.recordMetricsLocked()
}

// SetUsedCapacity sets every node's used capacity, as the leader rebuilds it from its placements.
func (r *NodeRegistry) SetUsedCapacity(used map[string]ResourceCapacity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for nodeID, state := range r.nodes {
		state.UsedCapacity = used[nodeID]
	}
	r.recordMetricsLocked()
}

// NodeIDs lists every registered node.
func (r *NodeRegistry) NodeIDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.nodes))
	for id := range r.nodes {
		ids = append(ids, id)
	}
	return ids
}

func (r *NodeRegistry) DeallocateCapacity(nodeID string, cap ResourceCapacity) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if state, exists := r.nodes[nodeID]; exists {
		state.UsedCapacity.CPUs = max(0, state.UsedCapacity.CPUs-cap.CPUs)
		state.UsedCapacity.Memory = max(0, state.UsedCapacity.Memory-cap.Memory)
		state.UsedCapacity.GPUs = max(0, state.UsedCapacity.GPUs-cap.GPUs)
	}
	r.recordMetricsLocked()
}
