package rdp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/ber"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// monitorDimensions checks the layout at the widths sent on the wire.
// When defs is supplied, fill it from those same checked coordinates.
func monitorDimensions(monitors []MonitorConfig, defs *[MaxMonitors]mcs.MonitorDef) (uint16, uint16, error) {
	if err := checkMonitorCount(len(monitors)); err != nil {
		return 0, 0, err
	}
	var left, top, right, bottom int
	primaryCount := 0
	for i, m := range monitors {
		var flags uint32
		if m.Primary {
			primaryCount++
			if m.X != 0 || m.Y != 0 {
				return 0, 0, ErrMonitorPrimaryPosition
			}
			flags = mcs.MonitorPrimary
		}
		// Check before adding. The primary at (0,0) puts every edge
		// within one desktop span, even on 32-bit systems.
		x, w := m.X, m.Width&^1
		y, h := m.Y, m.Height
		if x < -maxMonitorSpan || x > maxMonitorSpan || y < -maxMonitorSpan || y > maxMonitorSpan ||
			w <= 0 || w > maxMonitorSpan || h <= 0 || h > maxMonitorSpan {
			return 0, 0, fmt.Errorf("%w: invalid rectangle for monitor %d", errMonitorLayout, i)
		}
		if defs != nil {
			defs[i] = mcs.MonitorDef{
				Left: int32(x), Top: int32(y), Flags: flags,
				Right: int32(x) + int32(w) - 1, Bottom: int32(y) + int32(h) - 1,
			}
		}
		left, top = min(left, x), min(top, y)
		right, bottom = max(right, x+w), max(bottom, y+h)
	}
	if primaryCount != 1 {
		return 0, 0, ErrMonitorPrimaryCount
	}
	return monitorSpan(int64(right-left), int64(bottom-top))
}

// encodeMonitorBlock rechecks the layout because a reconnect can have
// different monitors from the ones supplied to NewClient.
func encodeMonitorBlock(monitors []MonitorConfig) ([]byte, uint16, uint16, error) {
	var defs [MaxMonitors]mcs.MonitorDef
	width, height, err := monitorDimensions(monitors, &defs)
	if err != nil {
		return nil, 0, 0, err
	}
	// At most 16 records of 20 bytes fit well within a GCC block.
	block := (&mcs.ClientMonitorData{Monitors: defs[:len(monitors)]}).EncodeBlock()
	return block, width, height, nil
}

// mcsConnect sends the MCS Connect Initial with the client's GCC data,
// reads the server's response, and sets up the channels it assigns.
func (c *Client) mcsConnect() error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelInfo, "MCS Connect Initial")
	channels := c.staticChannels()
	c.channelNames = make([]string, len(channels))
	for i, ch := range channels {
		c.channelNames[i] = ch.Name
	}
	mcsData, width, height, err := c.connectInitial(channels)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}
	c.opts.Width, c.opts.Height = width, height
	if err := c.tpktConn.Write(x224.EncodeDataTPDU(mcsData)); err != nil {
		return fmt.Errorf("%w: failed to send MCS Connect Initial: %w", ErrMCSConnectFailed, err)
	}
	core, sec, network, err := c.readConnectResponse()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}
	c.checkRequestedProtocols(core)
	c.mapChannels(core, sec, network, channels)
	c.setupChannels()
	c.logMcs.LogAttrs(context.Background(), slog.LevelInfo, "MCS Connect Response", slog.Int("ioChannel", int(c.ioChannelID)), slog.Int("virtualChannels", len(c.channelIDs)))
	return nil
}

// checkRequestedProtocols compares the security protocols that the server
// says it was asked for with those of the Connection Request, which nothing
// protected. TLS protects the answer, so a difference means that something
// on the way changed the request (MS-RDPBCGR 3.2.5.3.4), or that the server
// fills the field wrongly. That is not known of the servers in use, so the
// client warns and goes on. A server without the field reports none.
// Standard RDP Security protects neither and is left out.
func (c *Client) checkRequestedProtocols(core *mcs.ServerCoreData) {
	var received uint32
	if core != nil {
		received = core.ClientRequestedProto
	}
	if c.selectedProtocol == x224.ProtocolRDP || received == c.requestedProtocols {
		return
	}
	c.logMcs.LogAttrs(context.Background(), slog.LevelWarn, "the server received another security request than the client sent",
		util.Hex8("sent", c.requestedProtocols), util.Hex8("received", received))
}

// connectInitial encodes the MCS Connect Initial with the client's core,
// cluster, security, network and monitor data, in the order the
// conference request requires, and returns the desktop size it asks for.
func (c *Client) connectInitial(channels []mcs.ChannelDef) ([]byte, uint16, uint16, error) {
	// Compute the virtual desktop before deriving the core DPI fields.
	c.closeMu.Lock()
	width, height := c.requestedWidth, c.requestedHeight
	monitors := c.opts.Monitors
	c.closeMu.Unlock()
	if width == 0 {
		width, height = c.opts.Width, c.opts.Height
	}
	var monitorBlock []byte
	if len(monitors) > 1 {
		if !c.extendedClientData {
			return nil, 0, 0, errMonitorUnsupported
		}
		var err error
		monitorBlock, width, height, err = encodeMonitorBlock(monitors)
		if err != nil {
			return nil, 0, 0, err
		}
	}
	// Per MS-RDPBCGR 2.2.1.3.3: when RDP_NEG_REQ was sent in the X.224 CR,
	// encryptionMethods SHOULD be set to 0 and extEncryptionMethods contains
	// the supported methods. If RDP_NEG_REQ was NOT sent (French locale only),
	// encryptionMethods contains the methods and extEncryptionMethods is 0.
	secData := &mcs.ClientSecurityData{
		EncryptionMethods:    0,
		ExtEncryptionMethods: 0x0000001B, // 40/56/128-bit + FIPS
	}
	clusterFlags := mcs.RedirectionSupported | (mcs.RedirectionVersion5 << 2)
	if c.opts.ConsoleSession {
		clusterFlags |= mcs.RedirectedSessionIDFieldValid
	}
	networkBlock := (&mcs.ClientNetworkData{Channels: channels}).EncodeBlock()
	if networkBlock == nil {
		return nil, 0, 0, fmt.Errorf("network block too large for %d channels", len(channels))
	}
	clientData := slices.Concat(c.coreData(width, height).EncodeBlock(), (&mcs.ClientClusterData{Flags: clusterFlags}).EncodeBlock(),
		secData.EncodeBlock(), networkBlock, monitorBlock)
	gccRequest := mcs.EncodeGCCConferenceCreateRequest(clientData)
	if gccRequest == nil {
		return nil, 0, 0, fmt.Errorf("GCC data too large (%d bytes)", len(clientData))
	}
	mcsData := connectInitialPDU(gccRequest).Encode()
	if mcsData == nil {
		return nil, 0, 0, errors.New("cannot encode connect initial")
	}
	return mcsData, width, height, nil
}

// coreData returns the client core data for a desktop of the given size.
// RDP 10.0 and monitor layout support are required for the server to
// open the RDPEDISP dynamic channel, enabling mid-session resize.
func (c *Client) coreData(width, height uint16) *mcs.ClientCoreData {
	coreData := mcs.DefaultClientCoreData(width, height, c.opts.Depth, c.selectedProtocol)
	coreData.Version = mcs.VersionRDP10
	coreData.EarlyCapabilityFlags |= mcs.EarlyCapSupportMonitorLayout
	if c.opts.GFX {
		coreData.EarlyCapabilityFlags |= mcs.EarlyCapSupportDynvcGfxProtocol
	}
	// DPI scale factors (RDP 10.0+)
	if c.opts.DesktopScaleFactor > 0 {
		coreData.DesktopScaleFactor = c.opts.DesktopScaleFactor
		coreData.DeviceScaleFactor = c.opts.DeviceScaleFactor
		if coreData.DeviceScaleFactor == 0 {
			coreData.DeviceScaleFactor = 100
		}
		// Compute physical dimensions: width_px * 25.4 / (96 * scaleFactor/100)
		dpi := float64(96) * float64(c.opts.DesktopScaleFactor) / 100.0
		coreData.DesktopPhysicalWidth = uint32(float64(width) * 25.4 / dpi)
		coreData.DesktopPhysicalHeight = uint32(float64(height) * 25.4 / dpi)
	}
	return coreData
}

// connectInitialPDU wraps GCC user data in an MCS Connect Initial with
// the domain parameters the client proposes.
func connectInitialPDU(gccRequest []byte) *mcs.ConnectInitial {
	return &mcs.ConnectInitial{
		CallingDomainSelector: []byte{1},
		CalledDomainSelector:  []byte{1},
		UpwardFlag:            true,
		TargetParameters: ber.DomainParameters{
			MaxChannelIDs:   34,
			MaxUserIDs:      2,
			MaxTokenIDs:     0,
			NumPriorities:   1,
			MinThroughput:   0,
			MaxHeight:       1,
			MaxMCSPDUSize:   65535,
			ProtocolVersion: 2,
		},
		MinimumParameters: ber.DomainParameters{
			MaxChannelIDs:   1,
			MaxUserIDs:      1,
			MaxTokenIDs:     1,
			NumPriorities:   1,
			MinThroughput:   0,
			MaxHeight:       1,
			MaxMCSPDUSize:   1056,
			ProtocolVersion: 2,
		},
		MaximumParameters: ber.DomainParameters{
			MaxChannelIDs:   65535,
			MaxUserIDs:      64535,
			MaxTokenIDs:     65535,
			NumPriorities:   1,
			MinThroughput:   0,
			MaxHeight:       1,
			MaxMCSPDUSize:   65535,
			ProtocolVersion: 2,
		},
		UserData: gccRequest,
	}
}

// decodeMCS recognizes a server disconnect in place of any expected
// reply, before a phase-specific decoder can turn it into a parse error.
func (c *Client) decodeMCS(data []byte) ([]byte, error) {
	payload, err := x224.DecodeDataTPDU(data)
	if err != nil {
		return nil, fmt.Errorf("decoding X.224 DT: %w", err)
	}
	if mcs.PDUType(payload) == mcs.DomainMCSPDUDisconnectProviderUltimatum {
		reason, _ := mcs.DecodeDisconnectProviderUltimatum(c.logMcs, payload)
		return nil, &MCSDisconnectError{Reason: reason}
	}
	return payload, nil
}

// readConnectResponse reads the MCS Connect Response and returns the
// server's core, security and network data.
func (c *Client) readConnectResponse() (*mcs.ServerCoreData, *mcs.ServerSecurityData, *mcs.ServerNetworkData, error) {
	resp, err := c.tpktConn.Read()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read MCS Connect Response: %w", err)
	}
	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return nil, nil, nil, err
	}
	cr, err := mcs.DecodeConnectResponse(c.logMcs, mcsPayload)
	if err != nil {
		return nil, nil, nil, err
	}
	if cr.Result != 0 {
		return nil, nil, nil, fmt.Errorf("server returned result %d", cr.Result)
	}
	gccUserData, err := mcs.DecodeGCCConferenceCreateResponse(cr.UserData)
	if err != nil {
		return nil, nil, nil, err
	}
	return mcs.DecodeServerData(c.logMcs, gccUserData)
}

// mcsErectDomain sends the MCS Erect Domain Request
func (c *Client) mcsErectDomain() error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Erect Domain Request")
	data := mcs.EncodeErectDomainRequest()
	return c.tpktConn.Write(x224.EncodeDataTPDU(data))
}

// mcsAttachUser sends the MCS Attach User Request and reads the Confirm
func (c *Client) mcsAttachUser() error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Attach User Request")

	data := mcs.EncodeAttachUserRequest()
	if err := c.tpktConn.Write(x224.EncodeDataTPDU(data)); err != nil {
		return fmt.Errorf("%w: failed to send Attach User Request: %w", ErrMCSConnectFailed, err)
	}

	resp, err := c.tpktConn.Read()
	if err != nil {
		return fmt.Errorf("%w: failed to read Attach User Confirm: %w", ErrMCSConnectFailed, err)
	}

	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}

	userID, err := mcs.DecodeAttachUserConfirm(c.logMcs, mcsPayload)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSConnectFailed, err)
	}

	c.userChannelID = userID
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Attach User Confirm", slog.Int("userChannel", int(c.userChannelID)))

	return nil
}

// mcsJoinChannels joins the user channel, I/O channel, and all virtual channels
func (c *Client) mcsJoinChannels() error {
	// Build the list of channels to join
	channels := slices.Concat([]uint16{c.userChannelID, c.ioChannelID}, c.channelIDs)

	for _, chID := range channels {
		if err := c.mcsJoinChannel(chID); err != nil {
			return err
		}
	}
	return nil
}

// mcsJoinChannel joins a single MCS channel
func (c *Client) mcsJoinChannel(channelID uint16) error {
	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Channel Join Request", slog.Int("channel", int(channelID)))

	data := mcs.EncodeChannelJoinRequest(c.userChannelID, channelID)
	if data == nil {
		return fmt.Errorf("%w: invalid user ID %d", ErrMCSChannelJoinFailed, c.userChannelID)
	}
	if err := c.tpktConn.Write(x224.EncodeDataTPDU(data)); err != nil {
		return fmt.Errorf("%w: failed to send Channel Join Request for %d: %w",
			ErrMCSChannelJoinFailed, channelID, err)
	}

	resp, err := c.tpktConn.Read()
	if err != nil {
		return fmt.Errorf("%w: failed to read Channel Join Confirm for %d: %w",
			ErrMCSChannelJoinFailed, channelID, err)
	}

	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSChannelJoinFailed, err)
	}

	confirmedID, err := mcs.DecodeChannelJoinConfirm(c.logMcs, mcsPayload)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMCSChannelJoinFailed, err)
	}

	c.logMcs.LogAttrs(context.Background(), slog.LevelDebug, "MCS Channel Join Confirm", slog.Int("channel", int(confirmedID)))
	return nil
}

// readDataPDU reads a TPKT packet, strips the X.224 Data TPDU header,
// and decodes the MCS Send Data Indication, returning the channel ID and
// user data.
func (c *Client) readDataPDU() (channelID uint16, userData []byte, err error) {
	resp, err := c.tpktConn.Read()
	if err != nil {
		return 0, nil, fmt.Errorf("reading TPKT: %w", err)
	}

	mcsPayload, err := c.decodeMCS(resp)
	if err != nil {
		return 0, nil, err
	}

	return mcs.DecodeSendDataIndication(c.logMcs, mcsPayload)
}

// writeMCSData frames a single payload for a setup or channel write.
// During the session the caller holds writeMu across all fragments.
func (c *Client) writeMCSData(channelID uint16, payload []byte) error {
	data := mcs.EncodeSendDataRequest(c.userChannelID, channelID, payload)
	if data == nil {
		return fmt.Errorf("cannot encode MCS request for user %d with %d bytes", c.userChannelID, len(payload))
	}
	return c.tpktConn.Write(x224.EncodeDataTPDU(data))
}
