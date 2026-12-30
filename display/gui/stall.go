//go:build gui

package gui

import (
	"image"
	"math"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/colorm"
	"golang.org/x/image/font"
)

// stallText is the notice over a picture whose connection does not answer.
const stallText = "The remote computer is not responding…"

// stallView draws a session's picture in grey under a notice while the
// server's computer does not acknowledge what the client sends. It keeps
// the notice's image until the window's scale changes.
type stallView struct {
	scale  float64 // the scale notice was drawn for
	notice *ebiten.Image
	err    error
}

// picture draws the session's screen on dst without its colours.
func (v *stallView) picture(dst, screen *ebiten.Image) {
	var grey colorm.ColorM
	grey.ChangeHSV(0, 0, 1)
	colorm.DrawImage(dst, screen, grey, nil)
}

// draw puts the notice at the top of dst, centred, at the given scale.
// A notice that cannot be drawn leaves the grey picture to tell.
func (v *stallView) draw(dst *ebiten.Image, scale float64) {
	if v.err != nil {
		return
	}
	if v.notice == nil || v.scale != scale {
		faces, err := newFormFaces(scale)
		if err != nil {
			v.err = err
			return
		}
		if v.notice != nil {
			v.notice.Deallocate()
		}
		v.notice, v.scale = ebiten.NewImageFromImage(renderStallNotice(faces.text, scale)), scale
	}
	op := &ebiten.DrawImageOptions{}
	at := stallNoticeAt(dst.Bounds().Dx(), v.notice.Bounds().Dx(), scale)
	op.GeoM.Translate(float64(at.X), float64(at.Y))
	dst.DrawImage(v.notice, op)
}

// stallNoticeAt returns the corner of a notice of the given width in a
// window of the given width: centred, 10 pixels at scale 1 from the top.
func stallNoticeAt(window, notice int, scale float64) image.Point {
	return image.Pt(max((window-notice)/2, 0), int(math.Round(10*scale)))
}

// renderStallNotice draws the notice as the dialogs are drawn: a panel
// with an outline and an accent mark on its left.
func renderStallNotice(face font.Face, scale float64) *image.RGBA {
	px := func(n float64) int { return int(math.Round(n * scale)) }
	mark, padX, padY := px(4), px(14), px(8)
	width := mark + 2*padX + font.MeasureString(face, stallText).Ceil()
	dst := image.NewRGBA(image.Rect(0, 0, width, 2*padY+lineHeight(face)))
	b := dst.Bounds()
	fill(dst, b, formPanel)
	outline(dst, b, 1, formBorder)
	fill(dst, image.Rect(0, 0, mark, b.Max.Y), formAccent)
	drawText(dst, face, stallText, image.Pt(mark+padX, padY+ascent(face)), formText)
	return dst
}
