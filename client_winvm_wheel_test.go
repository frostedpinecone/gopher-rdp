package rdp

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/wintest"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// wheelMeasureEnv names the environment variable that, set to 1, runs
// TestWindowsWheelDelivery.
const wheelMeasureEnv = "GOPHER_RDP_WINDOWS_WHEEL"

// wheelTurns is how often the measurement sends a turn each way.
const wheelTurns = 20

// One wheel click's rotation and the largest a wheel event can carry.
const (
	oneClick    uint16 = 120
	twoClicks   uint16 = 240
	maxRotation uint16 = 255
)

// wheelWay is one way of sending a wheel turn of some clicks.
type wheelWay struct {
	name   string
	clicks int
	send   func(c *Client) error
}

// wheelClient sends a turn as the client does: SendMouseWheel.
func wheelClient(clicks int) wheelWay {
	return wheelWay{fmt.Sprintf("%d clicks with SendMouseWheel", clicks), clicks, func(c *Client) error {
		return c.SendMouseWheel(200, 150, clicks, false)
	}}
}

// wheelOnePDU sends a turn as the client did until 2026-12-26: a wheel
// event for each click, all in one fast-path Input PDU.
func wheelOnePDU(clicks int) wheelWay {
	return wheelWay{fmt.Sprintf("%d clicks, an event each, in one PDU", clicks), clicks, func(c *Client) error {
		var events []byte
		for range clicks {
			events = fastpath.AppendMouseEvent(events, pdu.PtrFlagsWheel|oneClick, 200, 150)
		}
		return c.sendFastPathInput(clicks, events)
	}}
}

// wheelEvents sends a turn as wheel events of the given rotations, each
// in its own Input PDU, gap apart.
func wheelEvents(name string, gap time.Duration, rotations ...uint16) wheelWay {
	units := 0
	for _, r := range rotations {
		units += int(r)
	}
	return wheelWay{name, units / int(oneClick), func(c *Client) error {
		for i, r := range rotations {
			if i > 0 {
				time.Sleep(gap)
			}
			if err := c.SendMouse(200, 150, 0x0200|r); err != nil { // PTRFLAGS_WHEEL
				return err
			}
		}
		return nil
	}}
}

// rotations returns n rotations of r.
func rotations(n int, r uint16) []uint16 {
	out := make([]uint16, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// wheelWays lists the ways the measurement compares: the client's own,
// its former one, those of FreeRDP 3.33.1's two clients when a turn's
// clicks come at once, and paced events of one and of two clicks.
func wheelWays() []wheelWay {
	const ms = time.Millisecond
	return []wheelWay{
		wheelClient(3),
		wheelClient(6),
		wheelClient(20),
		wheelOnePDU(3),
		wheelOnePDU(6),
		wheelEvents("6 clicks, an event each, at once, as xfreerdp", 0, rotations(6, oneClick)...),
		wheelEvents("6 clicks as 255+255+210, at once, as sdl-freerdp", 0, maxRotation, maxRotation, 210),
		wheelEvents("6 clicks, an event each, 2 ms apart", 2*ms, rotations(6, oneClick)...),
		wheelEvents("20 clicks, an event each, 2 ms apart", 2*ms, rotations(20, oneClick)...),
		wheelEvents("6 clicks, an event each, 10 ms apart", 10*ms, rotations(6, oneClick)...),
		wheelEvents("20 clicks, an event each, 10 ms apart", 10*ms, rotations(20, oneClick)...),
		wheelEvents("6 clicks as 3 events of two, at once", 0, rotations(3, twoClicks)...),
		wheelEvents("6 clicks as 3 events of two, 2 ms apart", 2*ms, rotations(3, twoClicks)...),
		wheelEvents("20 clicks as 10 events of two, 10 ms apart", 10*ms, rotations(10, twoClicks)...),
	}
}

// clumpRelay listens on a loopback port and relays each connection to
// target. With every above zero it passes the client's bytes on only
// that often, all that came meanwhile in one write, as a link does that
// delivers packets in clumps; the server's bytes pass at once. It
// returns the port.
func clumpRelay(t *testing.T, target string, every time.Duration) int {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var relays sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		relays.Wait()
	})
	relays.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			relays.Go(func() { relayClumped(ctx, client, target, every) })
		}
	})
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("the relay listens on %v", listener.Addr())
	}
	return addr.Port
}

// relayClumped relays one connection until either side ends or ctx does.
func relayClumped(ctx context.Context, client net.Conn, target string, every time.Duration) {
	defer func() { _ = client.Close() }()
	var dialer net.Dialer
	server, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	ended := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(client, server)
		ended <- struct{}{}
	}()
	go func() {
		if every > 0 {
			copyClumped(server, client, every)
		} else {
			_, _ = io.Copy(server, client)
		}
		ended <- struct{}{}
	}()
	select {
	case <-ended:
	case <-ctx.Done():
	}
}

// copyClumped copies src to dst, writing every so often all that was read
// meanwhile, until src ends or a write fails.
func copyClumped(dst io.Writer, src io.Reader, every time.Duration) {
	var mu sync.Mutex
	var pending []byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64<<10)
		for {
			n, err := src.Read(buf)
			mu.Lock()
			pending = append(pending, buf[:n]...)
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for ended := false; !ended; {
		select {
		case <-ticker.C:
		case <-done:
			ended = true
		}
		mu.Lock()
		clump := pending
		pending = nil
		mu.Unlock()
		if len(clump) > 0 {
			if _, err := dst.Write(clump); err != nil {
				return
			}
		}
	}
}

// wheelRotation adds up the rotation of the vertical wheel events the
// event window has received since ClearEvents.
func wheelRotation(s *wintest.Server) int {
	sum := 0
	for _, event := range s.Events() {
		if name, rotation, _ := strings.Cut(event, " "); name == "wheel" {
			n, _ := strconv.Atoi(rotation)
			sum += n
		}
	}
	return sum
}

// measureWheel sends a turn one way wheelTurns times and returns in how
// many of them the whole rotation reached the event window, and the least
// that did.
func measureWheel(t *testing.T, s *wintest.Server, c *Client, way wheelWay) (whole, least int) {
	t.Helper()
	want := way.clicks * int(oneClick)
	least = want
	for range wheelTurns {
		s.ClearEvents()
		if err := way.send(c); err != nil {
			t.Fatalf("%s: %v", way.name, err)
		}
		time.Sleep(600 * time.Millisecond) // for the session to take the turn and log it
		got := wheelRotation(s)
		if got == want {
			whole++
		}
		least = min(least, got)
	}
	return whole, least
}

// TestWindowsWheelDelivery measures how much of a wheel turn reaches a
// window in the Windows session for several ways of sending it, over a
// link that delivers the client's packets at once and over ones that
// deliver them in clumps every 5 and every 20 ms. It checks nothing: it
// logs a line for each way and link, takes about ten minutes, and runs
// only when GOPHER_RDP_WINDOWS_WHEEL is 1. Windows takes fast-path
// input, which the one-PDU way needs.
func TestWindowsWheelDelivery(t *testing.T) {
	if os.Getenv(wheelMeasureEnv) != "1" {
		t.Skipf("set %s=1 to measure wheel turns against Windows", wheelMeasureEnv)
	}
	s := wintest.Start(t)
	target := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	for _, every := range []time.Duration{0, 5 * time.Millisecond, 20 * time.Millisecond} {
		link := "packets at once"
		if every > 0 {
			link = fmt.Sprintf("clumps every %v", every)
		}
		c, err := NewClient(&Options{Host: "127.0.0.1", Port: clumpRelay(t, target, every), Username: s.User,
			Password: s.Password, RequireNLA: true, Width: 1024, Height: 768, Depth: 32})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Connect(); err != nil {
			t.Fatalf("connecting to Windows through the relay: %v", err)
		}
		s.WaitSession()
		windowsEvents(t, s, c, "en-US")
		for _, way := range wheelWays() {
			whole, least := measureWheel(t, s, c, way)
			t.Logf("%-18s | %-49s | whole in %2d of %d turns, least %4d of %4d units",
				link, way.name, whole, wheelTurns, least, way.clicks*int(oneClick))
		}
		_ = c.Close()
	}
}
