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
	"github.com/agent-grid/agentsmith/internal/agent/provision"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/jobusage"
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

// reconciler is the keeper (runner.Keeper); tests record its passes.
type reconciler interface {
	Reconcile(ctx context.Context, home string, roots []runner.Local)
}

// serviceStates is runner.ServiceStates; tests set the states themselves.
type serviceStates interface {
	Fill(ctx context.Context, now time.Time, local []runner.Local)
}

type agentLoop struct {
	home   string
	cfg    config.Config
	sample func(context.Context, time.Time) (api.Sample, api.Host, error)
	list   func(context.Context) ([]runner.Process, error)
	// scan replaces list when set: one ps run with the raw lines drain
	// reads (wrappers, launchers, visibility).
	scan    func(context.Context) (runner.Scan, error)
	keeper  reconciler
	drainer *runner.Drainer
	// boot is the hash of this boot's id ("" without one), read at start.
	boot string
	// ticked is set after the first tick: the first heartbeat goes out
	// before the first keeper pass (SPEC.md §3.4).
	ticked bool
	// warnedDesired is the last unknown instruction logged.
	warnedDesired string
	client        client
	queued        []api.Sample
	// usage measures what jobs use (SPEC.md §3.3); nil outside Linux.
	usage *jobusage.Meter
	// services reads whether a runner that is down was disabled; nil never asks.
	services serviceStates
	revoked  bool
	cfgFile  os.FileInfo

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
	// prov runs provision orders (SPEC.md §3.5); nil disables them.
	prov *provision.Executor
	// loadAllow reads the root-owned allowlist; provAllow is the last one
	// read and provWarned the last problem logged.
	loadAllow  func() ([]string, error)
	provWarned string

	// nil reads the live platform state; tests can model name loss/recovery.
	adminPipeTaken func() bool
}

// refusedBackoff is how often a refused agent sends a heartbeat.
const refusedBackoff = 5 * time.Minute

func (a *agentLoop) tick(ctx context.Context, now time.Time) {
	a.reload()

	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var scan runner.Scan
	var discoveryErr error
	if a.scan != nil {
		scan, discoveryErr = a.scan(probe)
	} else {
		scan.Processes, discoveryErr = a.list(probe)
	}
	var local []runner.Local
	first := !a.ticked
	a.ticked = true
	if discoveryErr == nil {
		local = runner.Snapshot(a.home, a.cfg, scan.Processes)
	} else {
		log.Print("runner discovery failed")
	}
	// complete gates local supervision, the sample's runner counts and the
	// first-tick reload; runnersOK adds the heartbeat's 128-runner cap and
	// gates only what is sent (SPEC.md §3.2).
	complete := discoveryErr == nil && !scan.Incomplete
	runnersOK := complete && len(local) <= 128
	if complete {
		a.usage.Tick(now, local)
	}
	if complete && !first {
		a.keeper.Reconcile(probe, a.home, local)
	}
	drained := runner.DrainResult{State: api.ReportDraining, LimitedView: scan.Incomplete}
	switch {
	case a.drainer != nil && complete:
		drained = a.drainer.Tick(probe, now, a.home, a.cfg, scan, local, runnersOK)
		a.reload()
	case a.drainer != nil:
		// A failed scan starts the quiet minute and the idle counts again.
		a.drainer.ScanFailed()
	}

	sample, host, err := a.sample(probe, now)
	if err == nil {
		if complete {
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
		trimCores(a.queued)
	} else {
		log.Printf("stats sample failed: %v", err)
	}
	if ctx.Err() != nil || a.revoked {
		return
	}

	beat := api.Heartbeat{
		ProtocolVersion: protocolVersion,
		SentAt:          now.UTC(), Host: hostForWire(host), Samples: a.queued,
		RunnersOK: runnersOK,
		Runners:   make([]api.RunnerState, 0),
		Drain:     a.drainReport(drained),
		JobUsage:  a.usage.Pending(),
	}
	for i := range beat.JobUsage {
		beat.JobUsage[i].Name = wireString(beat.JobUsage[i].Name)
	}
	pipeTaken := a.adminPipeTaken
	if pipeTaken == nil {
		pipeTaken = runner.AdminPipeTakenForReport
	}
	if pipeTaken() {
		beat.Degraded = []string{api.AdmissionAdminPipeTaken}
	}
	if beat.Samples == nil {
		beat.Samples = []api.Sample{}
	}
	if beat.RunnersOK {
		if a.services != nil {
			a.services.Fill(ctx, now, local)
		}
		for _, r := range local {
			beat.Runners = append(beat.Runners, runnerForWire(r))
		}
		data, err := json.Marshal(beat)
		if err == nil && len(data) > 256<<10 && len(beat.JobUsage) > 0 {
			beat.JobUsage = nil // kept for a smaller heartbeat
			data, err = json.Marshal(beat)
		}
		if err == nil && len(data) > 256<<10 {
			log.Print("runner snapshot exceeds heartbeat size limit")
			beat.RunnersOK = false
			beat.Runners = beat.Runners[:0]
		}
	}
	var allow []string
	if a.prov != nil {
		allow = a.allowlist()
		if allow != nil {
			beat.Provision = a.prov.Capability(allow)
			if !scan.Incomplete {
				a.prov.Retry()
			}
		}
	}
	if result, ok := a.send(ctx, beat); ok && a.prov != nil && !scan.Incomplete {
		// Orders are taken only while this machine allows provisioning;
		// without the allowlist they are ignored, not recorded.
		if allow != nil {
			a.prov.Apply(result.Provision, allow, beat.Provision)
		} else if len(result.Provision) > 0 {
			a.warnProvision("provision orders ignored: provisioning is not enabled on this machine")
		}
	}
	if first && complete && ctx.Err() == nil {
		// The answer to the first heartbeat (a drain requested while the
		// machine was down) applies before anything starts.
		a.reload()
		local = runner.Snapshot(a.home, a.cfg, scan.Processes)
		a.keeper.Reconcile(probe, a.home, local)
	}
}

// drainReport is Heartbeat.drain: the instruction held and what the drainer
// saw. Sent in every heartbeat, rev null before the first instruction.
func (a *agentLoop) drainReport(res runner.DrainResult) *api.DrainReport {
	rep := &api.DrainReport{State: api.ReportServing, Boot: a.boot}
	held, ok, err := a.cfg.DrainState()
	if err != nil {
		rep.State = api.ReportDraining
		return rep
	}
	if !ok {
		return rep
	}
	rev := held.Rev
	rep.Rev = &rev
	// Every stop the server has not acknowledged, of any rev, so the
	// evidence reaches its drain whatever the runner snapshot says.
	for _, stop := range held.Stops {
		if !stop.Recorded && stop.RootHash != "" && len(rep.Stops) < 128 {
			rep.Stops = append(rep.Stops, api.StopReport{Rev: stop.Rev, RootHash: stop.RootHash, Name: wireString(stop.Runner),
				SignalledAt: stop.At.UTC(), Interrupted: stop.Interrupted, Unsent: !stop.Sent})
		}
	}
	if held.Desired == config.DesiredDrain {
		if held.Override {
			rep.Override = true
		} else if res.State != "" && res.State != api.ReportServing {
			rep.State, rep.LimitedView, rep.Launchers = res.State, res.LimitedView, res.Launchers
		} else {
			rep.State = api.ReportDraining
		}
	}
	return rep
}

// applyStopAcks marks the stops the server stored. Only a stop of a rev the
// agent no longer holds is forgotten: one of the held rev stays, so it still
// rules out a second signal whatever a reply says.
func (a *agentLoop) applyStopAcks(acks []api.StopAck, machineID string) {
	if len(acks) == 0 {
		return
	}
	acked := map[api.StopAck]bool{}
	for _, ack := range acks {
		acked[ack] = true
	}
	changed := false
	err := config.Locked(a.home, func(tx *config.Tx) error {
		cfg, err := tx.Load()
		if err != nil || cfg.MachineID != machineID {
			return err
		}
		held, ok, err := cfg.DrainState()
		if err != nil || !ok {
			return err
		}
		kept := held.Stops[:0]
		for _, stop := range held.Stops {
			if acked[api.StopAck{Rev: stop.Rev, RootHash: stop.RootHash}] && !stop.Recorded {
				stop.Recorded, changed = true, true
			}
			if stop.Recorded && stop.Rev != held.Rev {
				changed = true
				continue
			}
			kept = append(kept, stop)
		}
		if !changed {
			return nil
		}
		held.Stops = kept
		if err := cfg.SetDrainState(held); err != nil {
			return err
		}
		return tx.Save(cfg)
	})
	if err != nil {
		log.Print("could not record the server's stop acknowledgement")
		return
	}
	if changed {
		a.reload()
	}
}

// applyDrain takes the reply's instruction when the pair (desired, rev)
// differs from the one held. It is written to agent.json first, under the
// config lock, and only if the file still holds the machine the heartbeat
// was sent for; the drainer and the keeper act on the stored state.
func (a *agentLoop) applyDrain(order *api.DrainOrder, machineID string) {
	if order == nil {
		return // an older server: leave the stored state alone
	}
	if order.Desired != config.DesiredServe && order.Desired != config.DesiredDrain {
		if a.warnedDesired != order.Desired {
			log.Print("ignoring an unknown drain instruction from the server")
			a.warnedDesired = order.Desired
		}
		return
	}
	if held, ok, err := a.cfg.DrainState(); err == nil && ok && held.Desired == order.Desired && held.Rev == order.Rev {
		return
	}
	changed := false
	err := config.Locked(a.home, func(tx *config.Tx) error {
		cfg, err := tx.Load()
		if err != nil {
			return err
		}
		if cfg.MachineID != machineID {
			return nil // a late reply for an identity join replaced
		}
		held, ok, _ := cfg.DrainState()
		if ok && held.Desired == order.Desired && held.Rev == order.Rev {
			return nil
		}
		next := config.DrainState{Desired: order.Desired, Rev: order.Rev, MachineID: machineID}
		// A stop of another rev is kept until the server acknowledged it.
		for _, stop := range held.Stops {
			if stop.Rev == order.Rev || !stop.Recorded {
				next.Stops = append(next.Stops, stop)
			}
		}
		if err := cfg.SetDrainState(next); err != nil {
			return err
		}
		changed = true
		return tx.Save(cfg)
	})
	if err != nil {
		log.Print("could not store the drain instruction")
		return
	}
	if changed {
		log.Printf("drain instruction: %s (rev %d)", order.Desired, order.Rev)
		a.reload()
	}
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
		a.usage.Forget()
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

// allowlist is the root-owned allowlist, nil when provisioning is off.
func (a *agentLoop) allowlist() []string {
	allow, err := a.loadAllow()
	switch {
	case err == nil && len(allow) > 0:
		a.provWarned = ""
		return allow
	case err == nil, errors.Is(err, os.ErrNotExist):
		return nil
	default:
		a.warnProvision("provisioning is off: " + err.Error())
		return nil
	}
}

func (a *agentLoop) warnProvision(msg string) {
	if a.provWarned != msg {
		a.provWarned = msg
		log.Print(msg)
	}
}

// send posts one heartbeat; ok and the response when the server took it.
func (a *agentLoop) send(ctx context.Context, beat api.Heartbeat) (api.HeartbeatResponse, bool) {
	now := beat.SentAt
	sentFor := a.cfg.MachineID
	if a.refused != nil && now.Before(a.nextSend) {
		return api.HeartbeatResponse{}, false
	}
	base, err := parseServerURL(a.cfg.ServerURL, a.cfg.AllowHTTP)
	if err != nil {
		log.Print("invalid server transport configuration")
		return api.HeartbeatResponse{}, false
	}
	if protocolVersion > 2 && a.preflighted != a.cfg.ServerURL {
		refused, err := preflight(ctx, a.client, base)
		switch {
		case refused != nil:
			a.refuse(now, refused)
			return api.HeartbeatResponse{}, false
		case err != nil:
			if ctx.Err() == nil {
				log.Printf("server info check failed: %v", err)
				a.setState(now, config.ServerState{State: config.StateUnreachable})
			}
			return api.HeartbeatResponse{}, false
		}
		a.preflighted = a.cfg.ServerURL
	}
	var result api.HeartbeatResponse
	status, err := a.client.request(ctx, base, "/api/agent/v1/heartbeat", a.cfg.AgentToken, beat, &result)
	var refused *upgradeRequiredError
	switch {
	case err == nil:
		a.queued = a.queued[:0]
		a.usage.Sent(beat.JobUsage, result.JobUsageRecorded)
		a.applyDrain(result.Drain, sentFor)
		a.applyStopAcks(result.StopsRecorded, sentFor)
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
		return result, true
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
	return api.HeartbeatResponse{}, false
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

// maxCoreValues bounds the per-core numbers of a queue of samples, so that a
// machine with many cores still fits its queue in one heartbeat (256 KiB).
const maxCoreValues = 16 << 10

// trimCores drops the core lists of the oldest samples over maxCoreValues.
func trimCores(queued []api.Sample) {
	left := maxCoreValues
	for i := len(queued) - 1; i >= 0; i-- {
		c := queued[i].CPU
		if c == nil {
			continue
		}
		if left -= len(c.CoresAvg) + len(c.CoresMax); left < 0 {
			c.CoresAvg, c.CoresMax = nil, nil
		}
	}
}

func hostForWire(host api.Host) api.Host {
	host.Hostname, host.CPUModel = wireString(host.Hostname), wireString(host.CPUModel)
	host.Kernel, host.AgentVersion = wireString(host.Kernel), wireString(host.AgentVersion)
	return host
}

// runnerForWire bounds a runner's strings for the heartbeat. A service
// identity is sent exactly or not at all: the server refuses a field over
// 256 bytes, and a cut name would not be the exact name it resolves.
func runnerForWire(r runner.Local) api.RunnerState {
	state := r.RunnerState
	if state.IdentitySource != api.RunnerIdentityService {
		state.Name = wireString(state.Name)
	} else if len(state.Name) > 256 || len(state.ServiceScopeHint) > 256 ||
		!utf8.ValidString(state.Name) || !utf8.ValidString(state.ServiceScopeHint) {
		state.Name, state.IdentitySource, state.ServiceScopeHint = "", "", ""
	}
	state.ServiceState = api.KnownServiceState(state.ServiceState)
	state.Scope, state.Version = wireString(state.Scope), wireString(state.Version)
	state.Labels = nil
	for _, label := range r.Labels {
		state.Labels = append(state.Labels, wireString(label))
	}
	return state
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
