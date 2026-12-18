package sec

import (
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // G501: the auto-reconnect verifier is HMAC-MD5 (MS-RDPBCGR 5.5)
	"encoding/binary"
	"fmt"
	"math"
	"unicode/utf16"
)

// Client Info flags (MS-RDPBCGR 2.2.1.11.1.1).
const (
	InfoMouse               uint32 = 0x00000001
	InfoDisableCtrlAltDel   uint32 = 0x00000002
	InfoAutologon           uint32 = 0x00000008
	InfoUnicode             uint32 = 0x00000010
	InfoMaximizeShell       uint32 = 0x00000020
	InfoLogonNotify         uint32 = 0x00000040
	InfoCompression         uint32 = 0x00000080
	InfoEnableWinKey        uint32 = 0x00000100
	InfoCompressionTypeMask uint32 = 0x00001E00
	InfoRemoteConsoleAudio  uint32 = 0x00002000 // audio plays on server (audio-mode:1)
	InfoNoAudioPlayback     uint32 = 0x00080000 // no audio playback at all (audio-mode:2)
	InfoAudioCapture        uint32 = 0x00200000 // client supports audio input redirection
)

// ClientInfo holds the fields for the Client Info PDU.
type ClientInfo struct {
	Domain          string
	Username        string
	Password        string
	PerfFlags       uint32 // TS_EXTENDED_INFO_PACKET performanceFlags
	AudioInput      bool   // set INFO_AUDIOCAPTURE flag
	RemoteAudio     bool   // set INFO_REMOTECONSOLEAUDIO flag (audio plays on server)
	NoAudioPlayback bool   // set INFO_NOAUDIOPLAYBACK flag (no audio at all)

	// Auto-reconnect cookie (MS-RDPBCGR 2.2.4.1).
	// When set, ARC_CS_PRIVATE_PACKET is appended to TS_EXTENDED_INFO_PACKET.
	AutoReconnectCookie *AutoReconnectCookie
}

// AutoReconnectCookie holds the server-provided ARC_SC_PRIVATE_PACKET
// data needed to build the client's ARC_CS_PRIVATE_PACKET on reconnect.
type AutoReconnectCookie struct {
	LogonID      uint32
	ServerRandom [16]byte // arcRandomBits from ARC_SC_PRIVATE_PACKET
	ClientRandom [32]byte // client random used during the original connection
}

// Performance flags for TS_EXTENDED_INFO_PACKET (MS-RDPBCGR 2.2.1.11.1.1.1).
const (
	PerfDisableWallpaper      uint32 = 0x00000001
	PerfDisableFullWindowDrag uint32 = 0x00000002
	PerfDisableMenuAnimations uint32 = 0x00000004
	PerfDisableTheming        uint32 = 0x00000008
	PerfDisablePlaybackSounds uint32 = 0x00000010
	PerfDisableCursorShadow   uint32 = 0x00000020
	PerfDisableCursorSettings uint32 = 0x00000040
	PerfEnableFontSmoothing   uint32 = 0x00000080
	PerfEnableDesktopComposit uint32 = 0x00000100
)

// The client address and directory the extended packet sends, as other
// clients do, and their UTF-16 sizes with the null terminator.
const (
	clientAddress   = "0.0.0.0"
	clientDirectory = `C:\WINNT\System32\mstscax.dll`
	cbClientAddress = uint16(2 * (len(clientAddress) + 1))
	cbClientDir     = uint16(2 * (len(clientDirectory) + 1))
)

// EncodeClientInfo serializes a Client Info PDU (TS_INFO_PACKET and
// TS_EXTENDED_INFO_PACKET). It refuses a domain, user name or password
// whose UTF-16 form does not fit its 16-bit length field.
func EncodeClientInfo(info *ClientInfo) ([]byte, error) {
	strings := []struct {
		name string
		data []byte
	}{
		{"domain", encodeUTF16LE(info.Domain)},
		{"user name", encodeUTF16LE(info.Username)},
		{"password", encodeUTF16LE(info.Password)},
	}
	buf := binary.LittleEndian.AppendUint32(nil, 0) // codePage
	buf = binary.LittleEndian.AppendUint32(buf, info.flags())
	// cbDomain, cbUserName and cbPassword count the string bytes without
	// the mandatory null terminator.
	for _, field := range strings {
		n := len(field.data)
		if n > math.MaxUint16 {
			return nil, fmt.Errorf("sec: %s of %d UTF-16 bytes does not fit the Client Info PDU", field.name, n)
		}
		buf = binary.LittleEndian.AppendUint16(buf, uint16(n))
	}
	buf = append(buf, 0, 0, 0, 0) // cbAlternateShell, cbWorkingDir
	for _, field := range strings {
		buf = append(buf, field.data...)
		buf = append(buf, 0, 0)
	}
	buf = append(buf, 0, 0, 0, 0) // empty alternate shell and working directory
	return info.appendExtendedInfo(buf), nil
}

// flags returns the INFO_* flags for the Client Info PDU: automatic
// logon needs both a user name and a password.
func (info *ClientInfo) flags() uint32 {
	flags := InfoUnicode | InfoMouse | InfoDisableCtrlAltDel | InfoMaximizeShell | InfoEnableWinKey
	if info.Username != "" {
		flags |= InfoLogonNotify
		if info.Password != "" {
			flags |= InfoAutologon
		}
	}
	if info.RemoteAudio {
		flags |= InfoRemoteConsoleAudio
	}
	if info.NoAudioPlayback {
		flags |= InfoNoAudioPlayback
	}
	if info.AudioInput {
		flags |= InfoAudioCapture
	}
	return flags
}

// appendExtendedInfo appends TS_EXTENDED_INFO_PACKET: the client
// address and directory, a zero (UTC) time zone, the session ID, the
// performance flags and the auto-reconnect packet, if any.
func (info *ClientInfo) appendExtendedInfo(buf []byte) []byte {
	buf = binary.LittleEndian.AppendUint16(buf, 0x0002) // AF_INET
	buf = binary.LittleEndian.AppendUint16(buf, cbClientAddress)
	buf = append(buf, encodeUTF16LENull(clientAddress)...)
	buf = binary.LittleEndian.AppendUint16(buf, cbClientDir)
	buf = append(buf, encodeUTF16LENull(clientDirectory)...)
	buf = append(buf, make([]byte, 172)...)        // TS_TIME_ZONE_INFORMATION
	buf = binary.LittleEndian.AppendUint32(buf, 0) // clientSessionId
	buf = binary.LittleEndian.AppendUint32(buf, info.PerfFlags)
	arc := info.AutoReconnectCookie
	if arc == nil {
		return binary.LittleEndian.AppendUint16(buf, 0) // cbAutoReconnectCookie
	}
	// ARC_CS_PRIVATE_PACKET (MS-RDPBCGR 2.2.4.3), whose
	// securityVerifier is HMAC-MD5(arcRandomBits, clientRandom).
	buf = binary.LittleEndian.AppendUint16(buf, 28)
	buf = binary.LittleEndian.AppendUint32(buf, 28) // cbLen
	buf = binary.LittleEndian.AppendUint32(buf, 1)  // version
	buf = binary.LittleEndian.AppendUint32(buf, arc.LogonID)
	mac := hmac.New(md5.New, arc.ServerRandom[:])
	mac.Write(arc.ClientRandom[:])
	return mac.Sum(buf)
}

// encodeUTF16LE encodes a Go string as UTF-16LE bytes without a null
// terminator.
func encodeUTF16LE(s string) []byte {
	if s == "" {
		return nil
	}
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, len(u16)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	return buf
}

// encodeUTF16LENull encodes a Go string as UTF-16LE bytes with a null
// terminator.
func encodeUTF16LENull(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, (len(u16)+1)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	// Last 2 bytes already zero (null terminator)
	return buf
}
