package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
)

// WritePPM writes top-down RGBA pixel data as a PPM (P6) file.
func WritePPM(path string, pix []byte, w, h int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	return writePPM(f, pix, w, h)
}

// writePPM writes and closes the output, preserving both errors if needed.
func writePPM(out io.WriteCloser, pix []byte, w, h int) (err error) {
	defer func() {
		if errClose := out.Close(); errClose != nil {
			err = errors.Join(err, fmt.Errorf("close PPM: %w", errClose))
		}
	}()
	header := "P6\n" + strconv.Itoa(w) + " " + strconv.Itoa(h) + "\n255\n"
	if _, err := io.WriteString(out, header); err != nil {
		return fmt.Errorf("write PPM header: %w", err)
	}
	row := make([]byte, w*3)
	for y := range h {
		for x := range w {
			si := (y*w + x) * 4
			row[x*3] = pix[si]
			row[x*3+1] = pix[si+1]
			row[x*3+2] = pix[si+2]
		}
		if _, err := out.Write(row); err != nil {
			return fmt.Errorf("write PPM row %d: %w", y, err)
		}
	}
	return nil
}
