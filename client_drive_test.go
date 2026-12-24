package rdp

import (
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/rdpdr"
)

// TestDeviceAnswerAfterReconnect lets the device handler of an earlier
// connection send after a reconnect replaced it, as a drive does whose
// read returns late. Nothing reaches the new connection, which numbers
// its requests anew. The current handler still sends.
func TestDeviceAnswerAfterReconnect(t *testing.T) {
	c, conn := channelSession(t, func(o *Options) {
		o.Drives = []DriveRedirect{{Name: "share", LocalPath: t.TempDir()}}
	})
	defer c.closeHandlers()
	// A Server Announce Request, which a handler answers at once.
	announce := append(rdpdr.EncodeSharedHeader(rdpdr.ComponentRDPDR, rdpdr.PakIDServerAnnounce), 1, 0, 13, 0, 4, 3, 2, 1)
	old := c.rdpdrHandler
	old.ProcessPDU(announce)
	if len(conn.packets) == 0 {
		t.Fatal("the handler sent nothing on its own connection")
	}

	// A reconnect closes the handlers, drops them and creates new ones.
	c.closeHandlers()
	c.clearHandlers()
	c.setupDeviceRedirection()
	before := len(conn.packets)
	old.ProcessPDU(announce)
	if n := len(conn.packets) - before; n != 0 {
		t.Errorf("the earlier connection's handler sent %d packets to the new one", n)
	}
	c.rdpdrHandler.ProcessPDU(announce)
	if len(conn.packets) == before {
		t.Error("the new handler sent nothing")
	}
}
