package api

import (
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl/awldns"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/entity"
	"github.com/anywherelan/awl/service"
)

const (
	ErrorPeerAliasIsNotUniq      = "peer name is not unique"
	ErrorPeerDomainNameIsNotUniq = "domain name is taken by another peer or reserved"
)

// @Tags		Peers
// @Summary	Get known peers info
// @Accept		json
// @Produce	json
// @Success	200	{array}	entity.KnownPeersResponse
// @Router		/peers/get_known [GET]
func (h *Handler) GetKnownPeers(c echo.Context) (err error) {
	result := h.getKnownPeers(false)
	return c.JSON(http.StatusOK, result)
}

func (h *Handler) getKnownPeers(includeDebug bool) []entity.KnownPeersResponse {
	h.conf.RLock()
	result := make([]entity.KnownPeersResponse, 0, len(h.conf.KnownPeers))
	peers := make([]string, 0, len(h.conf.KnownPeers))
	for peerID := range h.conf.KnownPeers {
		peers = append(peers, peerID)
	}
	h.conf.RUnlock()
	sort.Strings(peers)

	now := time.Now()
	for _, peerID := range peers {
		knownPeer, exists := h.conf.GetPeer(peerID)
		if !exists {
			continue
		}

		id := knownPeer.PeerId()
		netStats := h.p2p.NetworkStatsForPeer(id)
		kpr := entity.KnownPeersResponse{
			PeerID:                        peerID,
			Name:                          knownPeer.DisplayName(),
			DisplayName:                   knownPeer.DisplayName(),
			Alias:                         knownPeer.Alias,
			Version:                       config.VersionFromUserAgent(h.p2p.PeerUserAgent(id)),
			IpAddr:                        knownPeer.IPAddr,
			IpAddrV6:                      knownPeer.IPAddrV6,
			DomainName:                    knownPeer.DomainName,
			Connected:                     h.p2p.IsConnected(id),
			Confirmed:                     knownPeer.Confirmed,
			Declined:                      knownPeer.Declined,
			WeAllowUsingAsExitNode:        knownPeer.WeAllowUsingAsExitNode,
			AllowedUsingAsExitNode:        knownPeer.AllowedUsingAsExitNode,
			RemoteVPNGatewayServerEnabled: knownPeer.RemoteVPNGatewayServerEnabled,
			DisableVPNTunneling:           knownPeer.DisableVPNTunneling,
			InviteID:                      knownPeer.InviteID,
			LastSeen:                      knownPeer.LastSeen,
			Connections:                   h.p2p.PeerConnectionsInfo(id),
			NetworkStats:                  netStats,
			NetworkStatsInIECUnits:        StatsInIECUnits(netStats),
			Ping:                          h.p2p.GetPeerLatency(id),
			PeerstoreAddrs:                h.p2p.PeerstoreAddrs(id),
		}
		if info := h.p2p.ReconnectInfo(id); info != nil {
			kpr.Reconnect = &entity.KnownPeerReconnectInfo{
				ReconnectDebugInfo: *info,
				Eager:              knownPeer.ReconnectEagerly(now),
			}
		}
		if includeDebug {
			diagnostics := h.p2p.PeerDiagnostics(id)
			kpr.ConnectionHistory = diagnostics.History
			kpr.OmittedConnectionEvents = diagnostics.Omitted
			kpr.LastHolePunch = diagnostics.LastHolePunch
			status := h.authStatus.LastStatusExchange(id)
			if !status.LastSuccessAt.IsZero() {
				kpr.LastStatusExchangeSuccessAt = &status.LastSuccessAt
			}
			if status.LastError != "" {
				kpr.LastStatusExchangeError = status.LastError
				kpr.LastStatusExchangeErrorAt = &status.LastErrorAt
			}
		}
		result = append(result, kpr)
	}

	// list connected peers first
	sort.SliceStable(result, func(i, j int) bool {
		return result[i].Connected && !result[j].Connected
	})

	return result
}

// @Tags		Peers
// @Summary	Get known peer settings
// @Accept		json
// @Produce	json
// @Param		body	body		entity.PeerIDRequest	true	"Params"
// @Success	200		{object}	config.KnownPeer
// @Failure	400		{object}	api.Error
// @Failure	404		{object}	api.Error
// @Router		/peers/get_known_peer_settings [POST]
func (h *Handler) GetKnownPeerSettings(c echo.Context) (err error) {
	req := entity.PeerIDRequest{}
	err = c.Bind(&req)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if err = c.Validate(req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	knownPeer, exists := h.conf.GetPeer(req.PeerID)
	if !exists {
		return c.JSON(http.StatusNotFound, ErrorMessage("peer not found"))
	}

	return c.JSON(http.StatusOK, knownPeer)
}

// @Tags		Peers
// @Summary	Update peer settings
// @Accept		json
// @Produce	json
// @Param		body	body	entity.UpdatePeerSettingsRequest	true	"Params"
// @Success	200		"OK"
// @Failure	400		{object}	api.Error
// @Failure	404		{object}	api.Error
// @Router		/peers/update_settings [POST]
func (h *Handler) UpdatePeerSettings(c echo.Context) (err error) {
	req := entity.UpdatePeerSettingsRequest{}
	err = c.Bind(&req)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if err = c.Validate(req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	} else if !awldns.IsValidDomainName(req.DomainName) {
		return c.JSON(http.StatusBadRequest, ErrorMessage("invalid domain name"))
	}

	req.Alias = strings.TrimSpace(req.Alias)

	// Read, validate and write under a single critical section so the peer can't
	// change between the lookup and the write, and so the uniqueness checks stay
	// consistent with the write.
	h.conf.Lock()
	defer h.conf.Unlock()
	knownPeer, exists := h.conf.GetPeerUnlocked(req.PeerID)
	if !exists {
		return c.JSON(http.StatusNotFound, ErrorMessage("peer not found"))
	}
	if !h.conf.IsUniqPeerAliasUnlocked(req.PeerID, req.Alias) {
		return c.JSON(http.StatusBadRequest, ErrorMessage(ErrorPeerAliasIsNotUniq))
	}
	if !h.conf.IsUniqDomainNameUnlocked(req.PeerID, req.DomainName) {
		return c.JSON(http.StatusBadRequest, ErrorMessage(ErrorPeerDomainNameIsNotUniq))
	}
	if req.IPAddr != "" {
		if checkIPErr := h.conf.CheckPeerIPUnlocked(req.IPAddr, knownPeer.PeerID); checkIPErr != nil {
			return c.JSON(http.StatusBadRequest, ErrorMessage(checkIPErr.Error()))
		}
		knownPeer.IPAddr = req.IPAddr
	}

	knownPeer.Alias = req.Alias
	knownPeer.DomainName = req.DomainName
	knownPeer.WeAllowUsingAsExitNode = req.AllowUsingAsExitNode
	if req.DisableVPNTunneling != nil {
		knownPeer.DisableVPNTunneling = *req.DisableVPNTunneling
	}

	h.conf.UpsertPeerUnlocked(knownPeer)

	peerID := knownPeer.PeerId()
	go func() {
		_ = h.authStatus.ExchangeNewStatusInfo(h.ctx, peerID, knownPeer)
	}()

	return c.NoContent(http.StatusOK)
}

// @Tags		Peers
// @Summary	Invite new peer
// @Accept		json
// @Produce	json
// @Param		body	body	entity.FriendRequest	true	"Params"
// @Success	200		"OK"
// @Failure	400		{object}	api.Error
// @Failure	500		{object}	api.Error
// @Router		/peers/invite_peer [POST]
func (h *Handler) SendFriendRequest(c echo.Context) (err error) {
	req := entity.FriendRequest{}
	err = c.Bind(&req)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if err = c.Validate(req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	peerId, err := peer.Decode(req.PeerID)
	if err != nil {
		return c.JSON(http.StatusBadRequest,
			ErrorMessage("Invalid hex-encoded multihash representing of a peer ID"))
	}

	if req.PeerID == h.conf.P2pNode.PeerID {
		return c.JSON(http.StatusBadRequest,
			ErrorMessage("You can't add yourself"))
	}

	err = h.authStatus.AddPeer(h.ctx, service.AddPeerParams{
		PeerID:               peerId,
		Alias:                req.Alias,
		IPAddr:               req.IPAddr,
		AllowUsingAsExitNode: req.AllowUsingAsExitNode,
		PendingInviteToken:   req.Token,
	})
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}

	return c.NoContent(http.StatusOK)
}

// @Tags		Peers
// @Summary	Accept new peer's invitation
// @Accept		json
// @Produce	json
// @Param		body	body	entity.FriendRequestReply	true	"Params"
// @Success	200		"OK"
// @Failure	400		{object}	api.Error
// @Failure	500		{object}	api.Error
// @Router		/peers/accept_peer [POST]
func (h *Handler) AcceptFriend(c echo.Context) (err error) {
	req := entity.FriendRequestReply{}
	err = c.Bind(&req)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if err = c.Validate(req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	peerId, err := peer.Decode(req.PeerID)
	if err != nil {
		return c.JSON(http.StatusBadRequest,
			ErrorMessage("Invalid hex-encoded multihash representing of a peer ID"))
	}

	if req.PeerID == h.conf.P2pNode.PeerID {
		return c.JSON(http.StatusBadRequest,
			ErrorMessage("You can't add yourself"))
	}

	authRequestsMap := h.authStatus.GetIngoingAuthRequests()
	auth, exist := authRequestsMap[req.PeerID]
	if !exist {
		return c.JSON(http.StatusBadRequest, ErrorMessage("Peer did not send you friend request"))
	}

	if req.Decline {
		h.authStatus.BlockPeer(peerId, auth.Name)
		return c.NoContent(http.StatusOK)
	}

	err = h.authStatus.AddPeer(h.ctx, service.AddPeerParams{
		PeerID:               peerId,
		Name:                 auth.Name,
		Alias:                req.Alias,
		Confirmed:            true,
		IPAddr:               req.IPAddr,
		AllowUsingAsExitNode: req.AllowUsingAsExitNode,
	})
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}

	return c.NoContent(http.StatusOK)
}

// @Tags		Peers
// @Summary	Get ingoing auth requests
// @Accept		json
// @Produce	json
// @Success	200	{array}	entity.AuthRequest
// @Router		/peers/auth_requests [GET]
func (h *Handler) GetAuthRequests(c echo.Context) (err error) {
	authRequestsMap := h.authStatus.GetIngoingAuthRequests()
	authRequests := make([]entity.AuthRequest, 0, len(authRequestsMap))

	// Maintain peer IDs order
	peerIDs := make([]string, 0, len(authRequestsMap))
	for peerID := range authRequestsMap {
		peerIDs = append(peerIDs, peerID)
	}
	sort.Strings(peerIDs)
	suggestedIPs := make([]netip.Addr, 0, len(authRequestsMap))

	h.conf.RLock()
	defer h.conf.RUnlock()

	for _, peerID := range peerIDs {
		req := authRequestsMap[peerID]
		// The address the peer would get on the first status exchange. Two
		// requests are not offered the same one.
		var suggestedIP string
		addr, _, err := h.conf.AllocPeerIPUnlocked(peerID, req.IPv4Addr, suggestedIPs)
		if err != nil {
			h.logger.Warnf("suggest IP for auth request from %s: %v", peerID, err)
		} else {
			suggestedIPs = append(suggestedIPs, addr)
			suggestedIP = addr.String()
		}

		authRequests = append(authRequests, entity.AuthRequest{
			AuthPeer:    req,
			PeerID:      peerID,
			SuggestedIP: suggestedIP,
		})
	}
	return c.JSON(http.StatusOK, authRequests)
}

// @Tags		Peers
// @Summary	Remove known peer
// @Accept		json
// @Produce	json
// @Param		body	body	entity.PeerIDRequest	true	"Params"
// @Success	200		"OK"
// @Failure	400		{object}	api.Error
// @Failure	404		{object}	api.Error
// @Failure	409		{object}	api.Error
// @Router		/peers/remove [POST]
func (h *Handler) RemovePeer(c echo.Context) (err error) {
	req := entity.PeerIDRequest{}
	err = c.Bind(&req)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if err = c.Validate(req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	peerId, err := peer.Decode(req.PeerID)
	if err != nil {
		return c.JSON(http.StatusBadRequest,
			ErrorMessage("Invalid hex-encoded multihash representing of a peer ID"))
	}

	// Refuse to remove the peer while it is the active VPN gateway: doing so
	// would leave the TUN default route / DNS installed with nothing bound and
	// black-hole all non-local traffic. The user must disable gateway client
	// mode first (an explicit, reversible action).
	h.conf.RLock()
	isActiveGateway := h.conf.VPNGateway.ClientEnabled && h.conf.VPNGateway.GatewayPeerID == req.PeerID
	h.conf.RUnlock()
	if isActiveGateway {
		return c.JSON(http.StatusConflict,
			ErrorMessage("disable VPN gateway before removing this peer"))
	}

	knownPeer, exists := h.conf.RemovePeer(req.PeerID)
	if !exists {
		return c.JSON(http.StatusNotFound, ErrorMessage("peer not found"))
	}

	h.p2p.UnprotectPeer(peerId)
	h.p2p.ForgetPeerHistory(peerId)
	h.authStatus.BlockPeer(peerId, knownPeer.DisplayName())

	return c.NoContent(http.StatusOK)
}

// @Tags		Peers
// @Summary	Get blocked peers info
// @Accept		json
// @Produce	json
// @Success	200	{array}	config.BlockedPeer
// @Router		/peers/get_blocked [GET]
func (h *Handler) GetBlockedPeers(c echo.Context) (err error) {
	h.conf.RLock()
	result := make([]config.BlockedPeer, 0, len(h.conf.BlockedPeers))

	for _, blockedPeer := range h.conf.BlockedPeers {
		result = append(result, blockedPeer)
	}

	sort.SliceStable(result, func(i, j int) bool {
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})

	h.conf.RUnlock()

	return c.JSON(http.StatusOK, result)
}

// @Tags		Peers
// @Summary	Unblock peer
// @Accept		json
// @Produce	json
// @Param		body	body	entity.PeerIDRequest	true	"Params"
// @Success	200		"OK"
// @Failure	400		{object}	api.Error
// @Failure	404		{object}	api.Error
// @Router		/peers/unblock [POST]
func (h *Handler) UnblockPeer(c echo.Context) (err error) {
	req := entity.PeerIDRequest{}
	err = c.Bind(&req)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if err = c.Validate(req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorMessage(err.Error()))
	}
	if _, err = peer.Decode(req.PeerID); err != nil {
		return c.JSON(http.StatusBadRequest,
			ErrorMessage("Invalid hex-encoded multihash representing of a peer ID"))
	}

	// Unlike blocking, this sends the peer nothing: it is not in KnownPeers, and
	// a status info without Declined would read as a confirmation on its side.
	if !h.conf.RemoveBlockedPeer(req.PeerID) {
		return c.JSON(http.StatusNotFound, ErrorMessage("peer is not blocked"))
	}

	return c.NoContent(http.StatusOK)
}
