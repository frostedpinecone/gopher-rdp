package cliprdr

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// filePeer is a peer on the other end of the actual clipboard handler.
// Its checks use wire IDs independently of the handler's constants.
type filePeer struct {
	h    *Handler
	sent chan []byte
}

// startFilePeer negotiates capabilities and acknowledges the initial
// empty format list, leaving the sender ready for an explicit local copy.
func startFilePeer(t *testing.T, enabled bool, caps, want uint32) *filePeer {
	t.Helper()
	p := &filePeer{sent: make(chan []byte, 32)}
	p.h = NewHandler(func(data []byte) error {
		p.sent <- bytes.Clone(data)
		return nil
	}, testLog)
	if enabled {
		p.h.EnableFileStreaming()
	}
	p.h.ProcessPDU(encodeCapsPDU(caps))
	p.h.ProcessPDU(encodePDU(1, 0, nil))
	if data := p.take(t, 7, 0); len(data) != 16 || binary.LittleEndian.Uint32(data[12:]) != want {
		t.Fatalf("client capabilities %x, want flags %#x", data, want)
	}
	if data := p.take(t, 2, 0); len(data) != 0 {
		t.Fatalf("initial formats %x", data)
	}
	p.h.ProcessPDU(encodePDU(3, 1, nil))
	return p
}

// take checks the complete PDU header and the declared length.
func (p *filePeer) take(t *testing.T, kind, flags uint16) []byte {
	t.Helper()
	select {
	case b := <-p.sent:
		le := binary.LittleEndian
		if len(b) < 8 || le.Uint16(b) != kind || le.Uint16(b[2:]) != flags || le.Uint32(b[4:]) != uint32(len(b)-8) {
			t.Fatalf("want type %d flags %d, got %x", kind, flags, b[:min(len(b), 32)])
		}
		return b[8:]
	case <-time.After(5 * time.Second):
		t.Fatalf("missing clipboard PDU %d", kind)
		return nil
	}
}

// localFile creates an isolated file for one test.
func localFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	full := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(full, data, 0600); err != nil {
		t.Fatal(err)
	}
	return full
}

// offer starts approval and reads the registered format ID, which the
// peer must echo when asking for the list of descriptors.
func (p *filePeer) offer(ctx context.Context, t *testing.T, paths ...string) (uint32, <-chan error) {
	t.Helper()
	o, err := p.h.PrepareFiles(paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 0 {
		t.Fatal("sent a preview before approval")
	}
	result := make(chan error, 1)
	go func() { result <- o.Share(ctx) }()
	data := p.take(t, 2, 0)
	if len(data) != 46 || decodeUTF16LE(data[4:]) != "FileGroupDescriptorW" || !bytes.Equal(data[44:], []byte{0, 0}) {
		t.Fatalf("file format list %x", data)
	}
	return binary.LittleEndian.Uint32(data), result
}

// accept completes the offer and retrieves the file descriptors.
func (p *filePeer) accept(t *testing.T, paths ...string) []byte {
	t.Helper()
	id, result := p.offer(t.Context(), t, paths...)
	p.h.ProcessPDU(encodePDU(3, 1, nil))
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	p.h.ProcessPDU(encodeFormatDataRequest(id))
	return p.take(t, 5, 1)
}

// filePacket builds a size or range request for stream and file index.
func filePacket(stream, index, kind uint32, offset uint64, count uint32) []byte {
	le := binary.LittleEndian
	b := le.AppendUint32(nil, stream)
	b = le.AppendUint32(b, index)
	b = le.AppendUint32(b, kind)
	b = le.AppendUint64(b, offset)
	return encodePDU(8, 0, le.AppendUint32(b, count))
}

// request checks the stream ID, status and all bytes of the reply.
func (p *filePeer) request(t *testing.T, req []byte, flags uint16, want []byte) {
	t.Helper()
	p.h.ProcessPDU(req)
	got := p.take(t, 9, flags)
	if len(got) < 4 || !bytes.Equal(got[:4], req[8:12]) || !bytes.Equal(got[4:], want) {
		t.Fatalf("response %x (%d bytes), want stream %x with %d data bytes", got[:min(len(got), 36)], len(got), req[8:12], len(want))
	}
}

// TestClipboardFileStream checks exact wire layout, independent indices,
// random access, EOF and subsequent clipboard replacement.
func TestClipboardFileStream(t *testing.T) {
	p := startFilePeer(t, true, 0x36, 0x2E)
	defer p.h.Close()
	first := localFile(t, "empty", nil)
	data := bytes.Repeat([]byte{7, 9, 13, 1, 3}, 1<<20)
	second := localFile(t, "Ž.txt", data)
	b := p.accept(t, first, second)
	le := binary.LittleEndian
	want := make([]byte, 4+2*592)
	le.PutUint32(want, 2)
	for _, off := range []int{4, 596} {
		le.PutUint32(want[off:], 0x4044)
		le.PutUint32(want[off+36:], 0x80)
	}
	copy(want[76:], []byte{'e', 0, 'm', 0, 'p', 0, 't', 0, 'y', 0})
	copy(want[668:], []byte{0x7d, 1, '.', 0, 't', 0, 'x', 0, 't', 0})
	le.PutUint32(want[664:], uint32(len(data)))
	if !bytes.Equal(b, want) {
		t.Fatalf("file descriptors differ, got %d bytes, want %d", len(b), len(want))
	}
	p.request(t, filePacket(55, 0, 1, 0, 8), 1, make([]byte, 8))
	p.request(t, filePacket(71, 0, 2, 0, 50), 1, nil)
	p.request(t, filePacket(10, 1, 1, 0, 8), 1, le.AppendUint64(nil, uint64(len(data))))
	p.request(t, filePacket(7, 1, 2, uint64(len(data)-3), 16), 1, data[len(data)-3:])
	p.request(t, filePacket(73, 1, 2, 3, 2000), 1, data[3:2003])
	// Some peers always include the optional (unused) clipDataId.
	tail := append(filePacket(6, 1, 2, 4<<20, 4<<20), 0, 0, 0, 0)
	tail[4] = 28
	p.request(t, tail, 1, data[4<<20:])
	p.request(t, filePacket(4, 1, 2, 0, 4<<20), 1, data[:4<<20])
	if err := p.h.SetLocalClipboard("next"); err != nil {
		t.Fatal(err)
	}
	p.take(t, 2, 0)
	p.request(t, filePacket(8, 1, 2, 0, 4), 2, nil)
}

// TestClipboardFileApproval checks that a successful, current format
// list acknowledgement is required before exposing even a file name.
func TestClipboardFileApproval(t *testing.T) {
	name := localFile(t, "selected", []byte("file"))
	for _, test := range []struct {
		enabled bool
		caps    uint32
	}{{false, 6}, {true, 2}, {true, 4}} {
		p := startFilePeer(t, test.enabled, test.caps, 2)
		if _, err := p.h.PrepareFiles([]string{name}); err == nil {
			t.Errorf("negotiated files with %+v", test)
		}
		p.h.Close()
	}
	p := startFilePeer(t, true, 6, 14)
	defer p.h.Close()
	id, result := p.offer(t.Context(), t, name)
	p.h.ProcessPDU(encodeFormatDataRequest(id))
	p.take(t, 5, 2)
	p.h.ProcessPDU(encodePDU(3, 2, nil))
	if err := <-result; err == nil {
		t.Error("rejected offer succeeded")
	}
	p.h.ProcessPDU(encodeFormatDataRequest(id))
	p.take(t, 5, 2)
	ctx, cancel := context.WithCancel(t.Context())
	_, result = p.offer(ctx, t, name)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled offer returned %v", err)
	}
	p.h.ProcessPDU(encodePDU(3, 1, nil))
	p.request(t, filePacket(9, 0, 2, 0, 4), 2, nil)
}

// TestClipboardFileSelection rejects ambiguous or non-regular entries,
// stale previews and replacements between review and approval.
func TestClipboardFileSelection(t *testing.T) {
	p := startFilePeer(t, true, 6, 14)
	defer p.h.Close()
	name := localFile(t, "a.txt", []byte("one"))
	other := localFile(t, "A.txt", []byte("two"))
	for _, names := range [][]string{nil, {name, other}, {name, t.TempDir()}, {"relative"}, make([]string, 33)} {
		if _, err := p.h.PrepareFiles(names); err == nil {
			t.Errorf("accepted invalid selection %q", names)
		}
	}
	for _, base := range []string{"CON.doc", "note:fork", "trailing.", "a\\b", "bad\nname", strings.Repeat("x", 260)} {
		if validFileName(base) {
			t.Errorf("accepted %q", base)
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(name, link); err == nil {
		if _, err := p.h.PrepareFiles([]string{link}); err == nil {
			t.Error("accepted a symbolic link")
		}
	}
	o, err := p.h.PrepareFiles([]string{name})
	if err != nil || !slices.Equal(o.Names(), []string{"a.txt"}) {
		t.Fatalf("preview %v, %v", o, err)
	}
	if err := os.Rename(name, name+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := o.Share(ctx); err == nil || len(p.sent) != 0 {
		t.Error("shared a replacement file")
	}
	o, err = p.h.PrepareFiles([]string{name})
	if err != nil {
		t.Fatal(err)
	}
	p.h.SetEnabled(false)
	p.h.SetEnabled(true)
	p.take(t, 2, 0)
	p.h.ProcessPDU(encodePDU(3, 1, nil))
	if err := o.Share(ctx); err == nil || len(p.sent) != 0 {
		t.Error("shared an invalidated preview")
	}
}

// TestClipboardFileRequests rejects malformed, unlocked and out-of-range
// requests, retaining the ability to read the approved file afterwards.
func TestClipboardFileRequests(t *testing.T) {
	p := startFilePeer(t, true, 6, 14)
	defer p.h.Close()
	name := localFile(t, "file", []byte("abc"))
	p.accept(t, name)
	truncated := filePacket(1, 0, 2, 0, 2)
	truncated[4]++
	locked := append(filePacket(2, 0, 2, 0, 2), 1, 0, 0, 0)
	locked[4] = 28
	for _, req := range [][]byte{truncated, locked, filePacket(3, 1, 2, 0, 1), filePacket(4, 0, 3, 0, 2),
		filePacket(5, 0, 1, 1, 8), filePacket(6, 0, 1, 0, 7), filePacket(7, 0, 2, math.MaxUint64, 4),
		filePacket(8, 0, 2, 0, math.MaxUint32), filePacket(9, 0, 2, 4, 1), filePacket(10, 0, 2, 1<<32, 1)} {
		p.request(t, req, 2, nil)
	}
	p.request(t, filePacket(56, 0, 2, 0, 3), 1, []byte("abc"))
	p.h.ProcessPDU(encodeFormatListLong(nil))
	p.take(t, 3, 1)
	p.request(t, filePacket(57, 0, 2, 0, 3), 2, nil)
	if state := p.h.State(); state.Text != "" || len(state.Image) != 0 {
		t.Errorf("reconnect state %+v", state)
	}
}

// TestClipboardFileChanged refuses even a size query once a write has
// changed the approved file. A fresh offer can share the new contents.
func TestClipboardFileChanged(t *testing.T) {
	p := startFilePeer(t, true, 6, 14)
	defer p.h.Close()
	name := localFile(t, "file", []byte("old"))
	p.accept(t, name)
	read := filePacket(12, 0, 2, 0, 8)
	p.request(t, read, 1, []byte("old"))
	if err := os.WriteFile(name, []byte("revised"), 0600); err != nil {
		t.Fatal(err)
	}
	p.request(t, filePacket(13, 0, 1, 0, 8), 2, nil)
	p.request(t, read, 2, nil)
	p.accept(t, name)
	p.request(t, read, 1, []byte("revised"))
}

// TestClipboardFileRestart interrupts an unanswered offer, renegotiates,
// and checks that disabling sharing retires the next active transfer.
func TestClipboardFileRestart(t *testing.T) {
	p := startFilePeer(t, true, 6, 14)
	defer p.h.Close()
	name := localFile(t, "file", []byte("yes"))
	_, result := p.offer(t.Context(), t, name)
	p.h.ProcessPDU(encodePDU(1, 0, nil))
	p.take(t, 7, 0)
	if b := p.take(t, 2, 0); len(b) != 0 {
		t.Fatalf("restored file formats %x", b)
	}
	if err := <-result; err == nil {
		t.Error("restart accepted an old offer")
	}
	p.h.ProcessPDU(encodePDU(3, 1, nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.h.WaitFormatList(ctx); err != nil {
		t.Fatalf("still waiting on the prior clipboard process: %v", err)
	}
	p.accept(t, name)
	req := filePacket(1, 0, 2, 0, 3)
	p.request(t, req, 1, []byte("yes"))
	p.h.SetEnabled(false)
	p.request(t, req, 2, nil)
}

// heldRead pauses a worker in ReadAt and records cleanup.
type heldRead struct {
	fileReader
	gate     chan struct{}
	released bool
}

// ReadAt waits for the test to resume the file system.
func (r *heldRead) ReadAt(buf []byte, off int64) (int, error) {
	<-r.gate
	return r.fileReader.ReadAt(buf, off)
}

// Close records release of this handle.
func (r *heldRead) Close() error {
	r.released = true
	return r.fileReader.Close()
}

// TestClipboardFileBlocked fills the pending queue during a stalled
// read. A new copy must be acknowledged before the read finishes.
func TestClipboardFileBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := startFilePeer(t, true, 6, 14)
		defer p.h.Close()
		name := localFile(t, "file", []byte("old"))
		p.accept(t, name)
		f := p.h.files
		r := &heldRead{fileReader: f.open[0], gate: make(chan struct{})}
		f.open[0] = r
		go func() {
			p.h.ProcessPDU(filePacket(1, 0, 2, 0, 3))
		}()
		synctest.Wait()
		go func() {
			for i := uint32(2); i <= 10; i++ {
				p.h.ProcessPDU(filePacket(i, 0, 2, 0, 3))
			}
			p.h.ProcessPDU(encodeFormatListLong(nil))
		}()
		synctest.Wait()
		ready := len(p.sent)
		close(r.gate)
		synctest.Wait()
		if ready != 2 || len(p.sent) != 2 || !r.released {
			t.Fatalf("early replies %d total %d closed %v", ready, len(p.sent), r.released)
		}
		if stream := p.take(t, 9, 2); !bytes.Equal(stream, []byte{10, 0, 0, 0}) {
			t.Errorf("overflow stream %x", stream)
		}
		p.take(t, 3, 1)
	})
}
