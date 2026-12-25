//go:build gui

package gui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io/fs"
	"slices"
	"time"

	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/protocol/cliprdr"
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

// filesPerPage keeps the entire selection reviewable on small screens.
const filesPerPage = 4

// fileDrop belongs to one desktop window and connection. Only the game
// loop changes it. Disk access and the server acknowledgement run outside
// that loop and return a result to the original prompt.
type fileDrop struct {
	target                string
	done                  <-chan struct{}
	result                chan dropResult
	cancel                context.CancelFunc
	offer                 *cliprdr.FileOffer
	paste                 fileCopy // only a file-manager paste should send Ctrl+V
	names                 []string
	message               string
	first, focus, pressed int
	visible               bool
	closing               bool
}

// dropResult reports preparation (with an offer) or sharing (without one).
type dropResult struct {
	offer *cliprdr.FileOffer
	err   error
}

// droppedPaths reads only the root entries supplied by Ebitengine.
// Descending into a directory would also select files the user never saw.
func droppedPaths(files fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, errors.New("could not read the dropped files")
	}
	if len(entries) == 0 || len(entries) > cliprdr.MaxClipboardFiles {
		return nil, fmt.Errorf("drop between 1 and %d files at a time", cliprdr.MaxClipboardFiles)
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		file, ok := entry.(ebiten.AbsPather)
		if !ok || !entry.Type().IsRegular() {
			return nil, errors.New("drop regular files from one directory, without folders or links")
		}
		names[i] = file.AbsPath()
	}
	return names, nil
}

// startDrop prepares a selection for manual paste in a remote folder.
func (g *game) startDrop(files fs.FS) {
	g.startFileReview(g.client.Done(), files, fileCopy{})
}

// startFileReview checks the selection off the game loop. No file names
// or bytes go to the server until the user has chosen to share.
func (g *game) startFileReview(done <-chan struct{}, files fs.FS, paste fileCopy) {
	d := &fileDrop{target: g.dropTarget, done: done, pressed: -1, paste: paste}
	g.drop = d
	g.view.key = "" // different file lists can print alike when names contain spaces
	if d.target == "" {
		d.message = "File sharing is off for this session."
		return
	}
	if paste.err != nil {
		d.message = display.Sentence(paste.err.Error())
		return
	}
	d.result = make(chan dropResult, 1)
	go func() {
		paths := paste.paths
		if files != nil {
			var err error
			paths, err = droppedPaths(files)
			if err != nil {
				d.result <- dropResult{err: err}
				return
			}
		}
		offer, err := g.client.PrepareClipboardFiles(paths)
		d.result <- dropResult{offer: offer, err: err}
	}()
}

// dismissDrop leaves any operation that is still running with no window
// to publish to. Resynchronize keyboard state after consuming local input.
func (g *game) dismissDrop() {
	if g.drop == nil {
		return
	}
	if g.drop.cancel != nil {
		g.drop.cancel()
	}
	g.drop = nil
	g.polled.locksSent.Store(false)
}

// updateDrop keeps local confirmation keys and clicks out of the session.
func (g *game) updateDrop() {
	d := g.drop
	if closedChan(d.done) {
		g.dismissDrop()
		return
	}
	if d.closing || d.finished() || inpututil.IsKeyJustPressed(ebiten.KeyEscape) && d.cancel == nil {
		// A held confirmation key would be pressed again by the input
		// synchronisation on the first tick back in the session.
		d.closing = true
		if !reviewKeyHeld() {
			g.dismissDrop()
		}
		return
	}
	if !d.visible || d.cancel != nil {
		return
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyTab) && d.offer != nil {
		d.focus = 1 - d.focus
	}
	switch d.choose(&g.view) {
	case 0:
		d.closing = true
	case 1:
		d.advance(g.clip)
	}
}

// reviewKeyHeld keeps the physical paste and approval keystrokes local
// until they have been released.
func reviewKeyHeld() bool {
	return ebiten.IsKeyPressed(ebiten.KeyEnter) || ebiten.IsKeyPressed(ebiten.KeySpace) ||
		ebiten.IsKeyPressed(ebiten.KeyEscape) || ebiten.IsKeyPressed(ebiten.KeyTab) ||
		ebiten.IsKeyPressed(ebiten.KeyV) || ctrlPressed()
}

// choose returns the activated button, or -1. A click has to start
// and end on the same button.
func (d *fileDrop) choose(view *dialogView) int {
	i, hit := view.layout.hit(image.Pt(ebiten.CursorPosition()))
	if hit {
		view.setCursor(ebiten.CursorShapePointer)
	} else {
		view.setCursor(ebiten.CursorShapeDefault)
	}
	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) && hit {
		d.pressed = i
	}
	chosen := -1
	if inpututil.IsMouseButtonJustReleased(ebiten.MouseButtonLeft) {
		if hit && i == d.pressed {
			chosen = i
		}
		d.pressed = -1
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyEnter) || inpututil.IsKeyJustPressed(ebiten.KeySpace) {
		chosen = d.focus
	}
	return chosen
}

// finished consumes a worker result and reports whether the remote
// clipboard accepted the offer. An error stays visible until dismissed.
func (d *fileDrop) finished() bool {
	select {
	case r := <-d.result:
		d.result = nil
		if d.cancel != nil {
			d.cancel()
			d.cancel = nil
		}
		d.visible = false
		d.focus, d.pressed = 0, -1
		switch {
		case r.err != nil:
			d.message = display.Sentence(r.err.Error())
		case r.offer != nil:
			d.offer, d.names = r.offer, r.offer.Names()
		default:
			return true
		}
	default:
	}
	return false
}

// advance shows the next page, or shares the selection on the last one.
func (d *fileDrop) advance(clip *clipboardSync) {
	d.visible = false
	d.focus, d.pressed = 0, -1
	if d.first+filesPerPage < len(d.names) {
		d.first += filesPerPage
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	d.cancel = cancel
	offer := d.offer
	d.offer = nil
	result := make(chan dropResult, 1)
	d.result = result
	go func() {
		result <- dropResult{err: clip.shareFiles(ctx, offer, d.paste)}
	}()
}

// shareFiles checks a file-manager selection again at approval. A drop
// also supersedes any file selection still on the local clipboard.
func (clip *clipboardSync) shareFiles(ctx context.Context, offer *cliprdr.FileOffer, paste fileCopy) error {
	clip.mu.Lock()
	epoch := clip.remote.Load()
	var text string
	var img []byte
	if !clip.checkFiles() {
		text, img = clip.snapshot()
	}
	files := clip.files
	clip.mu.Unlock()
	if len(paste.paths) > 0 && (paste.epoch != epoch || files.err != nil || !slices.Equal(files.paths, paste.paths)) {
		return errors.New("clipboard changed, copy the files and paste again")
	}
	if err := offer.Share(ctx); err != nil {
		return err
	}
	// Protect the offer from a focus change announcing older text.
	clip.mu.Lock()
	if clip.remote.Load() == epoch {
		clip.lastText, clip.lastImage, clip.hasSnap = text, img, true
		clip.files.used = true
	}
	clip.mu.Unlock()
	if len(paste.paths) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		return clip.pasteFiles(offer)
	}
	return nil
}

// content describes a local action. The server sees only the names shown.
func (d *fileDrop) content() dialogContent {
	c := dialogContent{mark: formAccent, focus: d.focus, pressed: d.pressed, buttons: []string{"Cancel"}}
	switch {
	case d.message != "":
		c.title, c.mark = "Cannot share files", formError
		c.body, c.buttons = []string{d.message}, []string{"OK"}
	case d.cancel != nil:
		c.title, c.buttons = "Waiting for the remote clipboard…", nil
	case d.offer == nil:
		c.title = "Checking files…"
	default:
		last := min(d.first+filesPerPage, len(d.names))
		c.title = fmt.Sprintf("Share files %d–%d of %d?", d.first+1, last, len(d.names))
		c.verbatim = append([]string{"Remote computer: " + d.target}, d.names[d.first:last]...)
		c.detail = "The remote computer can read these files as soon as you share. Then press Ctrl+V in the remote folder."
		action := "Share"
		if len(d.paste.paths) > 0 {
			c.detail = "The remote computer can read these files immediately. Paste them into the active remote window?"
			action = "Share and paste"
		}
		if last < len(d.names) {
			action = "Next"
		}
		c.buttons = append(c.buttons, action)
	}
	return c
}

// draw uses the connection dialog's layout and controls. Never enable
// approval while part of the list would be outside the window.
func (d *fileDrop) draw(screen *ebiten.Image, v *dialogView, scale float64) {
	c := d.content()
	v.draw(screen, &c, scale)
	d.visible = v.err == nil && len(v.layout.buttons) > 0
}
