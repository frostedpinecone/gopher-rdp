package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// packetCapture records complete writes without opening a connection.
type packetCapture struct {
	net.Conn
	packets [][]byte
}

// Write takes a snapshot before the client reuses its send buffer.
func (c *packetCapture) Write(data []byte) (int, error) {
	c.packets = append(c.packets, bytes.Clone(data))
	return len(data), nil
}

// Read ends the handshake after the captured request.
func (*packetCapture) Read([]byte) (int, error) { return 0, io.EOF }

// captureClient uses distinct user, I/O channel and share IDs.
func captureClient() (*Client, *packetCapture) {
	conn := &packetCapture{}
	c := &Client{
		opts: DefaultOptions(), logMcs: discardLogger,
		tpktConn:      tpkt.NewConn(conn, discardLogger),
		userChannelID: 1006, ioChannelID: 1003,
	}
	c.shareID.Store(0x12345678)
	return c, conn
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
	// The first list fits its block but exceeds the surrounding GCC length.
	// The second also exceeds the monitor block's own length.
	for _, count := range []int{1630, 3277} {
		c, conn := captureClient()
		c.opts.Monitors = make([]MonitorConfig, count)
		for i := range c.opts.Monitors {
			c.opts.Monitors[i] = MonitorConfig{X: 2 * i, Width: 2, Height: 2, Primary: i == 0}
		}
		if err := c.mcsConnect(); !errors.Is(err, ErrMCSConnectFailed) || len(conn.packets) != 0 {
			t.Errorf("%d monitors: %v, writes %d", count, err, len(conn.packets))
		}
	}
	c, conn := captureClient()
	c.userChannelID = 1000
	if err := c.mcsJoinChannel(1003); !errors.Is(err, ErrMCSChannelJoinFailed) || len(conn.packets) != 0 {
		t.Errorf("invalid join: %v, writes %d", err, len(conn.packets))
	}
}
