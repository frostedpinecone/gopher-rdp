// Only loaded by the rows.json review overlay. It needs cgo and the
// FreeRDP 3 development files (pkg-config freerdp3 winpr3). It drives
// FreeRDP's software renderer without a connection: the tile goes
// through its own bitmap decoder and the copy through its gdi_BitBlt.

package rdp

/*
#cgo pkg-config: freerdp3 winpr3
#include <string.h>
#include <freerdp/freerdp.h>
#include <freerdp/gdi/gdi.h>
#include <freerdp/gdi/bitmap.h>
#include <freerdp/graphics.h>

// rows_ref is a display and its decoded tile.
typedef struct {
	freerdp* f;
	rdpBitmap* tile;
} rows_ref;

// rows_open creates a 4x4 RGBA display and decodes the bottom-up BGR
// tile as an uncompressed cached bitmap. Without client decoding,
// gdi_init installs no update handlers, so it does not reach the cache
// that only a connection creates. The steps below are those of
// update_gdi_cache_bitmap_v2 in libfreerdp/cache/bitmap.c. On failure
// the result holds no client.
static rows_ref rows_open(const BYTE* pixels) {
	rows_ref r = { NULL, NULL };
	freerdp* f = freerdp_new();
	if (!f)
		return r;
	if (!freerdp_context_new(f)) {
		freerdp_free(f);
		return r;
	}
	rdpContext* c = f->context;
	rdpSettings* s = c->settings;
	if (freerdp_settings_set_uint32(s, FreeRDP_ThreadingFlags, THREADING_FLAGS_DISABLE_THREADS) &&
	    freerdp_settings_set_uint32(s, FreeRDP_DesktopWidth, 4) &&
	    freerdp_settings_set_uint32(s, FreeRDP_DesktopHeight, 4) &&
	    freerdp_settings_set_uint32(s, FreeRDP_ColorDepth, 24) &&
	    freerdp_settings_set_bool(s, FreeRDP_DeactivateClientDecoding, TRUE) &&
	    gdi_init(f, PIXEL_FORMAT_RGBA32)) {
		rdpBitmap* b = Bitmap_Alloc(c);
		if (b) {
			if (Bitmap_SetDimensions(b, 4, 4) &&
			    b->Decompress(c, b, pixels, 4, 4, 24, 48, FALSE, RDP_CODEC_ID_NONE) &&
			    b->New(c, b)) {
				r.f = f;
				r.tile = b;
				return r;
			}
			b->Free(c, b);
		}
		gdi_free(f);
	}
	freerdp_context_free(f);
	freerdp_free(f);
	return r;
}

// rows_draw clears the display and copies h tile rows from source Y sy
// to its top. The clip region is set as gdi_set_bounds does, and the
// copy is the gdi_BitBlt call that gdi_memblt and a solid-brush
// gdi_mem3blt make (libfreerdp/gdi/gdi.c). A negative top means no
// bounds. red receives one byte per pixel, rows from the top.
static BOOL rows_draw(freerdp* f, rdpBitmap* tile, int sy, int h, int top, int bottom, BYTE* red) {
	rdpGdi* g = f->context->gdi;
	HGDI_DC dc = g->drawing->hdc;
	dc->clip->x = 0;
	dc->clip->y = top < 0 ? 0 : top;
	dc->clip->w = top < 0 ? 0 : 4;
	dc->clip->h = top < 0 ? 0 : bottom - top + 1;
	dc->clip->null = top < 0;
	for (UINT32 y = 0; y < 4; y++)
		memset(g->primary_buffer + y * g->stride, 0, 16);
	if (!gdi_BitBlt(dc, 0, 0, 4, h, ((gdiBitmap*)tile)->hdc, 0, sy, gdi_rop3_code(0xcc), &g->palette))
		return FALSE;
	for (UINT32 y = 0; y < 4; y++)
		for (UINT32 x = 0; x < 4; x++)
			red[4 * y + x] = g->primary_buffer[y * g->stride + 4 * x];
	return TRUE;
}

// rows_close releases the tile through its class, as Bitmap_Free does,
// then the display and the client.
static void rows_close(freerdp* f, rdpBitmap* tile) {
	tile->Free(f->context, tile);
	gdi_free(f);
	freerdp_context_free(f);
	freerdp_free(f);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

// rowsReference owns a FreeRDP display and the decoded tile until close.
type rowsReference struct {
	client *C.freerdp
	tile   *C.rdpBitmap
}

// openRowsReference decodes the same raw BGR bytes as the Go decoder.
// FreeRDP copies them, so the Go array is not retained.
func openRowsReference(tile [48]byte) (*rowsReference, error) {
	ref := C.rows_open((*C.BYTE)(unsafe.Pointer(&tile[0])))
	if ref.f == nil {
		return nil, fmt.Errorf("FreeRDP %s could not decode the tile", C.GoString(C.freerdp_get_version_string()))
	}
	return &rowsReference{client: ref.f, tile: ref.tile}, nil
}

// close releases the tile, the display and the client.
func (r *rowsReference) close() {
	C.rows_close(r.client, r.tile)
}

// errRowsBlt reports that FreeRDP refused the copy.
var errRowsBlt = errors.New("FreeRDP refused the copy")

// draw starts from a black display. A negative top disables clipping.
func (r *rowsReference) draw(sy, h, top, bottom int) ([16]byte, error) {
	var red [16]byte
	if C.rows_draw(r.client, r.tile, C.int(sy), C.int(h), C.int(top), C.int(bottom), (*C.BYTE)(&red[0])) == 0 {
		return red, errRowsBlt
	}
	return red, nil
}
