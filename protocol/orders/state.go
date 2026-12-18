package orders

// GlyphIndexState retains the last GlyphIndex fields.
type GlyphIndexState struct {
	CacheID      uint8
	FlAccel      uint8
	UlCharInc    uint8
	FOpRedundant uint8
	BackColor    uint32 // 3-byte RGB packed into low 24 bits
	ForeColor    uint32
	BkLeft       int16
	BkTop        int16
	BkRight      int16
	BkBottom     int16
	OpLeft       int16
	OpTop        int16
	OpRight      int16
	OpBottom     int16
	BrushOrgX    uint8
	BrushOrgY    uint8
	BrushStyle   uint8
	BrushHatch   uint8
	BrushExtra   [7]byte
	X            int16
	Y            int16
	VarBytes     [256]byte // fixed array, no alloc
	VarLen       uint8
}

// FastIndexState retains the last FastIndex or FastGlyph fields.
type FastIndexState struct {
	CacheID   uint8
	FDrawing  uint16 // low byte=ulCharInc, high byte=flAccel
	BackColor uint32
	ForeColor uint32
	BkLeft    int16
	BkTop     int16
	BkRight   int16
	BkBottom  int16
	OpLeft    int16
	OpTop     int16
	OpRight   int16
	OpBottom  int16
	X         int16
	Y         int16
	VarBytes  [256]byte
	VarLen    uint8
}

// DstBltState retains the last DstBlt fields.
type DstBltState struct {
	Left, Top     int16
	Width, Height int16
	Rop           uint8 // ROP3 operation (high byte)
}

// PatBltState retains the last PatBlt fields.
type PatBltState struct {
	Left, Top              int16
	Width, Height          int16
	Rop                    uint8
	BackColor, ForeColor   uint32
	BrushOrgX, BrushOrgY   uint8
	BrushStyle, BrushHatch uint8
	BrushExtra             [7]byte
}

// ScrBltState retains the last ScrBlt fields.
type ScrBltState struct {
	Left, Top       int16
	Width, Height   int16
	Rop             uint8
	SrcLeft, SrcTop int16
}

// OpaqueRectState retains the last OpaqueRect fields.
type OpaqueRectState struct {
	Left, Top              int16
	Width, Height          int16
	ColorR, ColorG, ColorB uint8
}

// MemBltState retains the last MemBlt fields.
type MemBltState struct {
	CacheID         uint16
	Left, Top       int16
	Width, Height   int16
	Rop             uint8
	SrcLeft, SrcTop int16
	CacheIndex      uint16
}

// LineToState retains the last LineTo fields.
type LineToState struct {
	BackMode       uint16 // 1=TRANSPARENT, 2=OPAQUE
	StartX, StartY int16
	EndX, EndY     int16
	BackColor      uint32
	Rop2           uint8
	PenStyle       uint8
	PenWidth       uint8
	PenColor       uint32
}

// Mem3BltState retains the last Mem3Blt fields.
type Mem3BltState struct {
	CacheID              uint16
	Left, Top            int16
	Width, Height        int16
	Rop                  uint8
	SrcLeft, SrcTop      int16
	BackColor, ForeColor uint32
	BrushOrgX, BrushOrgY uint8
	BrushStyle           uint8
	BrushHatch           uint8
	BrushExtra           [7]byte
	CacheIndex           uint16
	Unknown              uint16 // retained for compatibility, never sent
}

// PolylineState retains the last Polyline fields.
type PolylineState struct {
	StartX, StartY  int16
	Rop2            uint8
	BrushCacheEntry uint16
	PenColor        uint32
	NumDeltaEntries uint8
	VarBytes        [256]byte
	VarLen          uint8
}

// EllipseSCState retains the last EllipseSC fields.
type EllipseSCState struct {
	Left, Top, Right, Bottom int16
	Rop2                     uint8
	FillMode                 uint8
	Color                    uint32
}

// PolygonSCState retains the last PolygonSC fields.
type PolygonSCState struct {
	X, Y            int16
	Rop2            uint8
	FillMode        uint8
	Color           uint32
	NumDeltaEntries uint8
	VarBytes        [256]byte
	VarLen          uint8
}

// PolygonCBState retains the last PolygonCB fields.
type PolygonCBState struct {
	X, Y                   int16
	Rop2                   uint8
	FillMode               uint8
	BackColor, ForeColor   uint32
	BrushOrgX, BrushOrgY   uint8
	BrushStyle, BrushHatch uint8
	BrushExtra             [7]byte
	NumDeltaEntries        uint8
	VarBytes               [256]byte
	VarLen                 uint8
}

// EllipseCBState retains the last EllipseCB fields.
type EllipseCBState struct {
	Left, Top, Right, Bottom int16
	Rop2                     uint8
	FillMode                 uint8
	BackColor, ForeColor     uint32
	BrushOrgX, BrushOrgY     uint8
	BrushStyle, BrushHatch   uint8
	BrushExtra               [7]byte
}

// SaveBitmapState retains the last SaveBitmap fields.
type SaveBitmapState struct {
	Offset        uint32
	Left, Top     int16
	Right, Bottom int16
	Action        uint8 // 0=save, 1=restore
}

// DecoderState holds persistent state across order decoding calls.
// Primary orders are stateful — the server only sends changed fields,
// and the last values are reused for omitted fields.
type DecoderState struct {
	LastOrderType   byte
	Bounds          Bounds
	GlyphIndex      GlyphIndexState
	FastIndex       FastIndexState
	FastGlyph       FastIndexState // same field layout as FastIndex
	DstBlt          DstBltState
	PatBlt          PatBltState
	ScrBlt          ScrBltState
	OpaqueRect      OpaqueRectState
	MemBlt          MemBltState
	Mem3Blt         Mem3BltState
	LineTo          LineToState
	Polyline        PolylineState
	PolygonSC       PolygonSCState
	PolygonCB       PolygonCBState
	EllipseSC       EllipseSCState
	EllipseCB       EllipseCBState
	SaveBitmap      SaveBitmapState
	DebugBailReason string // why DecodeOrders stopped early
}

// InitialState returns the primary order defaults for a new session.
// The first order may omit the type when it is a PatBlt.
func InitialState() DecoderState {
	return DecoderState{LastOrderType: OrderPatBlt}
}
