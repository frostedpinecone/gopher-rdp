package web

import (
	"bytes"
	"log/slog"
	"slices"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// stalledSession stands for a client in a given state.
type stalledSession struct {
	state   rdp.ConnectionState
	stalled bool
}

// State returns the connection's state.
func (s stalledSession) State() rdp.ConnectionState { return s.state }

// Stalled reports whether the connection is not answering.
func (s stalledSession) Stalled() bool { return s.stalled }

// recordingTab returns a tab's controls and the connection that records
// what they send.
func recordingTab() (browserControls, *recordingConn) {
	conn := &recordingConn{}
	return browserControls{conn: &wsConn{Conn: conn, done: make(chan struct{})}, log: slog.New(slog.DiscardHandler)}, conn
}

// TestStallReachesTabs checks that a viewer passes the client's stall
// reports on to its tabs, after the callback that was set before.
func TestStallReachesTabs(t *testing.T) {
	opts := rdp.DefaultOptions()
	opts.Host = "example.invalid"
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tab, conn := recordingTab()
	var earlier []bool
	client.OnStall(func(stalled bool) {
		earlier = append(earlier, stalled)
		if len(conn.writes) != len(earlier)-1 {
			t.Errorf("the tab heard of report %d before the earlier callback", len(earlier))
		}
	})
	watchRecovery(client, func(notify func(browserControls)) { notify(tab) }, func(int, int) {}, func() {})
	report := client.GetOnStall()
	report(true)
	report(false)
	if !slices.Equal(earlier, []bool{true, false}) {
		t.Errorf("the earlier callback got %v, want the stall and its end", earlier)
	}
	want := [][]byte{{0x82, 2, wsMsgStall, 1}, {0x82, 2, wsMsgStall, 0}}
	if !slices.EqualFunc(conn.writes, want, bytes.Equal) {
		t.Errorf("the tab got %x, want %x", conn.writes, want)
	}
}

// TestStallOnAttach checks what a new tab hears: its session's state,
// and a stall only while the connection is not answering.
func TestStallOnAttach(t *testing.T) {
	connected := []byte{0x82, 2, wsMsgAttached, statusConnected}
	for _, c := range []struct {
		name    string
		session stalledSession
		want    [][]byte
	}{
		{"an answering connection", stalledSession{rdp.StateConnected, false}, [][]byte{connected}},
		{"a stalled connection", stalledSession{rdp.StateConnected, true},
			[][]byte{connected, {0x82, 2, wsMsgStall, 1}}},
		{"a recovery", stalledSession{rdp.StateDisconnected, false},
			[][]byte{{0x82, 2, wsMsgAttached, statusReconnecting}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tab, conn := recordingTab()
			tab.attached(c.session)
			if !slices.EqualFunc(conn.writes, c.want, bytes.Equal) {
				t.Errorf("the tab got %x, want %x", conn.writes, c.want)
			}
		})
	}
}
