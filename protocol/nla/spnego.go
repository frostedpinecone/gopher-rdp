package nla

import (
	"encoding/asn1"
	"errors"
	"slices"
)

// SPNEGO OIDs
var (
	oidSPNEGO  = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 2}
	oidNTLMSSP = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 10}
)

// SPNEGO NegState values
const (
	spnegoAcceptCompleted  = 0
	spnegoAcceptIncomplete = 1
	spnegoReject           = 2
)

// negTokenInit is the initial SPNEGO token containing mechanism type and token.
type negTokenInit struct {
	MechTypes []asn1.ObjectIdentifier `asn1:"explicit,tag:0"`
	MechToken []byte                  `asn1:"explicit,optional,tag:2"`
}

// negTokenResp is the SPNEGO response containing state and response token.
type negTokenResp struct {
	NegState      asn1.Enumerated       `asn1:"explicit,optional,tag:0"`
	SupportedMech asn1.ObjectIdentifier `asn1:"explicit,optional,tag:1"`
	ResponseToken []byte                `asn1:"explicit,optional,tag:2"`
	MechListMIC   []byte                `asn1:"explicit,optional,tag:3"`
}

// encodeNegTokenInit wraps an NTLM Negotiate message in SPNEGO
// NegTokenInit with GSSAPI Application[0] wrapper. It returns both the
// complete SPNEGO token and the raw DER-encoded MechTypeList (SEQUENCE
// OF MechType), which is needed later for mechListMIC computation per
// RFC 4178 Section 5.
func encodeNegTokenInit(ntlmNegotiate []byte) (spnegoToken []byte, mechTypeList []byte) {
	token := negTokenInit{
		MechTypes: []asn1.ObjectIdentifier{oidNTLMSSP},
		MechToken: ntlmNegotiate,
	}

	// Save the DER-encoded MechTypeList (SEQUENCE of OIDs) for mechListMIC.
	// Per RFC 4178 §5: "The input message is the DER encoding of the value
	// of type MechTypeList" — NOT the [0]-tagged wrapper.
	mechTypeList, _ = asn1.Marshal(token.MechTypes)

	// Encode inner NegTokenInit with context tag [0] (CHOICE NegTokenInit)
	innerBytes, _ := asn1.Marshal(token)
	taggedInner := asn1WrapExplicit(0xa0, innerBytes)

	// Build GSSAPI Application[0] wrapper:
	// Application[0] IMPLICIT SEQUENCE { OID, NegTokenInit }
	oidBytes, _ := asn1.Marshal(oidSPNEGO)
	spnegoToken = asn1WrapExplicit(0x60, slices.Concat(oidBytes, taggedInner))
	return
}

// decodeNegTokenResp parses a SPNEGO NegTokenResp and returns its state,
// its response token (the NTLM challenge in the server's first reply) and
// its mechListMIC (in the server's reply to the Authenticate message).
func decodeNegTokenResp(data []byte) (negState int, responseToken, mechListMIC []byte, err error) {
	// The server sends NegTokenResp wrapped in context tag [1]
	// or directly as a SEQUENCE. Try to unwrap.
	inner := data

	// Check for context-specific tag [1] (NegTokenResp in CHOICE)
	if len(inner) > 2 && inner[0] == 0xa1 {
		var raw asn1.RawValue
		if _, err := asn1.Unmarshal(inner, &raw); err == nil {
			inner = raw.Bytes
		}
	}

	var resp negTokenResp
	if _, err := asn1.Unmarshal(inner, &resp); err != nil {
		return 0, nil, nil, errors.New("spnego: failed to unmarshal NegTokenResp")
	}

	return int(resp.NegState), resp.ResponseToken, resp.MechListMIC, nil
}

// encodeNegTokenResp wraps an NTLM Authenticate message in SPNEGO NegTokenResp.
// Client only sends ResponseToken [2] and optional mechListMIC [3],
// no NegState (per RFC 4178).
// mechListMIC is the 16-byte NTLM MAC signature over the MechTypeList bytes
// and MUST be included when the NTLM Authenticate message contains a MIC.
func encodeNegTokenResp(ntlmAuthenticate []byte, mechListMIC []byte) []byte {
	// Manually construct: SEQUENCE { [2] OCTET STRING, [3] OCTET STRING }
	// This avoids encoding NegState (which Go's asn1 would include as zero).
	tokenOctet, _ := asn1.Marshal(asn1.RawValue{
		Class:      asn1.ClassUniversal,
		Tag:        asn1.TagOctetString,
		IsCompound: false,
		Bytes:      ntlmAuthenticate,
	})
	taggedToken := asn1WrapExplicit(0xa2, tokenOctet) // context [2]

	var seqContent []byte
	seqContent = append(seqContent, taggedToken...)

	if len(mechListMIC) > 0 {
		micOctet, _ := asn1.Marshal(asn1.RawValue{
			Class:      asn1.ClassUniversal,
			Tag:        asn1.TagOctetString,
			IsCompound: false,
			Bytes:      mechListMIC,
		})
		taggedMIC := asn1WrapExplicit(0xa3, micOctet) // context [3]
		seqContent = append(seqContent, taggedMIC...)
	}

	seq := asn1WrapExplicit(0x30, seqContent) // SEQUENCE
	return asn1WrapExplicit(0xa1, seq)        // context [1] (NegTokenResp CHOICE)
}

// asn1WrapExplicit wraps data in the one-byte ASN.1 identifier tag (class,
// constructed bit and a tag number below 31) with a definite length in
// its shortest form, as DER requires.
func asn1WrapExplicit(tag byte, data []byte) []byte {
	wrapped, _ := asn1.Marshal(asn1.RawValue{
		Class:      int(tag >> 6),
		Tag:        int(tag & 0x1f),
		IsCompound: tag&0x20 != 0,
		Bytes:      data,
	})
	return wrapped
}
