//go:build (linux || darwin) && (amd64 || arm64)

package h264

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// openH264Names returns the library's file names, newest first. A major
// interface version is part of the name, except on a development system.
func openH264Names() []string {
	if runtime.GOOS == "darwin" {
		return []string{"libopenh264.dylib", "/opt/homebrew/lib/libopenh264.dylib", "/usr/local/lib/libopenh264.dylib"}
	}
	return []string{"libopenh264.so.8", "libopenh264.so.7", "libopenh264.so"}
}

// openH264 holds the library's exported functions.
type openH264 struct {
	create  func(dec **openH264Object) int
	destroy func(dec *openH264Object)
	version func(v *[4]uint32)
}

// openH264Object is a decoder as the library's C interface has it: an
// object that starts with a pointer to its table of functions.
type openH264Object struct {
	table *[10]uintptr
}

// Indexes in the function table (ISVCDecoderVtbl in codec_api.h).
const (
	slotInitialize    = 0
	slotUninitialize  = 1
	slotDecodeNoDelay = 3
	slotFlush         = 5
	slotSetOption     = 8
)

// Values from codec_app_def.h.
const (
	optionTraceLevel = 9    // DECODER_OPTION_TRACE_LEVEL
	allLayers        = 0xff // decode the highest quality layer
)

// openH264Params is SDecodingParam. The blank fields stay zero, which
// turns error concealment off, so that a damaged picture is an error, and
// expects plain AVC.
type openH264Params struct {
	_     *byte  // pFileNameRestructed
	_     uint32 // uiCpuLoad
	layer uint8
	_     int32  // eEcActiveIdc
	_     bool   // bParseOnly
	_     uint32 // sVideoProperty.size
	_     int32  // sVideoProperty.eVideoBsType
}

// openH264Info is SBufferInfo with room for later versions to add to it.
type openH264Info struct {
	ready             int32     // 1 when a picture came out
	_                 [2]uint64 // input and output timestamps
	width, height     int32
	_                 int32 // iFormat, always planar 4:2:0
	yStride, uvStride int32
	_                 [16]uint64
}

// loadOpenH264 loads the library and checks its version.
func loadOpenH264() (Decoder, error) {
	var lib uintptr
	var errs error
	for _, name := range openH264Names() {
		var err error
		if lib, err = purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL); err == nil {
			break
		}
		errs = errors.Join(errs, err)
	}
	if lib == 0 {
		return Decoder{}, errs
	}
	var api openH264
	for _, f := range []struct {
		fn   any
		name string
	}{
		{&api.create, "WelsCreateDecoder"}, {&api.destroy, "WelsDestroyDecoder"}, {&api.version, "WelsGetCodecVersionEx"},
	} {
		sym, err := purego.Dlsym(lib, f.name)
		if err != nil {
			return Decoder{}, err
		}
		purego.RegisterFunc(f.fn, sym)
	}
	var v [4]uint32
	api.version(&v)
	if v[0] != 2 {
		return Decoder{}, fmt.Errorf("version %d.%d.%d is not supported, only 2.x", v[0], v[1], v[2])
	}
	return Decoder{Name: fmt.Sprintf("OpenH264 %d.%d.%d", v[0], v[1], v[2]), New: api.open}, nil
}

// openH264Decoder decodes one stream.
type openH264Decoder struct {
	api    *openH264
	obj    *openH264Object
	decode func(obj *openH264Object, src *byte, size int32, planes *[3]*byte, info *openH264Info) int32
	flush  func(obj *openH264Object, planes *[3]*byte, info *openH264Info) int32
	uninit func(obj *openH264Object) int
	planes [3]*byte // the last picture, in the library's memory
	info   openH264Info
	pic    egfx.H264Picture
}

// open starts a decoder.
func (api *openH264) open() (egfx.H264Decoder, error) {
	d := &openH264Decoder{api: api}
	if rc := api.create(&d.obj); rc != 0 || d.obj == nil {
		return nil, fmt.Errorf("OpenH264 created no decoder: %d", rc)
	}
	var initialize func(obj *openH264Object, params *openH264Params) int
	var setOption func(obj *openH264Object, option int32, value *int32) int
	purego.RegisterFunc(&initialize, d.obj.table[slotInitialize])
	purego.RegisterFunc(&setOption, d.obj.table[slotSetOption])
	purego.RegisterFunc(&d.decode, d.obj.table[slotDecodeNoDelay])
	purego.RegisterFunc(&d.flush, d.obj.table[slotFlush])
	purego.RegisterFunc(&d.uninit, d.obj.table[slotUninitialize])
	// The library writes to stderr by default. Decode returns its errors.
	var quiet int32
	setOption(d.obj, optionTraceLevel, &quiet)
	if rc := initialize(d.obj, &openH264Params{layer: allLayers}); rc != 0 {
		api.destroy(d.obj)
		return nil, fmt.Errorf("OpenH264 refused its settings: %d", rc)
	}
	return d, nil
}

// Decode implements [egfx.H264Decoder].
func (d *openH264Decoder) Decode(nal []byte) (*egfx.H264Picture, error) {
	if d.obj == nil {
		return nil, errors.New("OpenH264 decoder is closed")
	}
	size := int32(min(len(nal), 1<<30))
	if size == 0 {
		return nil, egfx.ErrNoPicture
	}
	d.planes, d.info = [3]*byte{}, openH264Info{}
	if state := d.decode(d.obj, &nal[0], size, &d.planes, &d.info); state != 0 {
		return nil, fmt.Errorf("OpenH264 decoding state %#x", state)
	}
	if d.info.ready != 1 {
		// In the Main and High profiles the library holds a picture back,
		// as a later one could come before it. A server sends none out of
		// order, so take the picture now.
		if state := d.flush(d.obj, &d.planes, &d.info); state != 0 {
			return nil, fmt.Errorf("OpenH264 flush state %#x", state)
		}
	}
	if d.info.ready != 1 || d.planes[0] == nil || d.planes[1] == nil || d.planes[2] == nil {
		return nil, egfx.ErrNoPicture
	}
	w, h := int(d.info.width), int(d.info.height)
	yStride, uvStride := int(d.info.yStride), int(d.info.uvStride)
	cw, ch := (w+1)/2, (h+1)/2
	if w <= 0 || h <= 0 || yStride < w || uvStride < cw {
		return nil, fmt.Errorf("OpenH264 gave a picture of %dx%d with rows of %d and %d bytes", w, h, yStride, uvStride)
	}
	d.pic = egfx.H264Picture{
		Width: w, Height: h, YStride: yStride, UVStride: uvStride,
		Y: unsafe.Slice(d.planes[0], yStride*(h-1)+w),
		U: unsafe.Slice(d.planes[1], uvStride*(ch-1)+cw),
		V: unsafe.Slice(d.planes[2], uvStride*(ch-1)+cw),
	}
	return &d.pic, nil
}

// Close implements [egfx.H264Decoder].
func (d *openH264Decoder) Close() {
	if d.obj == nil {
		return
	}
	d.uninit(d.obj)
	d.api.destroy(d.obj)
	d.obj, d.pic = nil, egfx.H264Picture{}
}
