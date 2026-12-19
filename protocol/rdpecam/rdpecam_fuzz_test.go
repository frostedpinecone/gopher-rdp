package rdpecam

import (
	"log/slog"
	"slices"
	"testing"
)

// replyIDs are the message IDs the client may send in reply to the
// server.
var replyIDs = []byte{msgSuccessResponse, msgDeviceAddedNotify, msgStreamListResponse,
	msgMediaTypeListResponse, msgCurrentMediaTypeResp, msgPropertyListResponse}

// FuzzProcessPDU feeds arbitrary server messages to the enumeration and
// device channels. None may panic, and every reply must carry the
// protocol version and a reply message ID.
func FuzzProcessPDU(f *testing.F) {
	f.Add([]byte{protoVersion, msgSelectVersionResponse})
	f.Add([]byte{protoVersion, msgStreamListRequest})
	f.Add([]byte{protoVersion, msgSampleRequest, 0})
	start := make([]byte, 2+1+26)
	start[0], start[1] = protoVersion, msgStartStreamsRequest
	(&MediaType{Format: FormatH264, Width: 640, Height: 480, FPSNum: 30, FPSDenom: 1}).marshal(start[3:])
	f.Add(start)
	f.Fuzz(func(t *testing.T, data []byte) {
		var sent [][]byte
		h := NewHandler(slog.New(slog.DiscardHandler), "Fuzz Camera")
		h.SetEnumSendFn(testSendFn(&sent))
		h.SetDevSendFn(testChID, testSendFn(&sent))
		h.ProcessEnumPDU(data)
		h.ProcessDevPDU(testChID, data)
		h.Stop()
		for _, msg := range sent {
			if len(msg) < 2 || msg[0] != protoVersion || !slices.Contains(replyIDs, msg[1]) {
				t.Fatalf("reply %x to %x", msg, data)
			}
		}
	})
}
