package main

import (
	"context"
	"fmt"

	"github.com/gen2brain/beeep"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/embeds"
)

func subscribeToNotifications(ctx context.Context, app *awl.Application) {
	awlevent.WrapSubscriptionToCallback(ctx, func(evt interface{}) {
		authRequest := evt.(awlevent.ReceivedAuthRequest)
		title := "Anywherelan: incoming friend request"
		if authRequest.Name != "" {
			title = fmt.Sprintf("Anywherelan: friend request from %s", authRequest.Name)
		}
		notifyErr := beeep.Notify(title, "PeerID: \n"+authRequest.PeerID, embeds.GetIconPath())
		if notifyErr != nil {
			logger.Errorf("show notification: incoming friend request: %v", notifyErr)
		}
	}, app.Eventbus, new(awlevent.ReceivedAuthRequest))

	// VPN gateway reachability: notify the user when the connection to their
	// selected VPN gateway peer goes up or down.
	conf := app.Conf
	awlevent.WrapSubscriptionToCallback(ctx, func(evt interface{}) {
		change := evt.(awlevent.VPNGatewayConnectivityChanged)
		peerName := change.PeerID
		if kp, ok := conf.GetPeer(change.PeerID); ok {
			peerName = kp.DisplayName()
		}
		var title, body string
		if change.Connected {
			title = "Anywherelan: VPN gateway connected"
			body = fmt.Sprintf("Connected to: %s", peerName)
		} else {
			title = "Anywherelan: VPN gateway disconnected"
			body = fmt.Sprintf("Lost connection to: %s", peerName)
		}
		notifyErr := beeep.Notify(title, body, embeds.GetIconPath())
		if notifyErr != nil {
			logger.Errorf("show notification: vpn gateway connectivity: %v", notifyErr)
		}
	}, app.Eventbus, new(awlevent.VPNGatewayConnectivityChanged))
}
