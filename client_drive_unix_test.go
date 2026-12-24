//go:build unix

package rdp

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpdr"
)

// driveAnswers reads what the client sends and returns the completion
// IDs of its device answers, in order.
func driveAnswers(server *tls.Conn) <-chan uint32 {
	// Component "rD", PacketId "CI": a Device I/O Completion.
	marker := []byte{0x72, 0x44, 0x43, 0x49}
	ids := make(chan uint32, 16)
	go func() {
		defer close(ids)
		for {
			packet, err := rdptest.ReadTPKT(server)
			if err != nil {
				return
			}
			if at := bytes.Index(packet, marker); at >= 0 && len(packet) >= at+12 {
				ids <- binary.LittleEndian.Uint32(packet[at+8:])
			}
		}
	}()
	return ids
}

// openRequest builds a Device I/O Request that opens an existing file
// of drive 1 for reading (MS-RDPEFS 2.2.1.4.1).
func openRequest(completion uint32, name string) []byte {
	var path []byte
	for _, u := range utf16.Encode([]rune(`\` + name + "\x00")) {
		path = binary.LittleEndian.AppendUint16(path, u)
	}
	le := binary.LittleEndian
	b := rdpdr.EncodeSharedHeader(rdpdr.ComponentRDPDR, rdpdr.PakIDDeviceIORequest)
	for _, v := range []uint32{1, 0, completion, rdpdr.IrpCreate, 0} { // DeviceId, FileId, CompletionId, functions
		b = le.AppendUint32(b, v)
	}
	b = le.AppendUint32(b, 0x00120089)        // DesiredAccess: read
	b = append(b, make([]byte, 12)...)        // AllocationSize, FileAttributes
	b = le.AppendUint32(b, 7)                 // SharedAccess: read, write and delete
	b = le.AppendUint32(b, rdpdr.FileOpen)    // CreateDisposition
	b = le.AppendUint32(b, 0)                 // CreateOptions
	b = le.AppendUint32(b, uint32(len(path))) // PathLength
	return append(b, path...)
}

// openWriter opens a FIFO for writing once a reader waits in its open,
// which ends that wait, and closes it with the test.
func openWriter(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			t.Cleanup(func() { _ = f.Close() })
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reader opened %s: %v", path, err)
		}
	}
}

// queueGoroutines counts the goroutines that run a drive's queue.
func queueGoroutines() int {
	buf := make([]byte, 1<<20)
	return bytes.Count(buf[:runtime.Stack(buf, true)], []byte("rdpdr.(*requestQueue).run("))
}

// TestDriveRequestKeepsSession opens a FIFO on a redirected drive, which
// waits for a writer as a read from a slow disk waits. Meanwhile the
// session draws a frame the server sends. A second request is answered
// after the first, in order. A third still waits when the client
// closes: Close returns, and once the open returns the drive is closed
// and no goroutine runs its queue.
func TestDriveRequestKeepsSession(t *testing.T) {
	dir := t.TempDir()
	first, last := filepath.Join(dir, "first"), filepath.Join(dir, "last")
	for _, fifo := range []string{first, last} {
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Skipf("cannot make a FIFO: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := rdptest.Listen(t)
	c := setupClient(t, srv.Port())
	c.opts.Drives = []DriveRedirect{{Name: "share", LocalPath: dir, ReadOnly: true}}
	frames := make(chan byte, 4)
	c.OnBitmap(func(u *BitmapUpdate) {
		select {
		case frames <- u.Data[0]:
		default:
		}
	})
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	s := srv.Next(t, 10*time.Second)
	answers := driveAnswers(s.TLS)
	channel := c.staticChannelID("rdpdr")
	send := func(message []byte) {
		t.Helper()
		if _, err := s.TLS.Write(message); err != nil {
			t.Fatal(err)
		}
	}
	open := func(completion uint32, name string) {
		t.Helper()
		request := openRequest(completion, name)
		send(rdptest.SendData(channel, channelChunk(uint32(len(request)), chunkFirst|chunkLast, string(request))))
	}

	open(1, "first")
	send(rdptest.Frame(1, 2, 0x5a))
	select {
	case got := <-frames:
		if got != 0x5a {
			t.Errorf("the client drew a frame starting %#x, want 0x5a", got)
		}
	case <-time.After(3 * time.Second):
		openWriter(t, first)
		t.Fatal("no frame while the drive waits for a file")
	}
	open(2, "file.txt")
	openWriter(t, first)
	var got []uint32
	for range 2 {
		select {
		case id := <-answers:
			got = append(got, id)
		case <-time.After(5 * time.Second):
			t.Fatalf("answers %v after the first open returned, want 1 and 2", got)
		}
	}
	if !slices.Equal(got, []uint32{1, 2}) {
		t.Errorf("answers %v, want 1 then 2", got)
	}

	open(3, "last")
	waitForStack(t, "rdpdr.(*requestQueue).run(", "os.(*Root).OpenFile(")
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = c.Close() // always nil
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		openWriter(t, last)
		t.Fatal("Close waited for the drive")
	}
	if n := openFiles(t, dir); n == 0 {
		t.Error("the drive closed under its request")
	}
	openWriter(t, last)
	for deadline := time.Now().Add(5 * time.Second); openFiles(t, dir) > 0 || queueGoroutines() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d descriptors of the drive open and %d queue goroutines after its last request returned",
				openFiles(t, dir), queueGoroutines())
		}
	}
}
