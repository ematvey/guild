package httpapi

import (
	"context"

	"guild.dev/server/pkg/channels"
)

// channelHarnessAlertPoster bridges machines.ChannelAlertPoster to Guild's
// channels.Store so edge-triggered external harness health alerts land directly
// in the connected Team/Channel feeds.
type channelHarnessAlertPoster struct {
	store *channels.Store
}

func (p *channelHarnessAlertPoster) PostHarnessAlert(ctx context.Context, orgID, channelID, body string) error {
	if p == nil || p.store == nil {
		return nil
	}
	_, err := p.store.PostAgentMessage(ctx, orgID, channelID, "", "", "Machine Monitor", body)
	return err
}
