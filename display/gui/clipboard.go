//go:build gui

package gui

import (
	"bytes"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// pasteAckTimeout bounds how long a paste waits for CB_FORMAT_LIST_RESPONSE
// before forwarding the paste keystroke anyway.
const pasteAckTimeout = 250 * time.Millisecond

// clipboardSync tracks the last local clipboard snapshot shared with
// the remote session so unchanged local data is not re-announced on
// every focus change or remote-to-remote paste.
type clipboardSync struct {
	mu         sync.Mutex
	disabled   bool
	readFiles  func() ([]string, error)
	pasteFiles func(*cliprdr.FileOffer) error
	remote     atomic.Uint64 // a newer remote copy wins, even without text or images
	files      fileCopy
	lastText   string
	lastImage  []byte
	hasSnap    bool
	images     bool
	readText   func() (string, error)
	readImage  func() ([]byte, error)
	writeText  func(string) error
	writeImage func([]byte) error
	announce   func(text string, png []byte) error
	waitAck    func(time.Duration) error
	log        *slog.Logger
	// focused reports whether the window had the focus at the last
	// tick; only the game loop reads and writes it.
	focused bool
}

// fileCopy remembers which selection was seen before a remote copy.
// Only an explicit paste may turn a selection into an offer.
type fileCopy struct {
	paths []string
	epoch uint64
	used  bool
	err   error
}

// checkFiles records file selections without announcing their text
// fallback or opening any files. The caller holds mu.
func (s *clipboardSync) checkFiles() bool {
	if s.readFiles == nil {
		return false
	}
	epoch := s.remote.Load()
	paths, err := s.readFiles()
	s.files.err = err
	if err != nil {
		return true
	}
	if !slices.Equal(paths, s.files.paths) {
		s.files = fileCopy{paths: paths, epoch: epoch}
		s.hasSnap = false
	}
	return len(paths) != 0
}

// newClipboardSync returns a clipboard synchronizer backed by the OS
// clipboard helpers.
func newClipboardSync(
	log *slog.Logger,
	images bool,
	announce func(text string, png []byte) error,
	waitAck func(time.Duration) error,
) *clipboardSync {
	return &clipboardSync{
		images:     images,
		readText:   display.ReadClipboard,
		readImage:  display.ReadClipboardImage,
		writeText:  display.WriteClipboard,
		writeImage: display.WriteClipboardImage,
		announce:   announce,
		waitAck:    waitAck,
		log:        log,
	}
}

// snapshot reads the ordinary local clipboard formats with mu held.
func (s *clipboardSync) snapshot() (string, []byte) {
	text, errText := s.readText()
	if errText != nil {
		s.log.Debug("ReadClipboard failed", "error", errText)
		text = ""
	}
	var img []byte
	if s.images {
		var errImg error
		img, errImg = s.readImage()
		if errImg != nil {
			s.log.Debug("ReadClipboardImage failed", "error", errImg)
			img = nil
		}
	}
	return text, img
}

// syncLocal reads the local clipboard and announces it when its content
// is non-empty and differs from the last shared snapshot.
func (s *clipboardSync) syncLocal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disabled || s.checkFiles() {
		return false
	}
	text, img := s.snapshot()
	if text == "" && len(img) == 0 {
		return false
	}
	if s.hasSnap && text == s.lastText && bytes.Equal(img, s.lastImage) {
		return false
	}
	if err := s.announce(text, img); err != nil {
		s.log.Error("clipboard announce failed", "error", err)
		return false
	}
	s.lastText = text
	s.lastImage = img
	s.hasSnap = true
	return true
}

// focusChanged announces local clipboard changes when the window gains
// the focus, so that a copy made in another window is offered before
// any paste, by Ctrl+V or a menu. The game loop calls it every tick;
// a disconnected window calls it with focused false.
func (s *clipboardSync) focusChanged(focused bool) {
	if focused && !s.focused {
		s.syncLocal()
	}
	s.focused = focused
}

// forget drops the shared snapshot, which a new session does not have.
func (s *clipboardSync) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastText, s.lastImage, s.hasSnap = "", nil, false
}

// beforePaste diverts a new file selection to the local approval dialog.
// Ordinary pastes still wait for pending text and image announcements.
func (s *clipboardSync) beforePaste() fileCopy {
	if s.disabled {
		return fileCopy{}
	}
	s.syncLocal()
	s.mu.Lock()
	files := s.files
	s.mu.Unlock()
	if files.err != nil || len(files.paths) > 0 && !files.used && files.epoch == s.remote.Load() {
		return files
	}
	if s.waitAck == nil {
		return fileCopy{}
	}
	if err := s.waitAck(pasteAckTimeout); err != nil {
		s.log.Debug("clipboard format list ack wait ended", "error", err)
	}
	return fileCopy{}
}

// writeRemoteText writes remote clipboard text locally and records it
// as the current shared snapshot so a subsequent paste does not
// re-announce it.
func (s *clipboardSync) writeRemoteText(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeText(text); err != nil {
		s.log.Error("WriteClipboard failed", "error", err)
		return
	}
	s.files = fileCopy{}
	s.lastText = text
	s.lastImage = nil
	s.hasSnap = true
}

// writeRemoteImage writes a remote clipboard PNG locally and records it
// as the current shared snapshot.
func (s *clipboardSync) writeRemoteImage(pngData []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeImage(pngData); err != nil {
		s.log.Error("WriteClipboardImage failed", "error", err)
		return
	}
	s.files = fileCopy{}
	s.lastText = ""
	s.lastImage = slices.Clone(pngData)
	s.hasSnap = true
}

// metaPressed reports whether either Meta (Super/Command) key is held.
func metaPressed() bool {
	return ebiten.IsKeyPressed(ebiten.KeyMetaLeft) || ebiten.IsKeyPressed(ebiten.KeyMetaRight)
}

// pastePressed reports whether the local paste shortcut was just pressed.
func pastePressed() bool {
	if !inpututil.IsKeyJustPressed(ebiten.KeyV) {
		return false
	}
	if runtime.GOOS == "darwin" {
		return ctrlPressed() || metaPressed()
	}
	return ctrlPressed()
}
