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
| MS-RDPEGFX | Graphics pipeline 8.x and 10.x: surfaces, codec dispatch, frame acknowledge, cache management, AVC420/AVC444 H.264 pass-through (web viewer) |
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

## Graphics paths

The [graphics pipeline](../protocol/egfx/) handles surfaces, frame
acknowledgements, cache eviction and codec dispatch. The CLI enables
this pipeline by default. `-no-gfx` disables it. `-no-avc` disables H.264
pass-through independently.

- [RemoteFX](../protocol/rfx/) includes progressive tile caching and
  wavelet reconstruction. [ClearCodec](../protocol/clearcodec/) can
  invoke [NSCodec](../protocol/nscodec/) for subregions.
- [Bitmap decoding](../protocol/rle/) includes interleaved RLE and planar
  decoding. [ZGFX](../protocol/zgfx/) and [MPPC](../protocol/mppc/) handle
  bulk compression.
- [Drawing orders](../protocol/orders/) include DstBlt, PatBlt, ScrBlt,
  MemBlt, Mem3Blt, SaveBitmap, OpaqueRect, LineTo, Polyline, PolygonSC,
  PolygonCB, EllipseSC, EllipseCB, GlyphIndex, FastIndex and FastGlyph.
  The renderer uses ROP2 and ROP3 operations.
- [Pointer updates](../protocol/pointer/) include color and new pointer
  updates with AND and XOR masks.

## Channel implementations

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
- [ClearCodec compression in MS-RDPEGFX](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpegfx/6fa49bae-192f-4e25-888a-7cacfae303cf)
