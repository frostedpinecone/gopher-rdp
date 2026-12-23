//go:build gui

package gui

import (
	"fmt"
	"image/color"
	"os"
	"strings"
	"testing"
)

// TestWebDialogColors checks that the browser pages' dialogs have the
// colours of the desktop viewer's.
func TestWebDialogColors(t *testing.T) {
	css, err := os.ReadFile("../web/dialog.css")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]color.RGBA{
		"background": formBackground,
		"panel":      formPanel,
		"field":      formField,
		"border":     formBorder,
		"text":       formText,
		"muted":      formMuted,
		"accent":     formAccent,
		"error":      formError,
		"selection":  formSelection,
	} {
		if want := fmt.Sprintf("--%s: #%02x%02x%02x;", name, c.R, c.G, c.B); !strings.Contains(string(css), want) {
			t.Errorf("dialog.css has no %q", want)
		}
	}
}
