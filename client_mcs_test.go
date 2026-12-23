package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// packetCapture records complete writes without opening a connection.
type packetCapture struct {
	net.Conn
	input   bytes.Reader
	packets [][]byte
}

// Write takes a snapshot before the client reuses its send buffer.
func (c *packetCapture) Write(data []byte) (int, error) {
	c.packets = append(c.packets, bytes.Clone(data))
	return len(data), nil
}

// Read supplies scripted server packets and returns EOF when exhausted.
func (c *packetCapture) Read(buf []byte) (int, error) { return c.input.Read(buf) }

// captureClient starts after X.224 with extended client data enabled
// and distinct user, I/O channel and share IDs.
func captureClient() (*Client, *packetCapture) {
	conn := &packetCapture{}
	c := &Client{
		opts: DefaultOptions(), logMcs: discardLogger,
		extendedClientData: true,
		tpktConn:           tpkt.NewConn(conn, discardLogger),
		userChannelID:      1006, ioChannelID: 1003,
	}
	c.shareID.Store(0x12345678)
	return c, conn
}

// TestCapabilitiesExchange checks the offer and reply across reactivation.
func TestCapabilitiesExchange(t *testing.T) {
	c, conn := captureClient()
	c.logPdu = discardLogger
	c.serverCaps = 1 << 26 // Multifrag Update from the previous activation.
	c.serverBpp = 32
	offer := []byte{
		3, 0, 0, 74, 2, 0xf0, 0x80,
		0x68, 0, 1, 3, 0xeb, 0x70, 60,
		60, 0, 0x11, 0, 0xea, 3, 1, 2, 3, 4,
		4, 0, 38, 0, 'R', 'D', 'P', 0, 2, 0, 0, 0,
		2, 0, 28, 0, 16, 0, 1, 0, 1, 0, 1, 0, // Bitmap, 16 bpp.
		0, 4, 0, 3, 0, 0, 1, 0, 1, 0, 0, 0, 1, 0, 0, 0,
		0x1b, 0, 6, 0, 1, 0, // Large Pointer.
		5, 6, 7, 8, // Session ID.
	}
	conn.input.Reset(offer)
	if err := c.handleCapabilitiesExchange(); err != nil {
		t.Fatal(err)
	}
	if c.serverCaps != 1<<2|1<<27 || c.serverBpp != 16 {
		t.Errorf("negotiated mask %#x and depth %d", c.serverCaps, c.serverBpp)
	}
	wantHeader := []byte{
		0xb2, 1, 0x13, 0, 0xee, 3, 1, 2, 3, 4, 0xea, 3,
		6, 0, 0x9c, 1, 'M', 'S', 'T', 'S', 'C', 0, 16, 0, 0, 0,
	}
	if len(conn.packets) != 1 || len(conn.packets[0]) != 449 {
		t.Fatalf("unexpected Confirm Active response %x", conn.packets)
	}
	reply := conn.packets[0][15:] // Skip TPKT, X.224 and MCS headers.
	if !bytes.HasPrefix(reply, wantHeader) || !bytes.HasSuffix(reply, []byte{0x1b, 0, 6, 0, 1, 0}) {
		t.Errorf("unexpected Confirm Active header %x or last set %x", reply[:26], reply[len(reply)-6:])
	}

	offer[20] = 9  // Different share ID.
	offer[26] = 43 // Only 42 bytes remain for the declared capability block.
	conn.input.Reset(offer)
	err := c.handleCapabilitiesExchange()
	if !errors.Is(err, ErrCapabilitiesFailed) || len(conn.packets) != 1 || c.shareID.Load() != 0x04030201 {
		t.Errorf("invalid offer: %v, %d writes, share %#x", err, len(conn.packets), c.shareID.Load())
	}
}

// TestAnnouncedSurfaceCodecs sends a pixel in each codec that Confirm
// Active lists, as a surface command, and expects it on the screen. The
// client lists none with the graphics pipeline turned off.
func TestAnnouncedSurfaceCodecs(t *testing.T) {
	samples := map[byte][]byte{
		// Planes of one byte each for Y, Co and Cg, none for alpha, then
		// color loss level 1 and no subsampling.
		1: {1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 100, 10, 5},
	}
	ignored := []byte{0xA6, 0x51, 0x43, 0x9C, 0x35, 0x35, 0xAE, 0x42, 0x91, 0x0C, 0xCD, 0xFC, 0xE5, 0x76, 0x0B, 0x58}
	c, conn := connectedClient(t)
	c.logFp = discardLogger
	c.serverCaps = 1<<caps.TypeSurfaceCommands | 1<<caps.TypeBitmapCodecs
	c.opts.GFX = false
	if list := announcedCodecs(t, c, conn); list != nil {
		t.Errorf("without the graphics pipeline: codec list %x", list)
	}
	c.opts.GFX = true
	list := announcedCodecs(t, c, conn)
	if len(list) == 0 || list[0] == 0 {
		t.Fatalf("codec list %x", list)
	}
	count, list := list[0], list[1:]
	drawn := 0
	for range count {
		if len(list) < 19 || len(list) < 19+int(list[17]) {
			t.Fatalf("incomplete codec entry %x", list)
		}
		guid, id := list[:16], list[16]
		list = list[19+int(list[17]):]
		if bytes.Equal(guid, ignored) {
			continue
		}
		sample, ok := samples[id]
		if !ok {
			t.Errorf("the client lists codec %d (%x), which has no sample here", id, guid)
			continue
		}
		c.framebuf = NewFramebuffer(1, 1)
		header := []byte{1, 0, 0, 0, 0, 0, 1, 0, 1, 0, 32, 0, 0, id, 1, 0, 1, 0, byte(len(sample)), 0, 0, 0}
		c.handleSurfaceCommands(slices.Concat(header, sample))
		if pix, _, _ := c.FramebufferTopDown(); !bytes.Equal(pix, []byte{105, 105, 85, 255}) {
			t.Errorf("codec %d drew %v", id, pix)
		}
		drawn++
	}
	if len(list) != 0 || drawn == 0 {
		t.Errorf("%d codecs drawn, %d bytes after the last entry", drawn, len(list))
	}
}

// announcedCodecs returns the payload of the Bitmap Codecs set in a new
// Confirm Active, or nil without that set.
func announcedCodecs(t *testing.T, c *Client, conn *packetCapture) []byte {
	t.Helper()
	if err := c.sendConfirmActive(); err != nil {
		t.Fatal(err)
	}
	reply := conn.packets[len(conn.packets)-1][15:] // skip the TPKT, X.224 and MCS headers
	count := binary.LittleEndian.Uint16(reply[22:])
	sets, err := caps.DecodeCapabilitySets(discardLogger, reply[26:], count)
	if err != nil || len(sets) != int(count) {
		t.Fatalf("%d of %d sets, %v", len(sets), count, err)
	}
	for _, set := range sets {
		if set.Type == caps.TypeBitmapCodecs {
			return set.Payload
		}
	}
	return nil
}

// TestSharePacket checks framing, buffer reuse and failed sends.
func TestSharePacket(t *testing.T) {
	c, conn := captureClient()
	if err := c.sendDataPDU(28, []byte{0xab, 0xcd}); err != nil {
		t.Fatal(err)
	}
	want := []byte{
		3, 0, 0, 34, 2, 0xf0, 0x80,
		0x64, 0, 5, 3, 0xeb, 0x70, 20,
		20, 0, 0x17, 0, 0xee, 3, 0x78, 0x56, 0x34, 0x12,
		0, 1, 2, 0, 28, 0, 0, 0, 0xab, 0xcd,
	}
	if len(conn.packets) != 1 || !bytes.Equal(conn.packets[0], want) {
		t.Fatalf("first packet %x, want %x", conn.packets, want)
	}
	before := cap(c.sendBuf)
	if err := c.sendDataPDU(28, make([]byte, 32768-18)); err == nil || cap(c.sendBuf) != before || len(conn.packets) != 1 {
		t.Fatalf("oversized share: %v, capacity %d, writes %d", err, cap(c.sendBuf), len(conn.packets))
	}
	if err := c.writeMCSData(1003, make([]byte, 32768)); err == nil || len(conn.packets) != 1 {
		t.Fatalf("oversized setup: %v, writes %d", err, len(conn.packets))
	}
	if err := c.sendDataPDU(20, bytes.Repeat([]byte{0x5c}, 32767-18)); err != nil {
		t.Fatal(err)
	}
	last := conn.packets[len(conn.packets)-1]
	if len(last) != 32782 || !bytes.Equal(last[2:4], []byte{0x80, 14}) || !bytes.Equal(last[13:17], []byte{0xff, 0xff, 0xff, 0x7f}) || last[32781] != 0x5c {
		t.Fatalf("large packet size %d, header %x", len(last), last[:min(17, len(last))])
	}
	if err := c.sendDataPDU(28, []byte{0xab, 0xcd}); err != nil {
		t.Fatal(err)
	}
	if len(conn.packets) != 3 || !bytes.Equal(conn.packets[2], want) {
		t.Error("short packet changed after buffer reuse")
	}
}

// TestEncryptedSharePacket checks that the security header counts toward
// the size limit and a rejected write leaves the next encryption intact.
func TestEncryptedSharePacket(t *testing.T) {
	c, conn := captureClient()
	newCrypto := func() *sec.RDPCrypto {
		t.Helper()
		state, err := sec.NewRDPCrypto(bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32), sec.Method128Bit, discardLogger)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	c.crypto = newCrypto()
	if err := c.sendDataPDU(20, make([]byte, 32768-18-12)); err == nil || len(conn.packets) != 0 || cap(c.sendBuf) != 0 {
		t.Fatalf("oversized encrypted packet: %v, writes %d, capacity %d", err, len(conn.packets), cap(c.sendBuf))
	}
	plain := []byte{19, 0, 0x17, 0, 0xee, 3, 0x78, 0x56, 0x34, 0x12, 0, 1, 1, 0, 20, 0, 0, 0, 0xfa}
	header := []byte{3, 0, 0, 45, 2, 0xf0, 0x80, 0x64, 0, 5, 3, 0xeb, 0x70, 31}
	want := slices.Concat(header, newCrypto().Encrypt(plain, 8))
	if err := c.sendDataPDU(20, []byte{0xfa}); err != nil {
		t.Fatal(err)
	}
	if len(conn.packets) != 1 || !bytes.Equal(conn.packets[0], want) {
		t.Errorf("encrypted packet %x, want %x", conn.packets, want)
	}
}

// TestClientInfoPassword checks that RequireNLA keeps the password, and
// with it automatic logon, out of the Client Info PDU that follows
// CredSSP, while a TLS-only session still sends it.
func TestClientInfoPassword(t *testing.T) {
	encode := func(protocol uint32, requireNLA bool, password string) []byte {
		t.Helper()
		c, conn := captureClient()
		c.log = discardLogger
		c.selectedProtocol = protocol
		c.opts.RequireNLA = requireNLA
		c.opts.Username, c.opts.Password = "review", password
		if err := c.sendClientInfo(); err != nil || len(conn.packets) != 1 {
			t.Fatalf("Client Info: %v, %d writes", err, len(conn.packets))
		}
		return conn.packets[0]
	}
	utf16LE := func(s string) []byte {
		var out []byte
		for _, u := range utf16.Encode([]rune(s)) {
			out = binary.LittleEndian.AppendUint16(out, u)
		}
		return out
	}
	user, secret := utf16LE("review"), utf16LE("fixture")

	tlsOnly := encode(x224.ProtocolSSL, false, "fixture")
	if !bytes.Contains(tlsOnly, secret) || bytes.Equal(tlsOnly, encode(x224.ProtocolSSL, false, "")) {
		t.Fatal("TLS-only control did not send the password")
	}
	required := encode(x224.ProtocolHybrid, true, "fixture")
	if !bytes.Contains(required, user) {
		t.Fatal("RequireNLA Client Info lost the user name")
	}
	if bytes.Contains(required, secret) || !bytes.Equal(required, encode(x224.ProtocolHybrid, true, "")) {
		t.Errorf("RequireNLA Client Info carries the password: %d bytes", len(required))
	}
}

// TestStaticChannelPackets checks framing at a channel chunk boundary.
func TestStaticChannelPackets(t *testing.T) {
	c, conn := captureClient()
	c.channelMap = map[uint16]string{1004: "cliprdr", 1005: "drdynvc"}
	c.channelOpts = map[uint16]uint32{1004: 0x00200000}
	data := bytes.Repeat([]byte{0xad}, 1601)
	data[1600] = 0xfe
	if err := c.sendChannelData("cliprdr", data); err != nil {
		t.Fatal(err)
	}
	if len(conn.packets) != 2 {
		t.Fatalf("got %d packets", len(conn.packets))
	}
	first := []byte{3, 0, 6, 0x57, 2, 0xf0, 0x80, 0x64, 0, 5, 3, 0xec, 0x70, 0x86, 0x48, 0x41, 6, 0, 0, 17, 0, 0, 0}
	last := []byte{3, 0, 0, 23, 2, 0xf0, 0x80, 0x64, 0, 5, 3, 0xec, 0x70, 9, 0x41, 6, 0, 0, 18, 0, 0, 0, 0xfe}
	if !bytes.Equal(conn.packets[0], slices.Concat(first, data[:1600])) || !bytes.Equal(conn.packets[1], last) {
		t.Errorf("unexpected channel fragments, lengths %d and %d", len(conn.packets[0]), len(conn.packets[1]))
	}
}

// TestConnectMonitors checks the signed origin, scaled dimensions and
// rejection of unrepresentable layouts before any connection write.
func TestConnectMonitors(t *testing.T) {
	c, conn := captureClient()
	c.opts.DesktopScaleFactor = 150
	primary := MonitorConfig{Width: 1024, Height: 768, Primary: true}
	c.opts.Monitors = []MonitorConfig{primary, {X: -800, Y: -100, Width: 800, Height: 600}}
	if err := c.mcsConnect(); !errors.Is(err, io.EOF) || len(conn.packets) != 1 {
		t.Fatalf("request: %v, writes %d", err, len(conn.packets))
	}
	_, blocks, ok := bytes.Cut(conn.packets[0], []byte("Duca"))
	if !ok || len(blocks) < 240 {
		t.Fatalf("missing core data in %d bytes", len(blocks))
	}
	core := blocks[6:] // PER length and GCC block header.
	if binary.LittleEndian.Uint16(core[4:]) != 1824 || binary.LittleEndian.Uint16(core[6:]) != 868 ||
		binary.LittleEndian.Uint32(core[212:]) != 321 || binary.LittleEndian.Uint32(core[216:]) != 153 {
		t.Errorf("desktop dimensions %x, physical size %x", core[4:8], core[212:220])
	}
	want := []byte{0xe0, 0xfc, 0xff, 0xff, 0x9c, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xf3, 1, 0, 0, 0, 0, 0, 0}
	if !bytes.HasSuffix(blocks, want) {
		t.Errorf("second monitor = %x", blocks[len(blocks)-20:])
	}
	for _, m := range []MonitorConfig{
		{X: math.MaxInt, Width: 200, Height: 300},
		{Y: math.MinInt, Width: 200, Height: 300},
		{X: -65000, Width: 800, Height: 600},
		{Y: 65000, Width: 800, Height: 600},
		{Width: 0, Height: 600},
	} {
		c, conn := captureClient()
		c.opts.Monitors = []MonitorConfig{primary, m}
		if err := c.mcsConnect(); !errors.Is(err, ErrMCSConnectFailed) || len(conn.packets) != 0 {
			t.Errorf("invalid rectangle %+v: %v, writes %d", m, err, len(conn.packets))
		}
	}
}

// TestRejectedSetup checks that the client stops before framing a nil PDU.
func TestRejectedSetup(t *testing.T) {
	c, conn := captureClient()
	// Use channel records to reach each wire length check. The monitor
	// limit now rejects oversized layouts before encoding any blocks.
	for _, tc := range []struct {
		count int
		want  string
	}{
		{2730, "GCC data too large"},
		{5461, "network block too large"},
	} {
		data, _, _, err := c.connectInitial(make([]mcs.ChannelDef, tc.count))
		if err == nil || !strings.Contains(err.Error(), tc.want) || data != nil {
			t.Errorf("%d channels: %d bytes, error %v, want %q", tc.count, len(data), err, tc.want)
		}
	}
	c.userChannelID = 1000
	if err := c.mcsJoinChannel(1003); !errors.Is(err, ErrMCSChannelJoinFailed) || len(conn.packets) != 0 {
		t.Errorf("invalid join: %v, writes %d", err, len(conn.packets))
	}
}
