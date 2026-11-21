package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/version"
)

// protocolVersion is the agent API protocol this agent speaks. It is a
// variable only so tests can act as a later protocol.
var protocolVersion = api.ProtocolVersion

// preflight asks GET /api/agent/v1/info whether the server's window holds
// this agent's protocol. Only agents above protocol 2 call it: a legacy
// server (404) cannot read them, and nothing else is sent to it. It returns a
// local refusal, or an error when the server could not be asked.
func preflight(ctx context.Context, c client, base *url.URL) (*upgradeRequiredError, error) {
	var info api.ServerInfo
	status, err := c.request(ctx, base, "/api/agent/v1/info", "", nil, &info)
	refused := &upgradeRequiredError{Known: true, Reason: api.ReasonAgentTooNew, ServerVersion: "unknown"}
	switch {
	case status == http.StatusNotFound:
		refused.ServerVersion = "legacy"
		return refused, nil
	case err != nil:
		return nil, err
	}
	refused.ServerVersion = version.Untrusted(info.Version)
	refused.ProtocolMin, refused.ProtocolMax = info.ProtocolMin, info.ProtocolVersion
	if protocolVersion < info.ProtocolMin || protocolVersion > info.ProtocolVersion {
		if protocolVersion < info.ProtocolMin {
			refused.Reason = api.ReasonAgentTooOld
		}
		return refused, nil
	}
	return nil, nil
}

type agentLoop struct {
	home    string
	cfg     config.Config
	sample  func(context.Context, time.Time) (api.Sample, api.Host, error)
	list    func(context.Context) ([]runner.Process, error)
	keeper  *runner.Keeper
	client  client
	queued  []api.Sample
	revoked bool
	cfgFile os.FileInfo

	// state is what agent.state says; started is this process's start.
	state   config.ServerState
	started time.Time
	// refused is the last 426 (or local protocol refusal) while it lasts;
	// nextSend is when the backoff allows the next heartbeat.
	refused  *upgradeRequiredError
	nextSend time.Time
	// preflighted is the server URL whose info endpoint holds our protocol
	// (agents above protocol 2 only).
	preflighted string
}

// refusedBackoff is how often a refused agent sends a heartbeat.
const refusedBackoff = 5 * time.Minute

func (a *agentLoop) tick(ctx context.Context, now time.Time) {
	a.reload()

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
	if ctx.Err() != nil || a.revoked {
		return
	}

	beat := api.Heartbeat{
		ProtocolVersion: protocolVersion,
		SentAt:          now.UTC(), Host: hostForWire(host), Samples: a.queued,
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
	a.send(ctx, beat)
}

func (a *agentLoop) reload() {
	info, err := os.Lstat(filepath.Join(a.home, "agent.json"))
	if err == nil && a.cfgFile != nil && info.ModTime().Equal(a.cfgFile.ModTime()) && os.SameFile(info, a.cfgFile) {
		return
	}
	cfg, version, err := config.LoadVersion(a.home)
	if err != nil || checkEnrollment(cfg) != nil {
		log.Print("could not reload enrolled agent.json")
		return
	}
	endpointChanged := cfg.MachineID != a.cfg.MachineID || cfg.ServerURL != a.cfg.ServerURL
	if endpointChanged {
		a.queued = nil
	}
	if endpointChanged || cfg.AgentToken != a.cfg.AgentToken {
		a.revoked = false
		// A changed credential, machine or server ends the refusal backoff.
		a.nextSend = time.Time{}
		if cfg.ServerURL != a.cfg.ServerURL {
			a.preflighted = ""
		}
	}
	a.cfg, a.cfgFile = cfg, version
}

func (a *agentLoop) send(ctx context.Context, beat api.Heartbeat) {
	now := beat.SentAt
	if a.refused != nil && now.Before(a.nextSend) {
		return
	}
	base, err := parseServerURL(a.cfg.ServerURL, a.cfg.AllowHTTP)
	if err != nil {
		log.Print("invalid server transport configuration")
		return
	}
	if protocolVersion > 2 && a.preflighted != a.cfg.ServerURL {
		refused, err := preflight(ctx, a.client, base)
		switch {
		case refused != nil:
			a.refuse(now, refused)
			return
		case err != nil:
			if ctx.Err() == nil {
				log.Printf("server info check failed: %v", err)
				a.setState(now, config.ServerState{State: config.StateUnreachable})
			}
			return
		}
		a.preflighted = a.cfg.ServerURL
	}
	var result api.HeartbeatResponse
	status, err := a.client.request(ctx, base, "/api/agent/v1/heartbeat", a.cfg.AgentToken, beat, &result)
	var refused *upgradeRequiredError
	switch {
	case err == nil:
		a.queued = a.queued[:0]
		if a.refused != nil {
			log.Print("heartbeats accepted again")
			a.refused, a.nextSend = nil, time.Time{}
		}
		next := config.ServerState{State: config.StateOK}
		if result.Server != nil {
			next.Version = version.Untrusted(result.Server.Version)
			next.ProtocolMin, next.ProtocolMax = result.Server.ProtocolMin, result.Server.ProtocolVersion
		}
		a.setState(now, next)
	case status == http.StatusUnauthorized:
		log.Print("credential revoked; run agentsmith join again")
		a.revoked = true
		a.refused, a.nextSend = nil, time.Time{}
		a.setState(now, config.ServerState{State: config.StateRevoked})
	case errors.As(err, &refused):
		a.refuse(now, refused)
	case ctx.Err() == nil:
		log.Printf("heartbeat failed: %v", err)
		if a.refused == nil {
			a.setState(now, config.ServerState{State: config.StateUnreachable})
		}
	}
}

// refuse records a 426 (or a local protocol refusal): one log line when the
// state begins or its reason or server version changes, then one heartbeat
// every 5 minutes. Runner discovery, sampling and the keeper go on.
func (a *agentLoop) refuse(now time.Time, refused *upgradeRequiredError) {
	if a.refused == nil || a.refused.Reason != refused.Reason || a.refused.ServerVersion != refused.ServerVersion {
		window := "unknown"
		if refused.ProtocolMax > 0 {
			window = fmt.Sprintf("%d-%d", refused.ProtocolMin, refused.ProtocolMax)
		}
		log.Printf("server refused this agent (%s): server %s accepts protocol %s; this agent is %s, protocol %d; run: %s",
			refused.Reason, refused.ServerVersion, window, version.Untrusted(api.Version), protocolVersion, remedy(refused.Reason))
	}
	a.refused, a.nextSend = refused, now.Add(refusedBackoff)
	a.setState(now, config.ServerState{
		State: config.StateUpgradeRequired, Reason: refused.Reason, Version: refused.ServerVersion,
		ProtocolMin: refused.ProtocolMin, ProtocolMax: refused.ProtocolMax,
	})
}

// remedy is fixed text, never anything from a reply.
func remedy(reason string) string {
	if reason == api.ReasonAgentTooNew {
		return "upgrade the server, or agentsmith upgrade --allow-downgrade on this machine"
	}
	return "agentsmith upgrade"
}

// setState writes agent.state when the server state changes.
func (a *agentLoop) setState(now time.Time, next config.ServerState) {
	next.Since = a.state.Since
	if next.State != a.state.State || next.Reason != a.state.Reason || next.Version != a.state.Version || next.Since.IsZero() {
		next.Since = now.UTC()
	}
	if next == a.state {
		return
	}
	a.state = next
	a.writeState()
}

func (a *agentLoop) writeState() {
	if a.home == "" {
		return
	}
	err := config.WriteState(a.home, config.AgentState{
		PID: os.Getpid(), Version: version.Untrusted(api.Version), ProtocolVersion: protocolVersion,
		StartedAt: a.started.UTC(), Server: a.state,
	})
	if err != nil {
		log.Print("could not write agent.state")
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
