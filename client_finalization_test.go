package rdp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// serverPacket is a scripted server packet and the name the event log
// gives it.
type serverPacket struct {
	name string
	data []byte
}

// finalizationConn feeds the client one scripted server packet at a
// time and logs, in order, each PDU the client sends ("> name") and each
// server packet it starts reading ("< name").
type finalizationConn struct {
	net.Conn
	packets   []serverPacket
	current   []byte
	events    []string
	failWrite string // return a short write for this event
}

// Read returns the rest of the current server packet, starting the next
// one only when the client asks for more data.
func (f *finalizationConn) Read(b []byte) (int, error) {
	if len(f.current) == 0 {
		if len(f.packets) == 0 {
			return 0, io.EOF
		}
		f.events = append(f.events, "< "+f.packets[0].name)
		f.current, f.packets = f.packets[0].data, f.packets[1:]
	}
	n := copy(b, f.current)
	f.current = f.current[n:]
	return n, nil
}

// Write logs the Share Data PDU the client sends.
func (f *finalizationConn) Write(b []byte) (int, error) {
	event := "> " + clientPDUName(b)
	f.events = append(f.events, event)
	if event == f.failWrite {
		return len(b) - 1, io.ErrShortWrite
	}
	return len(b), nil
}

// clientPDUName names a client Share Data PDU by its type, with the
// action of a Control PDU and the first event of an Input PDU: its type
// and the toggle flags a Synchronize event carries in its last field.
func clientPDUName(packet []byte) string {
	request, err := x224.DecodeDataTPDU(packet[4:])
	if err != nil {
		return err.Error()
	}
	request[0] = mcs.DomainMCSPDUSendDataIndication
	_, data, err := mcs.DecodeSendDataIndication(discardLogger, request)
	if err != nil {
		return err.Error()
	}
	_, rest, err := pdu.DecodeShareControlHeader(discardLogger, data)
	if err != nil {
		return err.Error()
	}
	hdr, payload, err := pdu.DecodeShareDataHeader(discardLogger, rest)
	if err != nil {
		return err.Error()
	}
	switch hdr.PDUType2 {
	case pdu.PDUType2Synchronize:
		return fmt.Sprintf("synchronize %d", binary.LittleEndian.Uint16(payload[2:]))
	case pdu.PDUType2Control:
		return fmt.Sprintf("control %d", binary.LittleEndian.Uint16(payload))
	case pdu.PDUType2Input:
		event := payload[pdu.InputPDUHeaderSize:]
		return fmt.Sprintf("input %d flags %d", binary.LittleEndian.Uint16(event[4:]), binary.LittleEndian.Uint32(event[8:]))
	case pdu.PDUType2FontList:
		return "font list"
	default:
		return fmt.Sprintf("type %d", hdr.PDUType2)
	}
}

// serverShareData is a server Share Data PDU on the I/O channel.
func serverShareData(name string, pduType2, compression byte, payload []byte) serverPacket {
	return serverPacket{name, rdptest.ShareData(pduType2, compression, payload)}
}

// Server finalization PDUs for the tests.
var (
	syncPDU      = serverShareData("sync", pdu.PDUType2Synchronize, 0, []byte{1, 0, 0xea, 3})
	cooperatePDU = serverShareData("cooperate", pdu.PDUType2Control, 0, pdu.EncodeControl(pdu.ControlCooperate))
	grantedPDU   = serverShareData("granted", pdu.PDUType2Control, 0, pdu.EncodeControl(pdu.ControlGrantedControl))
	fontMapPDU   = serverShareData("font map", pdu.PDUType2FontMap, 0, []byte{0, 0, 0, 0, 3, 0, 4, 0})
	updatePDU    = serverShareData("update", pdu.PDUType2Update, 0, []byte{3, 0})
	channelPDU   = serverPacket{"channel", rdptest.SendData(1004, channelChunk(2, chunkFirst|chunkLast, "hi"))}
)

// errorInfoPDU is a Set Error Info PDU with the given code.
func errorInfoPDU(code uint32, compression byte) serverPacket {
	return serverShareData(fmt.Sprintf("error %d", code), pdu.PDUType2SetErrorInfo, compression,
		binary.LittleEndian.AppendUint32(nil, code))
}

// times repeats a packet or event n times.
func times[T any](n int, v T) []T {
	return slices.Repeat([]T{v}, n)
}

// TestFinalization runs connection finalization against scripted server
// PDUs and checks the order in which the client sends its PDUs and reads
// the server's, and how each sequence ends.
func TestFinalization(t *testing.T) {
	clientStart := []string{"> synchronize 1006", "> control 4", "> control 1"}
	fontList := []string{"> input 0 flags 0", "> font list"}
	for _, tc := range []struct {
		name    string
		packets []serverPacket
		events  []string
		err     string // in the error; empty for success
	}{
		{"standard", []serverPacket{syncPDU, cooperatePDU, grantedPDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, []string{"< granted", "< font map"}), ""},
		{"channel data and a zero error code", []serverPacket{channelPDU, syncPDU, errorInfoPDU(0, 0), cooperatePDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< channel", "< sync", "< error 0", "< cooperate"}, fontList, []string{"< font map"}), ""},
		{"many channel PDUs before control and font map",
			slices.Concat(times(15, channelPDU), []serverPacket{syncPDU, cooperatePDU}, times(15, channelPDU), times(9, updatePDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, times(15, "< channel"), []string{"< sync", "< cooperate"}, fontList, times(15, "< channel"), times(9, "< update"), []string{"< font map"}), ""},
		{"channel flood at limit succeeds",
			slices.Concat([]serverPacket{syncPDU, cooperatePDU}, times(1024, channelPDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, times(1024, "< channel"), []string{"< font map"}), ""},
		{"channel flood past limit fails",
			slices.Concat([]serverPacket{syncPDU, cooperatePDU}, times(1025, channelPDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, times(1025, "< channel")), "did not receive"},
		{"control before sync", []serverPacket{cooperatePDU, grantedPDU, syncPDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< cooperate", "< granted", "< sync"}, fontList, []string{"< font map"}), ""},
		{"ten PDUs before font list", slices.Concat([]serverPacket{syncPDU}, times(8, updatePDU), []serverPacket{grantedPDU, fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync"}, times(8, "< update"), []string{"< granted"}, fontList, []string{"< font map"}), ""},
		{"eleven PDUs before font list", slices.Concat([]serverPacket{syncPDU}, times(9, updatePDU), []serverPacket{grantedPDU, fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync"}, times(9, "< update")), "did not receive"},
		{"no control", slices.Concat([]serverPacket{syncPDU}, times(9, updatePDU)),
			slices.Concat(clientStart, []string{"< sync"}, times(9, "< update")), "did not receive"},
		{"no sync", slices.Concat([]serverPacket{cooperatePDU}, times(9, updatePDU)),
			slices.Concat(clientStart, []string{"< cooperate"}, times(9, "< update")), "did not receive"},
		{"font map tenth", slices.Concat([]serverPacket{syncPDU, cooperatePDU}, times(9, updatePDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, times(9, "< update"), []string{"< font map"}), ""},
		{"font map eleventh", slices.Concat([]serverPacket{syncPDU, cooperatePDU}, times(10, updatePDU), []serverPacket{fontMapPDU}),
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, times(10, "< update")), "did not receive"},
		{"error before control", []serverPacket{syncPDU, errorInfoPDU(2, 0), cooperatePDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< error 2"}), "0x00000002"},
		{"error before font map", []serverPacket{syncPDU, cooperatePDU, errorInfoPDU(3, 0), fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, []string{"< error 3"}), "0x00000003"},
		{"short error info", []serverPacket{syncPDU, serverShareData("short error", pdu.PDUType2SetErrorInfo, 0, []byte{2, 0, 0}), cooperatePDU, fontMapPDU},
			slices.Concat(clientStart, []string{"< sync", "< short error", "< cooperate"}, fontList, []string{"< font map"}), ""},
		// Unsupported bulk compression hides an error code but not the
		// PDU type in the header.
		{"compressed error and font map", []serverPacket{syncPDU, cooperatePDU, errorInfoPDU(2, mppc.FlagCompressed|mppc.TypeRDP6),
			serverShareData("font map", pdu.PDUType2FontMap, mppc.FlagCompressed|mppc.TypeRDP6, []byte{0, 0, 0, 0, 3, 0, 4, 0})},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList, []string{"< error 2", "< font map"}), ""},
		{"closed during sync", []serverPacket{syncPDU},
			slices.Concat(clientStart, []string{"< sync"}), "EOF"},
		{"closed before font map", []serverPacket{syncPDU, cooperatePDU},
			slices.Concat(clientStart, []string{"< sync", "< cooperate"}, fontList), "EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &finalizationConn{packets: tc.packets}
			c := &Client{opts: DefaultOptions(), log: discardLogger, logMcs: discardLogger, logPdu: discardLogger,
				tpktConn: tpkt.NewConn(conn, discardLogger), userChannelID: 1006, ioChannelID: 1003,
				channelMap: map[uint16]string{1004: "test"}}
			c.shareID.Store(0x12345678)
			var delivered []string
			c.registerChannelHandler("test", func(_ uint16, data []byte) { delivered = append(delivered, string(data)) })

			err := c.handleFinalization()
			if !slices.Equal(conn.events, tc.events) {
				t.Fatalf("events\n%q\nwant\n%q", conn.events, tc.events)
			}
			if tc.err == "" && err != nil || tc.err != "" && (!errors.Is(err, ErrFinalizationFailed) || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, want one containing %q", err, tc.err)
			}
			wantChannels := 0
			for _, ev := range tc.events {
				if ev == "< channel" {
					wantChannels++
				}
			}
			if !slices.Equal(delivered, times(wantChannels, "hi")) {
				t.Fatalf("channel messages: got %d, want %d", len(delivered), wantChannels)
			}
		})
	}
}

// TestFinalizationShortWrite leaves a complete server exchange available
// so that reading or writing past the failed packet is visible.
func TestFinalizationShortWrite(t *testing.T) {
	events := []string{
		"> synchronize 1006", "> control 4", "> control 1",
		"< sync", "< cooperate", "> input 0 flags 0", "> font list",
	}
	for i, event := range events {
		if !strings.HasPrefix(event, "> ") {
			continue
		}
		t.Run(event[2:], func(t *testing.T) {
			conn := &finalizationConn{
				packets:   []serverPacket{syncPDU, cooperatePDU, fontMapPDU},
				failWrite: event,
			}
			c, _ := connectedClient(t)
			c.tpktConn = tpkt.NewConn(conn, discardLogger)
			err := c.handleFinalization()
			if !slices.Equal(conn.events, events[:i+1]) {
				t.Errorf("events %q, want %q", conn.events, events[:i+1])
			}
			if !errors.Is(err, ErrFinalizationFailed) || !errors.Is(err, io.ErrShortWrite) {
				t.Errorf("error %v, want finalization failure wrapping a short write", err)
			}
		})
	}
}

// activationDrawing is the drawing a server may send before its Font
// Map: two 16-bit pixels from a bitmap update and a 2×1 rectangle from
// an OpaqueRect order, each on the slow path and the fast path.
func activationDrawing() []serverPacket {
	bitmap := rdptest.BitmapPayload(0, 0, []byte{0, 0xf8, 0xe0, 7})
	rect := []byte{0x09, orders.OrderOpaqueRect, 0x7f, 0, 0, 0, 0, 2, 0, 1, 0, 0x00, 0xf8, 0x00}
	slowOrders := slices.Concat(binary.LittleEndian.AppendUint16(nil, pdu.UpdateOrders), []byte{0, 0, 1, 0, 0, 0}, rect)
	fastOrders := slices.Concat([]byte{fastpath.UpdateOrders}, binary.LittleEndian.AppendUint16(nil, uint16(2+len(rect))), []byte{1, 0}, rect)
	fastPacket := func(update []byte) []byte { return append([]byte{0, byte(2 + len(update))}, update...) }
	return []serverPacket{
		{"slow bitmap", rdptest.ShareData(pdu.PDUType2Update, 0, bitmap)},
		{"fast bitmap", fastPacket(buildUpdate(fastpath.FragSingle, bitmap))},
		{"slow order", rdptest.ShareData(pdu.PDUType2Update, 0, slowOrders)},
		{"fast order", fastPacket(fastOrders)},
	}
}

// drawDuringActivation connects a client over an in-memory connection
// and has the server send data after the Font Map, or before it on the
// first connection, in a reactivation or in a reconnect, as when says.
// It returns the first two pixels of the framebuffer and how many
// bitmap callbacks ran.
func drawDuringActivation(t *testing.T, data []byte, when string) (pixels []byte, calls int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		conns := make(chan net.Conn, 2)
		var peers [2]net.Conn
		for i := range peers {
			conn, peer := net.Pipe()
			conns <- conn
			peers[i] = peer
			defer peer.Close()
		}
		opts := DefaultOptions()
		opts.Host, opts.HeartbeatTimeout, opts.AutoReconnect = "example.invalid", 0, when == "reconnect"
		opts.Width, opts.Height, opts.Depth = 640, 480, 16
		c, err := NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.dialContext = func(context.Context, string, string) (net.Conn, error) {
			select {
			case conn := <-conns:
				return conn, nil
			default:
				return nil, io.EOF
			}
		}
		c.OnBitmap(func(*BitmapUpdate) { calls++ })
		reconnected := make(chan struct{}, 1)
		c.OnReconnected(func() { reconnected <- struct{}{} })
		result := make(chan error, 1)
		go func() { result <- c.Connect() }()
		write := func(server io.Writer, messages ...[]byte) {
			for _, m := range messages {
				if _, err := server.Write(m); err != nil {
					t.Fatal(err)
				}
			}
		}
		server := rdptest.Handshake(t, peers[0])
		if when == "before" {
			write(server, data)
		}
		write(server, rdptest.FontMap())
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		switch when {
		case "after":
			write(server, data)
		case "reactivation":
			rdptest.Reactivate(t, server, data)
		case "reconnect":
			if err := peers[0].Close(); err != nil {
				t.Fatal(err)
			}
			write(rdptest.Handshake(t, peers[1]), data, rdptest.FontMap())
			<-reconnected
		}
		synctest.Wait()
		framebuf, w, h := c.FramebufferTopDown()
		if w != 640 || h != 480 || len(framebuf) < 8 {
			t.Fatalf("framebuffer %dx%d with %d bytes, want 640x480", w, h, len(framebuf))
		}
		pixels = slices.Clone(framebuf[:8])
	})
	return pixels, calls
}

// TestDrawingDuringFinalization sends each kind of drawing before the
// Font Map that ends finalization, on the first connection, in a
// reactivation and in a reconnect. Each draws once, as it does after the
// Font Map, and its pixels stay in the framebuffer.
func TestDrawingDuringFinalization(t *testing.T) {
	for _, wire := range activationDrawing() {
		t.Run(wire.name, func(t *testing.T) {
			var want []byte
			t.Run("after", func(t *testing.T) {
				var calls int
				want, calls = drawDuringActivation(t, wire.data, "after")
				if calls != 1 || want[0]|want[1]|want[2] == 0 || want[4]|want[5]|want[6] == 0 {
					t.Fatalf("drawing after the Font Map: %d callbacks, pixels %x", calls, want)
				}
			})
			if want == nil {
				return
			}
			for _, when := range []string{"before", "reactivation", "reconnect"} {
				t.Run(when, func(t *testing.T) {
					if got, calls := drawDuringActivation(t, wire.data, when); calls != 1 || !bytes.Equal(got, want) {
						t.Errorf("%d callbacks and pixels %x, want one and %x as after the Font Map", calls, got, want)
					}
				})
			}
		})
	}
}

// TestChannelTrafficDuringReactivation sends more than finalizationReads
// virtual channel packets before the Font Map on both initial connection
// and reactivation, verifying that both succeed and deliver every packet.
func TestChannelTrafficDuringReactivation(t *testing.T) {
	const count = finalizationReads + 5
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()

		opts := DefaultOptions()
		opts.Host, opts.HeartbeatTimeout = "example.invalid", 0
		opts.Width, opts.Height = 640, 480
		c, err := NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.dialContext = func(context.Context, string, string) (net.Conn, error) {
			return conn, nil
		}

		var resizes int
		c.OnResize(func(_, _ int) { resizes++ })

		result := make(chan error, 1)
		go func() { result <- c.Connect() }()

		server := rdptest.Handshake(t, peer)
		// Send count virtual channel packets on the first static channel
		// (rdpdr, which has no handler registered here and is safely ignored
		// after channel dispatch) before Font Map on initial connect.
		vcPkt := rdptest.SendData(rdptest.FirstChannel, channelChunk(2, chunkFirst|chunkLast, "hi"))
		for range count {
			if _, err := server.Write(vcPkt); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := server.Write(rdptest.FontMap()); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatalf("initial Connect with %d VC packets failed: %v", count, err)
		}

		// Register a channel handler for the reactivation round to prove
		// every virtual channel packet is also dispatched during reactivation.
		var received int
		c.registerChannelHandler("rdpdr", func(_ uint16, _ []byte) { received++ })
		rdptest.Reactivate(t, server, times(count, vcPkt)...)
		synctest.Wait()

		if c.State() != StateConnected {
			t.Fatalf("state after reactivation = %v, want Connected", c.State())
		}
		if resizes != 1 {
			t.Errorf("OnResize calls = %d, want 1", resizes)
		}
		if received != count {
			t.Errorf("VC packets delivered during reactivation = %d, want %d", received, count)
		}
	})
}
