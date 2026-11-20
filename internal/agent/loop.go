package agent

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

type agentLoop struct {
	home    string
	cfg     config.Config
	sample  func(context.Context, time.Time) (api.Sample, api.Host, error)
	list    func(context.Context) ([]runner.Process, error)
	keeper  *runner.Keeper
	client  client
	queued  []api.Sample
	revoked bool
	retryAt time.Time
}

func (a *agentLoop) tick(ctx context.Context, now time.Time) {
	if cfg, err := config.Load(a.home); err == nil && checkEnrollment(cfg) == nil {
		if cfg.MachineID != a.cfg.MachineID || cfg.ServerURL != a.cfg.ServerURL {
			a.queued = nil
		}
		if cfg.AgentToken != a.cfg.AgentToken {
			a.revoked, a.retryAt = false, time.Time{}
		}
		a.cfg = cfg
	} else {
		log.Print("could not reload enrolled agent.json")
		if err == nil {
			return
		}
	}

	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	processes, discoveryErr := a.list(probe)
	var local []runner.Local
	if discoveryErr == nil {
		local = runner.Snapshot(a.home, a.cfg, processes)
		a.keeper.Reconcile(probe, a.home, local)
	} else {
		log.Print("runner discovery failed")
	}

	sample, host, err := a.sample(probe, now)
	if err == nil {
		if discoveryErr == nil {
			online, busy := 0, 0
			for _, r := range local {
				if r.Listener {
					online++
				}
				if r.Busy {
					busy++
				}
			}
			sample.RunnersOnline, sample.RunnersBusy = &online, &busy
		}
		a.enqueue(sample)
	} else {
		log.Printf("stats sample failed: %v", err)
	}
	if ctx.Err() != nil || now.Before(a.retryAt) {
		return
	}

	beat := api.Heartbeat{
		SentAt: now.UTC(), Host: hostForWire(host), Samples: a.queued,
		RunnersOK: discoveryErr == nil && len(local) <= 128,
		Runners:   make([]api.RunnerState, 0),
	}
	if beat.Samples == nil {
		beat.Samples = []api.Sample{}
	}
	if beat.RunnersOK {
		for _, r := range local {
			state := r.RunnerState
			state.Name, state.Scope, state.Version = wireString(state.Name), wireString(state.Scope), wireString(state.Version)
			state.Labels = nil
			for _, label := range r.Labels {
				state.Labels = append(state.Labels, wireString(label))
			}
			beat.Runners = append(beat.Runners, state)
		}
		if data, err := json.Marshal(beat); err == nil && len(data) > 256<<10 {
			log.Print("runner snapshot exceeds heartbeat size limit")
			beat.RunnersOK = false
			beat.Runners = beat.Runners[:0]
		}
	}
	a.send(ctx, now, beat)
}

func (a *agentLoop) send(ctx context.Context, now time.Time, beat api.Heartbeat) {
	base, err := parseServerURL(a.cfg.ServerURL, a.cfg.AllowHTTP)
	if err != nil {
		log.Print("invalid server transport configuration")
		return
	}
	var result api.HeartbeatResponse
	status, err := a.client.request(ctx, base, "/api/agent/v1/heartbeat", a.cfg.AgentToken, beat, &result)
	switch {
	case err == nil:
		a.queued = a.queued[:0]
		a.revoked, a.retryAt = false, time.Time{}
	case status == http.StatusUnauthorized:
		if !a.revoked {
			log.Print("credential revoked; run agentsmith join again")
		}
		a.revoked, a.retryAt = true, now.Add(5*time.Minute)
	case a.revoked:
		a.retryAt = now.Add(5 * time.Minute)
	case ctx.Err() == nil:
		log.Printf("heartbeat failed: %v", err)
	}
}

func (a *agentLoop) enqueue(sample api.Sample) {
	if len(a.queued) == 60 {
		copy(a.queued, a.queued[1:])
		a.queued = a.queued[:59]
	}
	a.queued = append(a.queued, sample)
}

func hostForWire(host api.Host) api.Host {
	host.Hostname, host.CPUModel = wireString(host.Hostname), wireString(host.CPUModel)
	host.Kernel, host.AgentVersion = wireString(host.Kernel), wireString(host.AgentVersion)
	return host
}

func wireString(s string) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) > 256 {
		s = s[:256]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}
