package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pProtocol "github.com/libp2p/go-libp2p/core/protocol"

	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/metrics"
	"github.com/anywherelan/awl/protocol"
)

const (
	backgroundExchangeStatusInfoInterval = 5 * time.Minute
	backgroundRetryAuthRequests          = 5 * time.Minute
)

// Incoming auth requests waiting for a manual accept, see addIngoingAuthUnlocked.
const (
	maxIngoingAuths = 20
	// A sender repeats its request every backgroundRetryAuthRequests while it
	// is connected, so a request not repeated for three intervals is stale.
	staleIngoingAuthAge = 3 * backgroundRetryAuthRequests
)

// exchangeStreamTimeout bounds a whole auth or status exchange, so that a peer
// that opens a stream and goes silent does not hold it forever. A variable for tests.
var exchangeStreamTimeout = 10 * time.Second

// ErrUnknownPeer is returned instead of sending a status info or an auth
// request to a peer we do not keep in KnownPeers. Both read as "you are in my
// peers" on the other side, see confirmKnownPeer. A blocked peer still gets its
// Declined status info.
var ErrUnknownPeer = errors.New("peer is unknown")

type P2p interface {
	ConnectPeer(ctx context.Context, peerID peer.ID) error
	IsConnected(peerID peer.ID) bool
	HasDirectConnection(peerID peer.ID) bool
	NewStream(ctx context.Context, id peer.ID, proto libp2pProtocol.ID) (network.Stream, error)
	NewStreamMulti(ctx context.Context, id peer.ID, protos ...libp2pProtocol.ID) (network.Stream, error)
	NewStreamWithDedicatedConn(ctx context.Context, id peer.ID, proto libp2pProtocol.ID) (network.Stream, error)
	SubscribeConnectionEvents(onConnected, onDisconnected func(network.Network, network.Conn))
	RecordPeerLatency(id peer.ID, rtt time.Duration)
}

type AuthStatus struct {
	ingoingAuths    map[peer.ID]ingoingAuth
	outgoingAuths   map[peer.ID]protocol.AuthPeer
	statusExchanges map[peer.ID]StatusExchange
	authsLock       sync.RWMutex
	logger          *log.ZapEventLogger
	p2p             P2p
	conf            *config.Config
	authsEmitter    awlevent.Emitter
	inviteEmitter   awlevent.Emitter
	// now is time.Now, replaced in tests
	now func() time.Time
}

// ingoingAuth is an incoming auth request waiting for a manual accept.
type ingoingAuth struct {
	protocol.AuthPeer
	// lastRequest is when the peer last sent the request
	lastRequest time.Time
}

// StatusExchange tracks both directions for one peer during this run.
// A success clears the previous error and its timestamp.
type StatusExchange struct {
	LastSuccessAt time.Time
	LastErrorAt   time.Time
	LastError     string
}

func NewAuthStatus(p2pService P2p, conf *config.Config, eventbus awlevent.Bus) *AuthStatus {
	emitter, err := eventbus.Emitter(new(awlevent.ReceivedAuthRequest))
	if err != nil {
		panic(err)
	}
	inviteEmitter, err := eventbus.Emitter(new(awlevent.InviteRedeemed))
	if err != nil {
		panic(err)
	}

	auth := &AuthStatus{
		ingoingAuths:    make(map[peer.ID]ingoingAuth),
		outgoingAuths:   make(map[peer.ID]protocol.AuthPeer),
		statusExchanges: make(map[peer.ID]StatusExchange),
		logger:          log.Logger("awl/service/status"),
		p2p:             p2pService,
		conf:            conf,
		authsEmitter:    emitter,
		inviteEmitter:   inviteEmitter,
		now:             time.Now,
	}
	auth.restoreOutgoingAuths()
	p2pService.SubscribeConnectionEvents(auth.onPeerConnected, auth.onPeerDisconnected)
	return auth
}

// countUnreadRequest counts a received auth or status request that could not
// be read. The deadline error differs between yamux and QUIC, but both are
// net.Error with Timeout.
func countUnreadRequest(request string, err error) {
	reason := "read_error"
	var netErr net.Error
	switch {
	case errors.Is(err, protocol.ErrMessageTooLarge):
		reason = "message_too_large"
	case errors.As(err, &netErr) && netErr.Timeout():
		reason = "read_timeout"
	}
	metrics.PeersReceivedRequestsDroppedTotal.WithLabelValues(request, reason).Inc()
}

func (s *AuthStatus) StatusStreamHandler(stream network.Stream) {
	metrics.PeersStatusRequestsReceivedTotal.Inc()
	defer func() {
		_ = stream.Close()
	}()
	_ = stream.SetDeadline(time.Now().Add(exchangeStreamTimeout))

	remotePeer := stream.Conn().RemotePeer()
	peerID := remotePeer.String()
	knownPeer, known := s.conf.GetPeer(peerID)
	_, isBlocked := s.conf.GetBlockedPeer(peerID)
	if !known && !isBlocked {
		// A pending auth request tells a peer that waits for our answer from one
		// that believes it is in our peers.
		s.authsLock.RLock()
		authPeer, hasAuthRequest := s.ingoingAuths[remotePeer]
		s.authsLock.RUnlock()
		s.logger.Infof("Unknown peer %s (%s) tried to exchange status info, pending auth request: %v, address %s",
			authPeer.Name, peerID, hasAuthRequest, stream.Conn().RemoteMultiaddr())
		return
	}

	// Receiving info
	oppositePeerInfo, err := protocol.ReceiveStatus(stream)
	if err != nil {
		countUnreadRequest("status", err)
		s.recordStatusExchange(remotePeer, knownPeer, "inbound", fmt.Errorf("receiving status info: %w", err))
		s.logger.Errorf("receiving status info from %s: %v", peerID, err)
		return
	}
	s.dropOutgoingAuth(remotePeer)

	// Sending info
	myPeerInfo := s.createPeerInfo(knownPeer, s.conf.NodeName(), isBlocked)
	err = protocol.SendStatus(stream, myPeerInfo)
	if err != nil {
		s.recordStatusExchange(remotePeer, knownPeer, "inbound", fmt.Errorf("sending status reply: %w", err))
		s.logger.Errorf("sending status info to %s as an answer: %v", peerID, err)
	} else {
		s.recordStatusExchange(remotePeer, knownPeer, "inbound", nil)
	}

	if isBlocked {
		return
	}

	s.processPeerStatusInfo(remotePeer, oppositePeerInfo)
}

func (s *AuthStatus) ExchangeNewStatusInfo(ctx context.Context, remotePeerID peer.ID, knownPeer config.KnownPeer) error {
	s.authsLock.Lock()
	delete(s.ingoingAuths, remotePeerID)
	s.authsLock.Unlock()

	err := s.p2p.ConnectPeer(ctx, remotePeerID)
	if err != nil {
		s.recordStatusExchange(remotePeerID, knownPeer, "outbound", fmt.Errorf("connecting: %w", err))
		return err
	}

	stream, err := s.p2p.NewStream(ctx, remotePeerID, protocol.GetStatusMethod)
	if err != nil {
		s.recordStatusExchange(remotePeerID, knownPeer, "outbound", fmt.Errorf("opening status stream: %w", err))
		return err
	}
	defer func() {
		_ = stream.Close()
	}()
	_ = stream.SetDeadline(time.Now().Add(exchangeStreamTimeout))

	// Checked this late on purpose: the peer may have been removed or unblocked
	// while we were connecting, and the knownPeer we were handed is older still.
	// Its settings may have changed as well, so what we announce is read now.
	_, isBlocked := s.conf.GetBlockedPeer(remotePeerID.String())
	knownPeer, known := s.conf.GetPeer(remotePeerID.String())
	if !known && !isBlocked {
		return ErrUnknownPeer
	}

	metrics.PeersStatusRequestsSentTotal.Inc()

	myPeerInfo := s.createPeerInfo(knownPeer, s.conf.NodeName(), isBlocked)
	timeStarted := time.Now()
	err = protocol.SendStatus(stream, myPeerInfo)
	if err != nil {
		err = fmt.Errorf("sending status info: %w", err)
		s.recordStatusExchange(remotePeerID, knownPeer, "outbound", err)
		return err
	}

	oppositePeerInfo, err := protocol.ReceiveStatus(stream)
	if err != nil {
		err = fmt.Errorf("receiving status info: %w", err)
		s.recordStatusExchange(remotePeerID, knownPeer, "outbound", err)
		return err
	}
	s.p2p.RecordPeerLatency(remotePeerID, time.Since(timeStarted))

	s.recordStatusExchange(remotePeerID, knownPeer, "outbound", nil)
	if isBlocked {
		return nil
	}

	s.processPeerStatusInfo(remotePeerID, oppositePeerInfo)

	return nil
}

func (s *AuthStatus) LastStatusExchange(id peer.ID) StatusExchange {
	s.authsLock.RLock()
	defer s.authsLock.RUnlock()
	return s.statusExchanges[id]
}

func (s *AuthStatus) recordStatusExchange(id peer.ID, knownPeer config.KnownPeer, direction string, err error) {
	var result StatusExchange
	if err != nil {
		result.LastError = direction + ": " + err.Error()
	}

	// Inbound and outbound exchanges can finish together. Only one
	// of them should see the first success.
	s.authsLock.Lock()
	previous := s.statusExchanges[id]
	if err == nil {
		result.LastSuccessAt = s.now()
	} else {
		result.LastSuccessAt = previous.LastSuccessAt
		result.LastErrorAt = s.now()
	}
	s.statusExchanges[id] = result
	s.authsLock.Unlock()

	if err != nil {
		return
	}
	logf := s.logger.Debugf
	if previous.LastSuccessAt.IsZero() {
		logf = s.logger.Infof
	}
	logf("successfully exchanged status info (%s) with %s (%s)", direction, knownPeer.DisplayName(), id)
}

func (s *AuthStatus) BlockPeer(peerID peer.ID, name string) {
	s.conf.UpsertBlockedPeer(peerID.String(), name)
	s.clearSelectedExitNode(peerID.String())

	// Drop the pending incoming request synchronously, as AddPeer does, so the
	// caller (AcceptFriend declining) observes it gone on return. Done after
	// the block is stored: AuthStreamHandler rechecks it under the same lock.
	s.authsLock.Lock()
	delete(s.ingoingAuths, peerID)
	s.authsLock.Unlock()

	// Stop retrying our own auth request to a peer we just blocked or removed.
	s.dropOutgoingAuth(peerID)

	go func() {
		_ = s.ExchangeNewStatusInfo(context.Background(), peerID, config.KnownPeer{})
	}()
}

func (s *AuthStatus) createPeerInfo(peer config.KnownPeer, myPeerName string, declined bool) protocol.PeerStatusInfo {
	if declined {
		return protocol.PeerStatusInfo{
			Declined: true,
		}
	}
	s.conf.RLock()
	vpnGatewayServerEnabled := s.conf.VPNGateway.ServerEnabled
	s.conf.RUnlock()

	var ipv6Addr string
	if prefix, ok := s.conf.VPNPrefixV6(); ok {
		ipv6Addr = prefix.Addr().String()
	}

	return protocol.PeerStatusInfo{
		Name:                    myPeerName,
		AllowUsingAsExitNode:    peer.WeAllowUsingAsExitNode,
		VPNGatewayServerEnabled: vpnGatewayServerEnabled,
		IPv4Addr:                s.ownIPv4(),
		IPv6Addr:                ipv6Addr,
	}
}

// ownIPv4 returns our awl IPv4 address as we announce it to peers.
func (s *AuthStatus) ownIPv4() string {
	if prefix := s.conf.VPNPrefix(); prefix.IsValid() {
		return prefix.Addr().String()
	}
	return ""
}

// processPeerStatusInfo merges the status info received from peerID into the
// stored KnownPeer. It touches only the status-owned fields via UpdatePeerFields
// so that a concurrent settings update (e.g. IPAddr) is not clobbered. No-op if
// the peer is no longer known.
func (s *AuthStatus) processPeerStatusInfo(remotePeer peer.ID, peerInfo protocol.PeerStatusInfo) {
	if peerInfo.Declined {
		s.declineKnownPeer(remotePeer)
		return
	}

	peerID := remotePeer.String()
	s.conf.UpdatePeerFields(peerID, func(peer *config.KnownPeer) {
		peer.LastSeen = time.Now()
		peer.Name = peerInfo.Name
		peer.Confirmed = true
		peer.Declined = false
		// The invite token has done its job once the peer confirms us
		peer.PendingInviteToken = ""
		if peer.DomainName == "" {
			peer.DomainName = s.conf.GenUniqDomainNameUnlocked(peerID, peer.DisplayName())
		}
		if peer.Alias == "" {
			peer.Alias = s.conf.GenUniqPeerAliasUnlocked(peer.Name, peer.Alias)
		}
		s.updatePeerIPv4Unlocked(peer, peerInfo.IPv4Addr)
		s.updatePeerIPv6Unlocked(peer, peerInfo.IPv6Addr)
		peer.AllowedUsingAsExitNode = peerInfo.AllowUsingAsExitNode
		peer.RemoteVPNGatewayServerEnabled = peerInfo.VPNGatewayServerEnabled
	})

	if !peerInfo.AllowUsingAsExitNode {
		s.clearSelectedExitNode(peerID)
	}
}

// confirmKnownPeer records that the remote peer keeps us in its KnownPeers, as
// proved by the auth exchange: either the peer sent us an auth request, which
// only a peer that has added us does, or it answered ours with Confirmed. name
// is how the peer calls itself, empty when the answer is all we have. The rest
// of what we know about the peer still comes with the status exchange. No-op if
// the peer is no longer known.
func (s *AuthStatus) confirmKnownPeer(remotePeer peer.ID, name string) {
	s.conf.UpdatePeerFields(remotePeer.String(), func(peer *config.KnownPeer) {
		peer.Confirmed = true
		peer.Declined = false
		// The invite token has done its job once the peer confirms us
		peer.PendingInviteToken = ""
		if peer.Name == "" {
			peer.Name = name
		}
	})

	s.dropOutgoingAuth(remotePeer)
}

// declineKnownPeer records that the remote peer has blocked us, whichever
// exchange brought the news. A peer that blocks us does not keep us in its
// KnownPeers, so Confirmed goes too. No-op if the peer is no longer known.
func (s *AuthStatus) declineKnownPeer(remotePeer peer.ID) {
	peerID := remotePeer.String()
	// TODO: emit an awlevent (analogous to VPNGatewayConnectivityChanged) when
	//  a peer explicitly declines us, so the UI can surface it immediately. The
	//  peer stays in KnownPeers as not-confirmed (including if it was our VPN
	//  gateway — we keep the binding even though it will no longer forward).
	s.conf.UpdatePeerFields(peerID, func(peer *config.KnownPeer) {
		peer.LastSeen = time.Now()
		peer.Declined = true
		peer.Confirmed = false
		peer.PendingInviteToken = ""
	})

	s.clearSelectedExitNode(peerID)
	s.dropOutgoingAuth(remotePeer)
}

func (s *AuthStatus) dropOutgoingAuth(peerID peer.ID) {
	s.authsLock.Lock()
	delete(s.outgoingAuths, peerID)
	s.authsLock.Unlock()
}

// updatePeerIPv4Unlocked gives peer an IPv4 address on the first status
// exchange: the one it announced (empty if none) if it is free in our subnet,
// otherwise one derived from its peer ID. An address already set, by the user
// or by an earlier status, is kept. Called under the config write lock, which
// makes the uniqueness check and the assignment atomic.
func (s *AuthStatus) updatePeerIPv4Unlocked(peer *config.KnownPeer, announced string) {
	if peer.IPAddr != "" {
		if announced != "" && peer.IPAddr != announced {
			s.logger.Debugf("peer %s announced IP %s, keeping previously assigned %s", peer.PeerID, announced, peer.IPAddr)
		}
		return
	}

	addr, rejectErr, err := s.conf.AllocPeerIPUnlocked(peer.PeerID, announced, nil)
	if err != nil {
		s.logger.Errorf("assign IP to peer %s (announced %s): %v", peer.PeerID, announced, err)
		return
	} else if rejectErr != nil {
		s.logger.Warnf("peer %s announced IP %q, rejected: %v; assigned %s instead", peer.PeerID, announced, rejectErr, addr)
	}
	peer.IPAddr = addr.String()
}

// updatePeerIPv6Unlocked applies the IPv6 address the peer announced (empty if
// none) to peer. The address is assigned once, later announcements only toggle
// RemoteIPv6Enabled. Called under the config write lock, which makes the
// uniqueness check and the assignment atomic.
func (s *AuthStatus) updatePeerIPv6Unlocked(peer *config.KnownPeer, announced string) {
	peer.RemoteIPv6Enabled = announced != ""
	if announced == "" {
		return
	}
	if peer.IPAddrV6 != "" {
		if peer.IPAddrV6 != announced {
			s.logger.Debugf("peer %s announced IPv6 %s, keeping previously assigned %s", peer.PeerID, announced, peer.IPAddrV6)
		}
		return
	}

	addr, rejectErr, err := s.conf.AllocPeerIPv6Unlocked(peer.PeerID, announced)
	if errors.Is(err, config.ErrIPv6Disabled) {
		return
	} else if err != nil {
		s.logger.Errorf("assign IPv6 to peer %s (announced %s): %v", peer.PeerID, announced, err)
		return
	} else if rejectErr != nil {
		s.logger.Warnf("peer %s announced IPv6 %q, rejected: %v; assigned %s instead", peer.PeerID, announced, rejectErr, addr)
	}
	peer.IPAddrV6 = addr.String()
}

// clearSelectedExitNode drops peerID as our SOCKS5 exit node if it is the one
// currently selected. Called when the peer declines us or revokes the
// permission, and when we block or remove the peer: we never select an exit
// node on the peer's behalf, but we do stop using one that no longer allows it
// or that we no longer keep.
func (s *AuthStatus) clearSelectedExitNode(peerID string) {
	s.conf.Lock()
	if s.conf.SOCKS5.UsingPeerID != peerID {
		s.conf.Unlock()
		return
	}
	s.conf.SOCKS5.UsingPeerID = ""
	s.conf.Save()
	s.conf.Unlock()
	s.conf.NotifyRoutingChanged()
}

func (s *AuthStatus) AuthStreamHandler(stream network.Stream) {
	metrics.PeersAuthRequestsReceivedTotal.Inc()
	defer func() {
		_ = stream.Close()
	}()
	_ = stream.SetDeadline(time.Now().Add(exchangeStreamTimeout))

	remotePeer := stream.Conn().RemotePeer()
	peerID := remotePeer.String()
	authPeer, err := protocol.ReceiveAuth(stream)
	if err != nil {
		countUnreadRequest("auth", err)
		s.logger.Errorf("receiving auth from %s: %v", peerID, err)
		return
	}

	// The invite token is a bearer secret: it is consumed here and dropped, so
	// that it is never stored in ingoingAuths, emitted, or returned by API.
	inviteToken := authPeer.Token
	authPeer.Token = ""

	_, isBlocked := s.conf.GetBlockedPeer(peerID)
	_, known := s.conf.GetPeer(peerID)
	s.conf.RLock()
	autoAccept := s.conf.P2pNode.AutoAcceptAuthRequests
	s.conf.RUnlock()

	// A peer we have added ourselves asks for us too: that is all a mutual add
	// takes, nobody has to accept anything.
	if known && !isBlocked {
		s.confirmKnownPeer(remotePeer, authPeer.Name)
	}

	// An invite only ever lets a new peer in.
	// A peer already in KnownPeers is kept as is, we don't apply settings from the invite to it.
	// Blocking outranks an invite.
	var (
		invite      config.Invite
		inviteValid bool
	)
	if !isBlocked && !known {
		invite, inviteValid = s.checkInvite(inviteToken, peerID)
	}

	if !isBlocked && !known && (inviteValid || autoAccept) {
		// A false here means the add lost a race for the invite.
		known = s.addPeerFromAuth(remotePeer, authPeer, invite, inviteValid)
	}

	// Whoever we did not take in above is offered for a manual accept.
	// This is the ordinary path for a peer with no invite and no auto-accept, and the
	// fallback for an auto-add that lost a race.
	if !isBlocked && !known {
		s.authsLock.Lock()
		// Checked again under the lock: the peer may have been declined or added
		// since the checks above.
		_, isBlocked = s.conf.GetBlockedPeer(peerID)
		_, known = s.conf.GetPeer(peerID)
		var added bool
		if !isBlocked && !known {
			added = s.addIngoingAuthUnlocked(remotePeer, authPeer)
		}
		s.authsLock.Unlock()

		if added {
			_ = s.authsEmitter.Emit(awlevent.ReceivedAuthRequest{
				AuthPeer: authPeer,
				PeerID:   peerID,
			})
		}
	}

	authResponse := protocol.AuthPeerResponse{Confirmed: known, Declined: isBlocked}
	err = protocol.SendAuthResponse(stream, authResponse)
	if err != nil {
		s.logger.Errorf("sending auth response to %s as an answer: %v", peerID, err)
		return
	}

	s.logger.Infof("Successfully received auth from %s (%s)", authPeer.Name, peerID)
}

// checkInvite looks up a token from an auth request, without consuming anything.
func (s *AuthStatus) checkInvite(token, peerID string) (config.Invite, bool) {
	if token == "" {
		return config.Invite{}, false
	}

	invite, err := s.conf.CheckInvite(token)
	if err != nil {
		if reason := inviteRejectionReason(err); reason != "" {
			metrics.InviteTokensRejectedTotal.WithLabelValues(reason).Inc()
		}
		s.logger.Infof("peer %s presented an unusable invite token: %v", peerID, err)
		return config.Invite{}, false
	}

	return invite, true
}

func inviteRejectionReason(err error) string {
	switch {
	case errors.Is(err, config.ErrInviteExpired):
		return "expired"
	case errors.Is(err, config.ErrInviteRevoked):
		return "revoked"
	case errors.Is(err, config.ErrInviteUsedUp):
		return "used_up"
	case errors.Is(err, config.ErrInviteNotFound):
		return "unknown"
	}
	return ""
}

// addPeerFromAuth adds a peer that arrived with a valid invite token or under AutoAcceptAuthRequests.
// A valid token has a priority and applies the invite's settings.
func (s *AuthStatus) addPeerFromAuth(remotePeer peer.ID, authPeer protocol.AuthPeer, invite config.Invite, inviteValid bool) bool {
	params := AddPeerParams{
		PeerID:        remotePeer,
		Name:          authPeer.Name,
		Confirmed:     true,
		UniquifyAlias: true,
	}
	if inviteValid {
		// The invite's own settings are read by AddPeer, from the invite it
		// redeems — not copied from the check above, which is only advisory.
		params.RedeemInviteToken = invite.Token
	}

	err := s.AddPeer(context.Background(), params)
	if err != nil {
		// Also covers the invite going unusable between the check above and the
		// redemption inside AddPeer (two holders of a single-use link arriving together).
		if reason := inviteRejectionReason(err); reason != "" {
			metrics.InviteTokensRejectedTotal.WithLabelValues(reason).Inc()
		}
		s.logger.Errorf("failed to auto-add peer %s (from invite: %v) %s: %v", params.Name, inviteValid, params.PeerID, err)
		return false
	}

	if inviteValid {
		s.onInviteRedeemed(remotePeer.String(), params.Name, invite.ID)
	}

	return true
}

func (s *AuthStatus) onInviteRedeemed(peerID, peerName, inviteID string) {
	metrics.InvitesRedeemedTotal.Inc()
	s.logger.Infof("peer %s %s was added automatically through invite %s", peerName, peerID, inviteID)
	// TODO: surface this in the UI, or at least as a tray notification
	_ = s.inviteEmitter.Emit(awlevent.InviteRedeemed{
		PeerID:   peerID,
		InviteID: inviteID,
	})
}

// SendAuthRequest tells the peer that we have added it and reads back where we
// stand with it. It is one attempt: the request to retry is registered by
// AddPeer and dropped once the peer answers either way.
func (s *AuthStatus) SendAuthRequest(ctx context.Context, peerID peer.ID, req protocol.AuthPeer) error {
	metrics.PeersAuthRequestsSentTotal.Inc()

	err := s.p2p.ConnectPeer(ctx, peerID)
	if err != nil {
		return err
	}

	stream, err := s.p2p.NewStream(ctx, peerID, protocol.AuthMethod)
	if err != nil {
		return err
	}
	defer func() {
		_ = stream.Close()
	}()
	_ = stream.SetDeadline(time.Now().Add(exchangeStreamTimeout))

	// Checked this late on purpose: a retry may have been on its way when the
	// peer was removed.
	if _, known := s.conf.GetPeer(peerID.String()); !known {
		s.dropOutgoingAuth(peerID)
		return ErrUnknownPeer
	}

	timeStarted := time.Now()
	err = protocol.SendAuth(stream, req)
	if err != nil {
		return fmt.Errorf("sending auth: %v", err)
	}

	authResponse, err := protocol.ReceiveAuthResponse(stream)
	if err != nil {
		return fmt.Errorf("receiving auth response from %s: %v", peerID, err)
	}
	s.p2p.RecordPeerLatency(peerID, time.Since(timeStarted))

	if authResponse.Declined {
		// Declined outranks Confirmed: the peer may hold us in both its
		// KnownPeers and its BlockedPeers.
		s.declineKnownPeer(peerID)
	} else if authResponse.Confirmed {
		s.confirmKnownPeer(peerID, "")
	}

	s.logger.Infof("Successfully send auth to %s", peerID)
	return nil
}

// AddPeerParams describes a peer about to be added to KnownPeers. It is a
// struct rather than a positional argument list because the callers set
// different subsets of it (an outgoing invite, an accepted request, an
// auto-accepted one), and because it keeps growing.
type AddPeerParams struct {
	PeerID peer.ID
	// Name is how the peer calls itself; empty when we invite it first and
	// learn the name later from the status exchange.
	Name string
	// Alias is the local name for the peer, chosen by us.
	Alias string
	// UniquifyAlias makes a clashing (or empty) Alias be resolved into a free
	// one instead of failing, under the same lock that inserts the peer. Set it
	// on paths with no user to report a clash to; a user-driven add leaves it
	// false so the error reaches the form that caused it.
	UniquifyAlias bool
	// Confirmed reports whether the peer has already confirmed us, i.e. we are
	// accepting its request rather than sending our own. A peer whose request is
	// pending is added as confirmed regardless, see AddPeer.
	Confirmed bool
	// IPAddr is the VPN address for the peer, set by the user. When empty, the
	// peer gets one on the first status exchange, see updatePeerIPv4Unlocked.
	IPAddr string
	// AllowUsingAsExitNode lets the peer use us as a SOCKS5 / VPN Gateway exit node.
	// Announced to it by the status exchange, see createPeerInfo.
	AllowUsingAsExitNode bool
	// RedeemInviteToken is a token of OUR invite, presented to us by the peer.
	// AddPeer spends one use of the matching invite and takes Alias,
	// AllowUsingAsExitNode and InviteID from it, overriding whatever was passed here.
	RedeemInviteToken string
	// PendingInviteToken is the invite token we present to the peer until it
	// confirms us. Set on the side that redeems a link.
	PendingInviteToken string
}

func (s *AuthStatus) AddPeer(ctx context.Context, params AddPeerParams) error {
	peerID := params.PeerID
	peerIDStr := peerID.String()
	alias := strings.TrimSpace(params.Alias)

	// Adding a peer whose request is waiting for us is accepting that request:
	// the peer has confirmed us by asking. Our own request is sent all the same
	// (see below), it is what confirms us on its side without a status exchange.
	s.authsLock.RLock()
	ingoingAuth, hasIngoingAuth := s.ingoingAuths[peerID]
	s.authsLock.RUnlock()
	confirmed := params.Confirmed || hasIngoingAuth
	name := params.Name
	if name == "" {
		name = ingoingAuth.Name
	}

	s.conf.Lock()
	if _, exist := s.conf.GetPeerUnlocked(peerIDStr); exist {
		s.conf.Unlock()
		return fmt.Errorf("peer has already been added")
	}
	inviteID := ""
	if params.RedeemInviteToken != "" {
		invite, err := s.conf.ReserveInviteUnlocked(params.RedeemInviteToken)
		if err != nil {
			s.conf.Unlock()
			return fmt.Errorf("redeeming invite: %w", err)
		}
		alias = strings.TrimSpace(invite.Alias)
		params.AllowUsingAsExitNode = invite.WeAllowUsingAsExitNode
		inviteID = invite.ID
	}
	if params.UniquifyAlias {
		alias = s.conf.GenUniqPeerAliasUnlocked(name, alias)
	} else if !s.conf.IsUniqPeerAliasUnlocked("", alias) {
		s.conf.Unlock()
		return fmt.Errorf("peer name is not unique")
	}
	if params.IPAddr != "" {
		if err := s.conf.CheckPeerIPUnlocked(params.IPAddr, peerIDStr); err != nil {
			s.conf.Unlock()
			return err
		}
	}

	newPeerConfig := config.KnownPeer{
		PeerID:                 peerIDStr,
		Name:                   name,
		Alias:                  alias,
		IPAddr:                 params.IPAddr,
		Confirmed:              confirmed,
		CreatedAt:              time.Now(),
		WeAllowUsingAsExitNode: params.AllowUsingAsExitNode,
		InviteID:               inviteID,
		PendingInviteToken:     params.PendingInviteToken,
	}
	newPeerConfig.DomainName = s.conf.GenUniqDomainNameUnlocked(peerIDStr, newPeerConfig.DisplayName())
	s.conf.RemoveBlockedPeerUnlocked(peerIDStr)
	s.conf.UpsertPeerUnlocked(newPeerConfig)
	s.conf.Unlock()

	// Unless we are answering the peer's request, we send our own and keep
	// retrying it until the peer answers.
	sendAuth := !params.Confirmed
	authPeer := protocol.AuthPeer{
		Name:     s.conf.NodeName(),
		Token:    params.PendingInviteToken,
		IPv4Addr: s.ownIPv4(),
	}

	// Drop any pending incoming auth request synchronously, so the caller
	// (e.g. AcceptFriend) observes it cleared on return rather than after the
	// asynchronous status exchange below happens to run.
	s.authsLock.Lock()
	delete(s.ingoingAuths, peerID)
	if sendAuth {
		// The only place besides restoreOutgoingAuths that registers a request to
		// retry. SendAuthRequest must not: a retry already on its way when the
		// peer is removed would put the request back.
		s.outgoingAuths[peerID] = authPeer
	}
	s.authsLock.Unlock()

	// No deadline here, as for the other callers: the connect, the new stream
	// and the exchange each have their own, see ConnectPeer and
	// exchangeStreamTimeout
	go func() {
		if sendAuth {
			_ = s.SendAuthRequest(ctx, peerID, authPeer)
		}

		knownPeer, _ := s.conf.GetPeer(peerIDStr)
		_ = s.ExchangeNewStatusInfo(ctx, peerID, knownPeer)
	}()

	return nil
}

func (s *AuthStatus) ExchangeStatusInfoWithAllKnownPeers(ctx context.Context) {
	s.conf.RLock()
	peers := make([]string, 0, len(s.conf.KnownPeers))
	for peerID := range s.conf.KnownPeers {
		peers = append(peers, peerID)
	}
	s.conf.RUnlock()

	for _, peerID := range peers {
		knownPeer, exists := s.conf.GetPeer(peerID)
		if !exists {
			continue
		}
		// A peer that is not connected gets our status info as soon as it is,
		// see onPeerConnected. P2p maintains background connections to all known peers.
		if !s.p2p.IsConnected(knownPeer.PeerId()) {
			continue
		}
		_ = s.ExchangeNewStatusInfo(ctx, knownPeer.PeerId(), knownPeer)
	}
}

func (s *AuthStatus) BackgroundRetryAuthRequests(ctx context.Context) {
	ticker := time.NewTicker(backgroundRetryAuthRequests)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.retryAuthRequests(ctx)
			ticker.Reset(backgroundRetryAuthRequests)
		}
	}
}

func (s *AuthStatus) retryAuthRequests(ctx context.Context) {
	s.authsLock.RLock()
	outgoingAuthsCopy := maps.Clone(s.outgoingAuths)
	s.authsLock.RUnlock()

	for peerID, auth := range outgoingAuthsCopy {
		// as with the status info, onPeerConnected sends it to a peer that is not connected now
		if !s.p2p.IsConnected(peerID) {
			continue
		}
		_ = s.SendAuthRequest(ctx, peerID, auth)
	}
}

func (s *AuthStatus) BackgroundExchangeStatusInfo(ctx context.Context) {
	ticker := time.NewTicker(backgroundExchangeStatusInfoInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.ExchangeStatusInfoWithAllKnownPeers(ctx)
			ticker.Reset(backgroundExchangeStatusInfoInterval)
		}
	}
}

// addIngoingAuthUnlocked puts a request from peerID in the queue for a manual
// accept, or refreshes the one already there. The queue is limited: when it is
// full, a new request takes the place of a stale one, whose sender has not
// repeated it for staleIngoingAuthAge, or is not kept. A request not kept is
// answered as a pending one all the same, and its sender repeats it later.
// Reports whether a new entry was added.
func (s *AuthStatus) addIngoingAuthUnlocked(peerID peer.ID, authPeer protocol.AuthPeer) bool {
	now := s.now()
	if _, exists := s.ingoingAuths[peerID]; exists {
		s.ingoingAuths[peerID] = ingoingAuth{AuthPeer: authPeer, lastRequest: now}
		return false
	}

	if len(s.ingoingAuths) >= maxIngoingAuths {
		var (
			stalest   peer.ID
			stalestAt time.Time
		)
		for id, auth := range s.ingoingAuths {
			if stalest == "" || auth.lastRequest.Before(stalestAt) {
				stalest, stalestAt = id, auth.lastRequest
			}
		}
		if now.Sub(stalestAt) < staleIngoingAuthAge {
			metrics.PeersReceivedRequestsDroppedTotal.WithLabelValues("auth", "queue_full").Inc()
			s.logger.Warnf("auth request from %s (%s) is not kept: %d requests are already waiting for an accept",
				authPeer.Name, peerID, len(s.ingoingAuths))
			return false
		}
		s.logger.Infof("dropping stale auth request from %s, last sent at %s, to make room for one from %s (%s)",
			stalest, stalestAt.Format(time.DateTime), authPeer.Name, peerID)
		delete(s.ingoingAuths, stalest)
	}

	s.ingoingAuths[peerID] = ingoingAuth{AuthPeer: authPeer, lastRequest: now}
	return true
}

func (s *AuthStatus) GetIngoingAuthRequests() map[string]protocol.AuthPeer {
	s.authsLock.RLock()
	defer s.authsLock.RUnlock()

	result := make(map[string]protocol.AuthPeer, len(s.ingoingAuths))
	for peerID, auth := range s.ingoingAuths {
		result[peerID.String()] = auth.AuthPeer
	}
	return result
}

func (s *AuthStatus) restoreOutgoingAuths() {
	ownIPv4 := s.ownIPv4()
	s.conf.RLock()
	defer s.conf.RUnlock()

	peerName := s.conf.P2pNode.Name
	outgoingAuths := make(map[peer.ID]protocol.AuthPeer)
	for _, knownPeer := range s.conf.KnownPeers {
		if !knownPeer.Confirmed && !knownPeer.Declined {
			outgoingAuths[knownPeer.PeerId()] = protocol.AuthPeer{
				Name:     peerName,
				Token:    knownPeer.PendingInviteToken,
				IPv4Addr: ownIPv4,
			}
		}
	}
	s.outgoingAuths = outgoingAuths
}

func (s *AuthStatus) onPeerConnected(_ network.Network, conn network.Conn) {
	peerID := conn.RemotePeer()
	s.authsLock.RLock()
	authPeer, hasOutgAuth := s.outgoingAuths[peerID]
	s.authsLock.RUnlock()

	knownPeer, known := s.conf.GetPeer(peerID.String())
	if !known && !hasOutgAuth {
		return
	}
	s.conf.UpdatePeerLastSeen(peerID.String())

	go func() {
		if hasOutgAuth {
			err := s.SendAuthRequest(context.Background(), peerID, authPeer)
			if err != nil {
				s.logger.Errorf("send auth to recently connected peer %s: %v", peerID, err)
			}
		}

		if known {
			metrics.PeersConnectionEventsTotal.WithLabelValues("connected").Inc()
			dir := strings.ToLower(conn.Stat().Direction.String())
			s.logger.Infof("peer '%s' connected, direction %s, address %s", knownPeer.DisplayName(), dir, conn.RemoteMultiaddr())

			err := s.ExchangeNewStatusInfo(context.Background(), peerID, knownPeer)
			// A peer that has not confirmed us or has declined us may well not answer
			if err != nil && knownPeer.Confirmed && !knownPeer.Declined {
				s.logger.Errorf("exchange status info with recently connected peer %s (%s): %v", knownPeer.DisplayName(), peerID, err)
			}
		}
	}()
}

func (s *AuthStatus) onPeerDisconnected(_ network.Network, conn network.Conn) {
	peerID := conn.RemotePeer()
	knownPeer, known := s.conf.GetPeer(peerID.String())
	if !known {
		return
	}
	metrics.PeersConnectionEventsTotal.WithLabelValues("disconnected").Inc()
	s.conf.UpdatePeerLastSeen(peerID.String())
	s.logger.Infof("peer '%s' disconnected, address %s", knownPeer.DisplayName(), conn.RemoteMultiaddr())
}

// GetAuthRequestCounts returns the number of pending ingoing and outgoing auth requests.
func (s *AuthStatus) GetAuthRequestCounts() (ingoing, outgoing int) {
	s.authsLock.RLock()
	defer s.authsLock.RUnlock()
	return len(s.ingoingAuths), len(s.outgoingAuths)
}
