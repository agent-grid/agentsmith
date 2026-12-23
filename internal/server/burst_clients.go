package server

import (
	"context"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/burst/azure"
	"github.com/agent-grid/agentsmith/internal/burst/ghrunners"
	"github.com/agent-grid/agentsmith/internal/github"
)

// burstMayCallOut is the one switch for real calls to Azure, and for the calls
// to GitHub's organization runner API that on-demand runners need. While it is
// false no build makes one, whatever is stored. The poller reads runner groups
// with its own credential, as before (runnergroups_poll.go).
//
// It is separate from burst_unavailable (burst_settings.go), which refuses the
// mode "on"; allowing "on" needs both, on purpose.
const burstMayCallOut = false

// burstAccess is all that the clients are made from. It holds credentials:
// never log it.
type burstAccess struct {
	install             string // burst.NewInstallID
	azure               api.AzureSettings
	azureSecret, github string
}

// burstClients are the ways out.
type burstClients struct {
	cloud      burst.Cloud
	runners    burst.Runners
	checkGroup func(ctx context.Context, poll *github.Client, org, name string, repos []string) (int64, error)
}

// openBurst makes the real clients, nil while burstMayCallOut is false. It is
// the only place that does (TestBurstOneWayOut). base is "" for github.com.
func openBurst(base string, a burstAccess) (*burstClients, error) {
	if !burstMayCallOut {
		return nil, nil
	}
	runners, err := ghrunners.New(base, a.github, api.Version)
	if err != nil {
		return nil, err
	}
	cloud, err := azure.New(azure.Config{InstallID: a.install, SubscriptionID: a.azure.SubscriptionID, TenantID: a.azure.TenantID, ClientID: a.azure.ClientID,
		ResourceGroup: a.azure.ResourceGroup, Region: a.azure.Region, SubnetID: a.azure.SubnetID, ImageID: a.azure.ImageID, VMSize: a.azure.VMSize}, a.azureSecret)
	if err != nil {
		return nil, err
	}
	return &burstClients{cloud, runners, runners.CheckGroup}, nil
}
