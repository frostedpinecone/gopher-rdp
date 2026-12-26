# Protocol coverage

Use this map to find the code behind a negotiated feature. It describes
implemented paths. Actual use depends on the capabilities negotiated with
the server and viewer. See [compatibility](compatibility.md) for user-facing
requirements and [architecture](architecture.md) for the session flow.

## Specifications

| Specification | Coverage |
|---------------|----------|
| MS-RDPBCGR | Core protocol: X.224, MCS/GCC, licensing, capabilities, fast-path, slow-path, auto-reconnect |
| MS-RDPEGDI | 16 primary drawing orders, bitmap caches, glyph caches |
| MS-RDPEGFX | Graphics pipeline 8.x and 10.x: surfaces, codec dispatch, frame acknowledge, cache management, AVC420/AVC444 H.264, passed to the browser or decoded for the desktop viewer |
| MS-RDPRFX | RemoteFX Progressive codec: RLGR, DWT, ICT, tile caching, coefficient diff |
| MS-RDPNSC | NSCodec: YCoCg transform, per-plane RLE |
| MS-RDPEGFX (ClearCodec) | Residuals, bands, subcodecs and vertical bar caching |
| MS-RDPECLIP | Clipboard virtual channel: text and bitmap formats, long format names, capability negotiation |
| MS-RDPSND | Audio output virtual channel (`AUDIO_PLAYBACK_DVC`): PCM, MS-ADPCM and IMA ADPCM negotiation, decoded to 16-bit PCM |
| MS-RDPEAI | Audio input virtual channel: microphone capture, format negotiation, ADPCM encoding |
| MS-RDPEFS | File system virtual channel: drive redirection, file I/O, directory enumeration |
| MS-RDPEPC | Printer redirection: job capture and IPP submission |
| MS-RDPESP | Serial and parallel port redirection |
| MS-RDPESC | Smartcard redirection through pcsc-lite or WinSCard |
| MS-RDPEUSB | USB device redirection: raw URB forwarding over DRDYNVC (control, bulk, interrupt), PnP hotplug with class filtering |
| MS-RDPECAM | Webcam redirection: browser H.264 capture via WebCodecs, streamed as virtual camera device |
| MS-RDPEDISP | Display control virtual channel: dynamic resize |
| MS-RDPEDYC | Dynamic virtual channel transport: multiplexing, reassembly |
| MS-RDPELE | Licensing: server license negotiation |

## Transport and security

[TPKT](../protocol/tpkt/) and [X.224](../protocol/x224/) frame and negotiate
the transport. [MCS and GCC](../protocol/mcs/) set up channels.
[CredSSP and NTLM](../protocol/nla/) implement the NLA path. The client
also has a [legacy RDP security path](../protocol/sec/). Review
[server identity](security.md#server-identity) when deciding whether
the negotiated behavior fits your application.

The client advertises `INPUT_FLAG_FASTPATH_INPUT`,
`INPUT_FLAG_FASTPATH_INPUT2` and `INPUT_FLAG_UNICODE` in its
[input capabilities](../protocol/caps/caps.go). When the server advertises
either fast-path input flag, [client input](../input.go) sends keyboard,
Unicode, lock-key, mouse, extended mouse and wheel events as
[Fast-Path Input Event PDUs](../protocol/fastpath/input.go) (encrypted
in-place with [EncryptFastPathInPlace](../protocol/sec/crypto.go) under
Standard RDP Security). Otherwise it falls back to slow-path Share Data
Input PDUs; connection finalization's initial Synchronize always stays
slow-path, and so does Pause, whose 0xE1 prefix xrdp 0.10.1 and 0.10.4
drop from fast-path input, which makes it Ctrl+Break.

## Graphics paths

The [graphics pipeline](../protocol/egfx/) handles surfaces, frame
acknowledgements, cache eviction and codec dispatch. The CLI enables
this pipeline by default. `-no-gfx` disables it. `-no-avc` disables H.264
pass-through independently.

- [Surface copies](../protocol/egfx/surface.go) use the original pixels for
  every destination, even when the first copy overlaps the source.
  [Uncompressed bitmaps](../protocol/egfx/wire.go) convert from BGRX to
  RGBA as the handler writes each surface row.
  [H.264 updates](../protocol/egfx/avc.go) for the browser carry their own
  copy of the encoded data so the handler can reuse the receive buffer
  before EndFrame.
  The [page](../display/web/index.html) replaces the start codes with lengths
  and describes the stream from the key pictures' parameter sets, the only
  form that WebKitGTK 2.54.5 decodes. It gives AVC420 pictures and both
  pictures of an AVC444 update to one decoder, since each can refer to any
  earlier one. It shows only the first of the two, which has half the
  colour resolution. WebGL copies the changed regions from the decoded picture
  to the desktop's texture, so that no pixels leave the graphics card.
- A new receiver of the picture, such as a second browser tab, cannot join
  H.264 halfway. The client then [repeats its offer](../protocol/egfx/restart.go):
  without H.264 until a frame has come, then with it. KRDP 6.8.4 starts over
  and begins H.264 with a key picture. FreeRDP 3.33.1's shadow server goes on
  with its old stream, so the client leaves H.264 off there.
- With a [decoder](../protocol/egfx/h264.go), H.264 is drawn onto the surface
  like the other codecs. [display/h264](../display/h264/h264.go) finds one for
  the desktop viewer.
- [RemoteFX](../protocol/rfx/progressive.go) checks the
  [region and tile lengths](../protocol/rfx/region.go) before changing
  cached tiles. Updates to the same tile run in order. Each
  [refinement](../protocol/rfx/upgrade.go) of a nonzero detail coefficient
  uses the transmitted sign, which can differ from the sign of the total.
- [ClearCodec](../protocol/clearcodec/) can invoke
  [NSCodec](../protocol/nscodec/) for subregions.
- [MPPC](../protocol/mppc/) expands RDP 4.0 and 5.0 compressed payloads
  on the slow and fast paths. The [client](../receive.go) does not request
  session compression. If a server uses it, both paths share one history.
  For compressed Share Data, the wire and expanded lengths include
  both headers (18 bytes). A length mismatch, unsupported compression
  (including RDP 6.0 and 6.1) or failed decode suspends compressed updates
  until a packet carries `PACKET_FLUSHED`. Raw updates can still draw and
  carry that flush. Losing a fast-path fragment drops the pending update.
- [ZGFX](../protocol/zgfx/) expands single and multipart RDP 8.0 messages
  before the [graphics handler](../protocol/egfx/egfx.go) reads individual
  graphics commands. Each segment must identify package 4. After a decode
  error, the handler ignores further messages on that channel. Reconnect
  if the server does not open a new graphics channel. Direct decoder
  callers must discard partial output and call `Reset` only when the
  sender also starts a fresh stream. Both decoders use the
  [bulk compression helpers](../protocol/internal/bulk/) to read match
  lengths and copy overlapping runs.
- [Bitmap decoding](../protocol/rle/) handles interleaved RLE for 8-, 15-,
  16- and 24-bit updates. The 32-bit planar decoder supports RGB and YCoCg
  and preserves the row order supplied by each graphics path.
- [Bitmap updates](../bitmap.go) deliver bottom-up rows. Uncompressed rows
  are packed or padded to a multiple of four bytes; a rectangle whose
  length fits neither is dropped. A destination smaller than its bitmap
  shows the bitmap's top-left part, as FreeRDP's client does. The
  [framebuffer](../framebuffer.go) keeps each pixel in place when a
  rectangle extends past the screen's edge.
- [Surface commands](../surface.go) (`Set Surface Bits` and
  `Stream Surface Bits`) skip the optional 24-byte extended bitmap header
  when `EX_COMPRESSED_BITMAP_HEADER_PRESENT` is set, convert uncompressed
  rows according to their declared color depth (converting 32-bit wire
  BGRX to opaque RGBA), and deliver opaque RGBA for NSCodec payloads.
- [Drawing orders](../protocol/orders/) include DstBlt, PatBlt, ScrBlt,
  MemBlt, Mem3Blt, SaveBitmap, OpaqueRect, LineTo, Polyline, PolygonSC,
  PolygonCB, EllipseSC, EllipseCB, GlyphIndex, FastIndex and FastGlyph.
  The renderer uses ROP2 and ROP3 operations.
- Start the [order decoder](../protocol/orders/decode.go) with
  [`orders.InitialState()`](../protocol/orders/state.go) for each new
  session or reactivation. The first implicit type is PatBlt. Keep the
  state across batches so omitted fields and relative coordinates use
  the last complete values. A truncated order stops the batch. The
  decoder skips frame markers and switches to the main screen. Other
  alternate orders, including offscreen targets, stop the batch.
- The [bitmap cache](../protocol/orders/bitmapcache.go) keeps bottom-up
  RGBA rows for MemBlt and Mem3Blt. Revision 2 dimensions, lengths and
  indices use variable-width fields. Indexed bitmaps and
  [brushes](../protocol/orders/brushcache.go) use the session palette.
  The [glyph cache](../protocol/orders/cache.go) checks the indices and
  padded bitmaps of a whole order before replacing entries.
- The [text renderer](../protocol/orders/render.go) draws into a reusable
  RGBA tile or directly onto the framebuffer. FastGlyph carries a single
  cache index or a complete Revision 2 glyph with variable-width fields.
  Both paths use the same clipping and text placement rules.
- [Polylines and polygons](../protocol/orders/draw.go) share a packed
  point list. Its first bytes identify omitted coordinates. The order
  decoder has already consumed the list length.
- The client's [raster operations](../raster.go) for DstBlt, PatBlt,
  ScrBlt, MemBlt and Mem3Blt share one path. Each order is clipped to
  its source, the screen and its inclusive bounds before any pixel is
  read. Destination pixels whose source lies off the screen or outside
  the cached bitmap keep their color, and ScrBlt reads its whole source
  first, so source and destination may overlap. A pattern brush keeps
  its bottom row in BrushHatch and the rows above it in BrushExtra,
  penultimate row first. Set brush bits use the background color.
- [Pointer updates](../protocol/pointer/) include color and new pointer
  updates with AND and XOR masks.

## Channel implementations

The [client](../vchannel.go) joins the chunks of a static virtual channel
message up to the total length its first chunk declares and drops a
message that grows past it. Unfinished messages may declare up to
64 MiB each and 256 MiB together. Fragmented fast-path updates stop at
64 MiB.

| Area | Packages |
| --- | --- |
| Dynamic channel multiplexing and resizing | [dvc](../protocol/dvc/) and [disp](../protocol/disp/) |
| Clipboard | [cliprdr](../protocol/cliprdr/) |
| Audio output and input | [rdpsnd](../protocol/rdpsnd/) and [audin](../protocol/audin/) |
| Drives, printers, ports and smartcards | [rdpdr](../protocol/rdpdr/) |
| Browser camera and raw USB | [rdpecam](../protocol/rdpecam/) and [urbdrc](../protocol/urbdrc/) |

## Resources

- [Microsoft Windows protocol specifications](https://learn.microsoft.com/en-us/openspecs/windows_protocols/)
- [MS-RDPBCGR core RDP specification](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/)
- [MPPC history and compression flags](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/18a7c190-a540-43b3-bb55-98846dd5d16d)
- [Share Data packet lengths](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/4b5d4c0d-a657-41e9-9c69-d58632f46d31)
- [RDP 8.0 segment header](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegfx/bfb13bde-5315-4e08-ba8c-3cb30e9571d8)
- [RDP 8.0 bulk compression limits](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegfx/2681e919-443d-4689-a1c6-9af4bfcc1d5a)
- [Primary order state, flags and bounds](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/23f766d4-8343-4e6b-8281-071ddccc0272)
- [GlyphIndex field widths](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/8e906465-a1da-4d06-91db-54beb7827381)
- [FastIndex rectangle and origin flags](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/ac55f919-acb9-43c1-a3ec-33802929f9f7)
- [FastGlyph cache references and inline data](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/839e963c-e24a-42ad-b4bd-eb108340629c)
- [Revision 2 glyph geometry and padding](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/7facfe55-7db1-4a47-a38e-bc223cce5dc4)
- [Delta-encoded points](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/6c7b2a52-103c-4a7d-a2a9-997416d4a475)
- [Cache Bitmap Revision 1](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/c9365b32-0be5-47c9-af1a-feba2ea1ee9f)
- [Cache Bitmap Revision 2](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/3c76f8fb-fcaa-4ca6-9d2e-3f449bdbed40)
- [Bitmap row order and alignment](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/84a3d4d2-5523-4e49-9a48-33952c559485)
- [PatBlt brush fields](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/bd4bf5e7-b988-45f9-8201-3b22cc9aeeb8)
- [Cache Brush formats](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/9e7027c4-d989-4cb0-9674-e2e36c95ebdd)
- [Planar bitmap format](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegdi/9b422f69-8e05-4c6d-b6fb-fa02ef75a8f2)
- [Progressive RemoteFX regions](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegfx/ffa9dcfc-610c-4cc5-86ba-d9435cfb37aa)
- [Simple tile flags and stream lengths](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegfx/b83031ab-5df6-478c-90b3-32c3ba0fc0b4)
- [ClearCodec compression in MS-RDPEGFX](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegfx/6fa49bae-192f-4e25-888a-7cacfae303cf)
