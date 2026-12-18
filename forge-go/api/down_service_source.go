package api

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/rustic-ai/forge/forge-go/guild/store"
)

// The leader's DownServiceSource: from the bindings table, the managers'
// state and the restart loop's memory, the bound services that are down and
// that a running dependent is bound to (guild-dependencies.md, "How a
// dependent finds out").

// downServiceSource is the Server as the down-service answerer's source.
type downServiceSource struct{ s *Server }

func (d downServiceSource) Leads() bool { return d.s.leads() }

func (d downServiceSource) DownBoundServices(ctx context.Context) ([]DownBoundService, error) {
	return d.s.downBoundServices(ctx)
}

// downBoundServices lists each bound service that is stopped, deleted, or
// given up on or blocked by the restart loop, with the running guilds bound
// to it, required or optional. A crashed service the loop is still starting
// isn't listed, nor one no running guild is bound to.
func (s *Server) downBoundServices(ctx context.Context) ([]DownBoundService, error) {
	if s.store == nil {
		return nil, nil
	}
	ids, err := s.store.ListBoundGuildIDs()
	if err != nil {
		return nil, err
	}
	running := s.running(ctx)
	var out []DownBoundService
	for _, id := range ids {
		dependents, err := s.store.ListGuildDependents(id)
		if err != nil {
			return nil, err
		}
		var bound []string
		orgID := ""
		seen := map[string]bool{}
		for _, d := range dependents {
			g := d.Guild
			if seen[g.ID] || !running(&g) {
				continue
			}
			seen[g.ID] = true
			bound = append(bound, g.ID)
			orgID = d.Binding.OrgID
		}
		if len(bound) == 0 {
			continue
		}
		service, err := s.store.GetGuild(id)
		if errors.Is(err, store.ErrNotFound) {
			out = append(out, DownBoundService{ServiceID: id, OrganizationID: orgID, Dependents: bound, Reason: DownServiceDeleted})
			continue
		}
		if err != nil {
			slog.Warn("down services: read a bound service", "guild_id", id, "error", err)
			continue
		}
		reason, down := s.serviceDownReason(ctx, service)
		if !down {
			continue
		}
		out = append(out, DownBoundService{
			ServiceID: id, OrganizationID: service.OrganizationID, Dependents: bound, Reason: reason,
			LastStartedAt: serviceLastStarted(service),
		})
	}
	return out, nil
}

// serviceDownReason says whether a service is down for good, and why: its
// owner stopped it, or the restart loop gave up on it or it is blocked. One
// whose manager runs or starts, or that the loop is still starting, isn't.
func (s *Server) serviceDownReason(ctx context.Context, service *store.GuildModel) (DownServiceReason, bool) {
	if service.Status == store.GuildStatusStopped {
		return DownServiceStopped, true
	}
	state, err := s.managerState(ctx, service)
	if err != nil || state != managerDown {
		return "", false
	}
	if service.Status == store.GuildStatusStopping {
		return DownServiceStopped, true
	}
	if !serviceShouldRun(service) || s.serviceRestarts.tried(service.ID) >= serviceRestartAttempts {
		return DownServiceCouldNotStart, true
	}
	return "", false
}

// serviceLastStarted is when a service last started, or zero.
func serviceLastStarted(service *store.GuildModel) time.Time {
	raw, _ := service.Properties[serviceStartedAtProperty].(string)
	started, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return started
}

// StartDownServiceAnswers starts the leader's answers to requests sent to a
// bound service that is down, when the messaging can serve them.
func (s *Server) StartDownServiceAnswers(ctx context.Context) {
	inbox, ok := s.msgClient.(DownServiceInbox)
	if !ok {
		slog.Info("down service answers: the messaging backend can't read and trim inboxes; requests to a down service wait as before")
		return
	}
	answerer, err := NewDownServiceAnswerer(downServiceSource{s: s}, inbox)
	if err != nil {
		slog.Warn("down service answers: start", "error", err)
		return
	}
	answerer.Start(ctx)
}
