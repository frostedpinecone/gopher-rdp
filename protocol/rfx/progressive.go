package rfx

import (
	"log/slog"
	"runtime"
	"sync"
)

// tilePixelPool reuses 64x64 RGBA buffers for decoded tiles.
// Tiles are returned to the pool after EGFX blits them to the surface.
var tilePixelPool = sync.Pool{
	New: func() any {
		b := make([]byte, tileSize*tileSize*4)
		return &b
	},
}

// GetTileBuffer returns a 64x64 RGBA pixel buffer from the pool.
func GetTileBuffer() []byte {
	b, ok := tilePixelPool.Get().(*[]byte)
	if !ok {
		// The pool only holds tile buffers; New makes one when it is empty.
		return make([]byte, tileSize*tileSize*4)
	}
	return *b
}

// ReleaseTileBuffer returns a tile pixel buffer to the pool.
func ReleaseTileBuffer(b []byte) {
	if cap(b) >= tileSize*tileSize*4 {
		b = b[:tileSize*tileSize*4]
		tilePixelPool.Put(&b)
	}
}

// levelTrace is a custom slog level for verbose per-tile diagnostics.
const levelTrace = slog.LevelDebug - 4

// Region holds destination rectangles and decoded progressive tiles.
type Region struct {
	Rects [][4]uint16 // left, top, right, bottom (converted from x,y,width,height)
	Tiles []DecodedTile
}

// DecodedTile is a fully decoded tile with RGBA pixel data.
type DecodedTile struct {
	X, Y int    // pixel position (tileIdx * 64)
	Data []byte // 64x64 RGBA pixels (top-down, 64*64*4 = 16384 bytes)
}

// tileWorkBuf keeps the destructive wavelet transform off cached data.
type tileWorkBuf struct {
	coeffs [3][tileSize * tileSize]int16
	dwtTmp [3 * tileSize * tileSize]int16
}

// Decoder stores the progressive tile history for each graphics surface.
// Call Decode serially. Independent tiles within a region can run in parallel.
type Decoder struct {
	log      *slog.Logger
	contexts map[uint32]contextState
	pool     []tileWorkBuf
}

// contextState maps tile coordinates to the previous reconstruction.
type contextState map[[2]int]*tileCoeffs

// tileCoeffs keeps the reconstruction and a separate display copy.
type tileCoeffs struct {
	components  [3]component
	extrapolate bool
	pixels      []byte
}

// component preserves the signs of the last transmitted coefficients
// separately from the accumulated values that upgrades refine.
type component struct {
	values [tileSize * tileSize]int16
	signs  [tileSize * tileSize]int16
	bitPos [10]uint8
}

// NewDecoder creates a progressive decoder with per-worker scratch space.
func NewDecoder(log *slog.Logger) *Decoder {
	return &Decoder{
		log:      log,
		contexts: make(map[uint32]contextState),
		pool:     make([]tileWorkBuf, min(runtime.GOMAXPROCS(0), 16)),
	}
}

// ClearContext discards all tiles for the deleted surface.
func (d *Decoder) ClearContext(id uint32) {
	delete(d.contexts, id)
}

// ClearAllContexts discards every surface's tile history.
func (d *Decoder) ClearAllContexts() {
	clear(d.contexts)
}

// GetCachedTiles returns tiles overlapping the given rectangle. The
// returned bytes belong to the decoder. Never modify or release them.
func (d *Decoder) GetCachedTiles(contextID uint32, left, top, right, bottom int) []DecodedTile {
	ctx := d.contexts[contextID]
	if ctx == nil {
		return nil
	}
	tileLeft := left / 64
	tileTop := top / 64
	tileRight := (right + 63) / 64
	tileBottom := (bottom + 63) / 64

	var result []DecodedTile
	for yIdx := tileTop; yIdx < tileBottom; yIdx++ {
		for xIdx := tileLeft; xIdx < tileRight; xIdx++ {
			tc := ctx[[2]int{xIdx, yIdx}]
			if tc != nil && tc.pixels != nil {
				result = append(result, DecodedTile{
					X:    xIdx * 64,
					Y:    yIdx * 64,
					Data: tc.pixels,
				})
			}
		}
	}
	return result
}

// Decode validates one progressive message and decodes its regions in
// order. Call [ReleaseTileBuffer] after displaying each returned tile.
func (d *Decoder) Decode(data []byte, contextID uint32) ([]Region, error) {
	parsed, err := parseRegions(data)
	if err != nil || len(parsed) == 0 {
		return nil, err
	}
	ctx := d.contexts[contextID]
	if ctx == nil {
		ctx = make(contextState)
		d.contexts[contextID] = ctx
	}
	regions := make([]Region, len(parsed))
	for i := range parsed {
		r := &parsed[i]
		repeated := d.bindTiles(ctx, r)
		regions[i] = Region{Rects: r.rects, Tiles: d.decodeTiles(r, repeated)}
		d.log.Debug("region decoded", "ctx", contextID, "extrapolate", r.extrapolate,
			"rects", len(r.rects), "tiles", len(r.tiles), "quants", len(r.quants), "progQuants", len(r.progressive))
	}
	return regions, nil
}

// bindTiles assigns history in wire order and drops upgrades without a
// base. Return true when two jobs would write the same coefficient buffer.
func (d *Decoder) bindTiles(ctx contextState, r *regionData) bool {
	seen := make(map[[2]int]bool, len(r.tiles))
	repeated := false
	jobs := r.tiles[:0]
	for _, job := range r.tiles {
		tc := ctx[job.key]
		if tc == nil {
			if job.kind == blockTileUpgr {
				d.log.Warn("upgrade tile has no base", "xIdx", job.key[0], "yIdx", job.key[1])
				continue
			}
			tc = &tileCoeffs{}
			ctx[job.key] = tc
		}
		repeated = repeated || seen[job.key]
		seen[job.key] = true
		job.tc = tc
		jobs = append(jobs, job)
	}
	r.tiles = jobs
	return repeated
}

// decodeTiles preserves wire order for dependent updates. Parallel
// workers only modify distinct tiles and their own output slots.
func (d *Decoder) decodeTiles(r *regionData, repeated bool) []DecodedTile {
	out := make([]DecodedTile, len(r.tiles))
	if repeated || len(r.tiles) < 4 || len(d.pool) == 1 {
		for i := range r.tiles {
			out[i] = d.decodeTile(&d.pool[0], r, &r.tiles[i])
		}
		return out
	}
	workers := min(len(d.pool), len(r.tiles))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(r.tiles); i += workers {
				out[i] = d.decodeTile(&d.pool[worker], r, &r.tiles[i])
			}
		})
	}
	wg.Wait()
	return out
}
