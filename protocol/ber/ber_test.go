package ber

import (
	"bytes"
	"io"
	"math"
	"strconv"
	"testing"
)

// TestWriteTagShort checks single-byte tags across classes.
func TestWriteTagShort(t *testing.T) {
	tests := []struct {
		name        string
		class       byte
		constructed byte
		tag         int
		want        []byte
	}{
		{"Universal Integer", ClassUniversal, Primitive, TagInteger, []byte{0x02}},
		{"Universal OctetString", ClassUniversal, Primitive, TagOctetString, []byte{0x04}},
		{"Universal Sequence", ClassUniversal, Constructed, TagSequence, []byte{0x30}},
		{"Context 0 Primitive", ClassContext, Primitive, 0, []byte{0x80}},
		{"Context 1 Constructed", ClassContext, Constructed, 1, []byte{0xA1}},
		{"Application 3 Constructed", ClassApplication, Constructed, 3, []byte{0x63}},
		{"Boolean", ClassUniversal, Primitive, TagBoolean, []byte{0x01}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := WriteTag(&buf, tt.class, tt.constructed, tt.tag); err != nil {
				t.Fatalf("WriteTag error: %v", err)
			}
			if !bytes.Equal(buf.Bytes(), tt.want) {
				t.Errorf("got %X, want %X", buf.Bytes(), tt.want)
			}
		})
	}
}

// TestWriteTagLong checks application tags and continuation bits.
func TestWriteTagLong(t *testing.T) {
	tests := []struct {
		name string
		tag  int
		want []byte
	}{
		{"Tag 31", 31, []byte{0x7F, 0x1F}},         // Application Constructed, long form
		{"Tag 101", 101, []byte{0x7F, 0x65}},       // Application 101 (MCS Connect Initial)
		{"Tag 102", 102, []byte{0x7F, 0x66}},       // Application 102 (MCS Connect Response)
		{"Tag 128", 128, []byte{0x7F, 0x81, 0x00}}, // Needs 2 base-128 bytes
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := WriteTag(&buf, ClassApplication, Constructed, tt.tag); err != nil {
				t.Fatalf("WriteTag error: %v", err)
			}
			if !bytes.Equal(buf.Bytes(), tt.want) {
				t.Errorf("got %X, want %X", buf.Bytes(), tt.want)
			}
		})
	}
}

// TestWriteLength checks both forms at byte boundaries.
func TestWriteLength(t *testing.T) {
	tests := []struct {
		name   string
		length int
		want   []byte
	}{
		{"Zero", 0, []byte{0x00}},
		{"Short 1", 1, []byte{0x01}},
		{"Short 127", 127, []byte{0x7F}},
		{"Long 128", 128, []byte{0x81, 0x80}},
		{"Long 255", 255, []byte{0x81, 0xFF}},
		{"Long 256", 256, []byte{0x82, 0x01, 0x00}},
		{"Long 65535", 65535, []byte{0x82, 0xFF, 0xFF}},
		{"Long 65536", 65536, []byte{0x83, 0x01, 0x00, 0x00}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := WriteLength(&buf, tt.length); err != nil {
				t.Fatalf("WriteLength error: %v", err)
			}
			if !bytes.Equal(buf.Bytes(), tt.want) {
				t.Errorf("got %X, want %X", buf.Bytes(), tt.want)
			}
		})
	}
}

// TestReadLength decodes known short and long forms.
func TestReadLength(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want int
	}{
		{"Zero", []byte{0x00}, 0},
		{"Short 1", []byte{0x01}, 1},
		{"Short 127", []byte{0x7F}, 127},
		{"Long 128", []byte{0x81, 0x80}, 128},
		{"Long 255", []byte{0x81, 0xFF}, 255},
		{"Long 256", []byte{0x82, 0x01, 0x00}, 256},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := bytes.NewReader(tt.data)
			got, err := ReadLength(r)
			if err != nil {
				t.Fatalf("ReadLength error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}

// TestWriteReadLengthRoundTrip covers changes in length width.
func TestWriteReadLengthRoundTrip(t *testing.T) {
	lengths := []int{0, 1, 50, 127, 128, 255, 256, 1000, 65535}
	for _, l := range lengths {
		var buf bytes.Buffer
		if err := WriteLength(&buf, l); err != nil {
			t.Fatalf("WriteLength(%d) error: %v", l, err)
		}
		got, err := ReadLength(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("ReadLength for %d error: %v", l, err)
		}
		if got != l {
			t.Errorf("round-trip %d: got %d", l, got)
		}
	}
}

// TestWriteReadIntegerRoundTrip covers signed values and limits.
func TestWriteReadIntegerRoundTrip(t *testing.T) {
	values := []int{0, 1, 127, 128, 255, 256, 65535, 100000, -1, -128, -129, math.MinInt, math.MaxInt}
	for _, v := range values {
		var buf bytes.Buffer
		if err := WriteInteger(&buf, v); err != nil {
			t.Fatalf("WriteInteger(%d) error: %v", v, err)
		}
		got, err := ReadInteger(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("ReadInteger for %d error: %v", v, err)
		}
		if got != v {
			t.Errorf("round-trip %d: got %d", v, got)
		}
	}
}

// TestWriteIntegerEncoding checks minimal two's complement values.
func TestWriteIntegerEncoding(t *testing.T) {
	tests := []struct {
		name  string
		value int
		want  []byte
	}{
		{"Zero", 0, []byte{0x02, 0x01, 0x00}},
		{"One", 1, []byte{0x02, 0x01, 0x01}},
		{"127", 127, []byte{0x02, 0x01, 0x7F}},
		{"128", 128, []byte{0x02, 0x02, 0x00, 0x80}}, // needs leading zero
		{"256", 256, []byte{0x02, 0x02, 0x01, 0x00}},
		{"-128", -128, []byte{0x02, 0x01, 0x80}},
		{"-129", -129, []byte{0x02, 0x02, 0xff, 0x7f}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := WriteInteger(&buf, tt.value); err != nil {
				t.Fatalf("WriteInteger error: %v", err)
			}
			if !bytes.Equal(buf.Bytes(), tt.want) {
				t.Errorf("got %X, want %X", buf.Bytes(), tt.want)
			}
		})
	}
}

// TestWriteOctetString checks the tag, length and payload.
func TestWriteOctetString(t *testing.T) {
	data := []byte{0x01, 0x02, 0x03}
	var buf bytes.Buffer
	if err := WriteOctetString(&buf, data); err != nil {
		t.Fatalf("WriteOctetString error: %v", err)
	}
	want := []byte{0x04, 0x03, 0x01, 0x02, 0x03}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("got %X, want %X", buf.Bytes(), want)
	}
}

// TestWriteOctetStringEmpty checks the zero-length form.
func TestWriteOctetStringEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteOctetString(&buf, []byte{}); err != nil {
		t.Fatalf("WriteOctetString error: %v", err)
	}
	want := []byte{0x04, 0x00}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("got %X, want %X", buf.Bytes(), want)
	}
}

// TestWriteBoolean checks the wire values for both states.
func TestWriteBoolean(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteBoolean(&buf, true); err != nil {
		t.Fatalf("WriteBoolean(true) error: %v", err)
	}
	want := []byte{0x01, 0x01, 0xFF}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("true: got %X, want %X", buf.Bytes(), want)
	}

	buf.Reset()
	if err := WriteBoolean(&buf, false); err != nil {
		t.Fatalf("WriteBoolean(false) error: %v", err)
	}
	want = []byte{0x01, 0x01, 0x00}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("false: got %X, want %X", buf.Bytes(), want)
	}
}

// TestReadTag checks class, construction and number.
func TestReadTag(t *testing.T) {
	tests := []struct {
		name       string
		data       []byte
		wantClass  byte
		wantConstr bool
		wantTag    int
	}{
		{"Integer", []byte{0x02}, ClassUniversal, false, TagInteger},
		{"Sequence", []byte{0x30}, ClassUniversal, true, TagSequence},
		{"Application 101", []byte{0x7F, 0x65}, ClassApplication, true, 101},
		{"Context 0", []byte{0x80}, ClassContext, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := bytes.NewReader(tt.data)
			class, constr, tag, err := ReadTag(r)
			if err != nil {
				t.Fatalf("ReadTag error: %v", err)
			}
			if class != tt.wantClass {
				t.Errorf("class: got 0x%02X, want 0x%02X", class, tt.wantClass)
			}
			if constr != tt.wantConstr {
				t.Errorf("constructed: got %v, want %v", constr, tt.wantConstr)
			}
			if tag != tt.wantTag {
				t.Errorf("tag: got %d, want %d", tag, tt.wantTag)
			}
		})
	}
}

// TestWriteReadTagRoundTrip covers short and long tag numbers.
func TestWriteReadTagRoundTrip(t *testing.T) {
	cases := []struct {
		class       byte
		constructed byte
		tag         int
	}{
		{ClassUniversal, Primitive, TagInteger},
		{ClassUniversal, Constructed, TagSequence},
		{ClassApplication, Constructed, 101},
		{ClassApplication, Constructed, 102},
		{ClassContext, Primitive, 0},
		{ClassContext, Constructed, 1},
		{ClassApplication, Constructed, 128},
		{ClassPrivate, Primitive, math.MaxInt},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		if err := WriteTag(&buf, tc.class, tc.constructed, tc.tag); err != nil {
			t.Fatalf("WriteTag error: %v", err)
		}
		class, constr, tag, err := ReadTag(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("ReadTag error: %v", err)
		}
		if class != tc.class || constr != (tc.constructed != 0) || tag != tc.tag {
			t.Errorf("round-trip mismatch for class=0x%02X constructed=0x%02X tag=%d: got class=0x%02X constructed=%v tag=%d",
				tc.class, tc.constructed, tc.tag, class, constr, tag)
		}
	}
}

// TestDomainParametersRoundTrip checks the eight MCS parameters.
func TestDomainParametersRoundTrip(t *testing.T) {
	p := DomainParameters{
		MaxChannelIDs:   34,
		MaxUserIDs:      2,
		MaxTokenIDs:     0,
		NumPriorities:   1,
		MinThroughput:   0,
		MaxHeight:       1,
		MaxMCSPDUSize:   65535,
		ProtocolVersion: 2,
	}

	var buf bytes.Buffer
	if err := WriteDomainParameters(&buf, p); err != nil {
		t.Fatalf("WriteDomainParameters error: %v", err)
	}

	got, err := ReadDomainParameters(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadDomainParameters error: %v", err)
	}

	if got != p {
		t.Errorf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, p)
	}
}

// TestLengthSize checks the width of each length form.
func TestLengthSize(t *testing.T) {
	tests := []struct {
		length int
		want   int
	}{
		{0, 1},
		{127, 1},
		{128, 2},
		{255, 2},
		{256, 3},
		{65535, 3},
		{65536, 4},
	}
	for _, tt := range tests {
		got := LengthSize(tt.length)
		if got != tt.want {
			t.Errorf("LengthSize(%d) = %d, want %d", tt.length, got, tt.want)
		}
	}
}

// TestTagSize counts the tag byte and continuation digits.
func TestTagSize(t *testing.T) {
	tests := []struct {
		tag  int
		want int
	}{
		{0, 1},
		{30, 1},
		{31, 2},
		{101, 2},
		{127, 2},
		{128, 3},
	}
	for _, tt := range tests {
		got := TagSize(tt.tag)
		if got != tt.want {
			t.Errorf("TagSize(%d) = %d, want %d", tt.tag, got, tt.want)
		}
	}
}

// TestReadLengthErrors rejects indefinite and incomplete lengths.
func TestReadLengthErrors(t *testing.T) {
	// Empty reader
	_, err := ReadLength(bytes.NewReader([]byte{}))
	if err == nil {
		t.Error("expected error for empty reader")
	}

	// Long form with zero length bytes (invalid)
	_, err = ReadLength(bytes.NewReader([]byte{0x80}))
	if err == nil {
		t.Error("expected error for 0x80 (indefinite length)")
	}

	// Long form but truncated
	_, err = ReadLength(bytes.NewReader([]byte{0x82, 0x01}))
	if err == nil {
		t.Error("expected error for truncated long form")
	}
}

// TestReadIntegerErrors rejects a wrong tag or incomplete value.
func TestReadIntegerErrors(t *testing.T) {
	// Wrong tag
	_, err := ReadInteger(bytes.NewReader([]byte{0x04, 0x01, 0x00}))
	if err == nil {
		t.Error("expected error for non-INTEGER tag")
	}

	// Truncated
	_, err = ReadInteger(bytes.NewReader([]byte{0x02, 0x02, 0x01}))
	if err == nil {
		t.Error("expected error for truncated integer value")
	}
}

// TestBERLimits checks representability before writing or reading a value.
func TestBERLimits(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteTag(&buf, ClassUniversal, Primitive, -1); err == nil || buf.Len() != 0 {
		t.Errorf("negative tag wrote %x, error %v", buf.Bytes(), err)
	}
	buf.Reset()
	if err := WriteLength(&buf, -1); err == nil || buf.Len() != 0 {
		t.Errorf("negative length wrote %x, error %v", buf.Bytes(), err)
	}
	buf.Reset()
	if strconv.IntSize == 64 {
		if err := WriteLength(&buf, math.MaxInt); err == nil || buf.Len() != 0 {
			t.Errorf("oversized length wrote %x, error %v", buf.Bytes(), err)
		}
	} else if _, err := ReadLength(bytes.NewReader([]byte{0x84, 0x80, 0, 0, 0})); err == nil {
		t.Error("accepted a length beyond the native int range")
	}
	tag := []byte{0x1f, 0x81, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0}
	if _, _, _, err := ReadTag(bytes.NewReader(tag)); err == nil {
		t.Error("accepted a tag beyond the native int range")
	}
}

// TestNumberBounds checks both primitive numeric types before body reads.
func TestNumberBounds(t *testing.T) {
	for _, tc := range []struct {
		tag  byte
		read func(io.Reader) (int, error)
	}{
		{0x02, ReadInteger},
		{0x0a, ReadEnumerated},
	} {
		for _, prefix := range [][2]byte{{tc.tag, 0}, {tc.tag, strconv.IntSize/8 + 1}, {tc.tag | 0x20, 1}} {
			r := bytes.NewReader(append(prefix[:], 0x55))
			wantLeft := 1
			if prefix[0] != tc.tag {
				wantLeft++ // The wrong tag fails before the length is read.
			}
			if _, err := tc.read(r); err == nil || r.Len() != wantLeft {
				t.Errorf("header %x left %d bytes, error %v", prefix, r.Len(), err)
			}
		}
	}
}

// TestDomainLength checks that a sequence cannot consume the next field.
func TestDomainLength(t *testing.T) {
	for _, length := range []byte{23, 24, 25} {
		data := append([]byte{0x30, length}, bytes.Repeat([]byte{2, 1, 7}, 8)...)
		r := bytes.NewReader(append(data, 0x04))
		p, err := ReadDomainParameters(r)
		if length == 24 {
			if err != nil || p.ProtocolVersion != 7 || r.Len() != 1 {
				t.Fatalf("complete sequence: %+v, %d bytes left, %v", p, r.Len(), err)
			}
		} else if err == nil || r.Len() < 1+max(0, 24-int(length)) {
			t.Errorf("declared length %d left %d bytes, error %v", length, r.Len(), err)
		}
	}
}

// FuzzBERNumbers checks signed values and tag widths across native ints.
func FuzzBERNumbers(f *testing.F) {
	for _, value := range []int{math.MinInt, -129, -128, 0, 31, 127, 128, math.MaxInt} {
		f.Add(value)
	}
	f.Fuzz(func(t *testing.T, value int) {
		var buf bytes.Buffer
		if err := WriteInteger(&buf, value); err != nil {
			t.Fatal(err)
		}
		if n, err := ReadInteger(&buf); err != nil || n != value || buf.Len() != 0 {
			t.Fatalf("integer %d decoded as %d, %d bytes left, %v", value, n, buf.Len(), err)
		}
		tag := value & math.MaxInt
		if err := WriteTag(&buf, ClassApplication, Constructed, tag); err != nil {
			t.Fatal(err)
		}
		if buf.Len() != TagSize(tag) {
			t.Fatalf("tag %d encoded in %d bytes, want %d", tag, buf.Len(), TagSize(tag))
		}
		class, constructed, got, err := ReadTag(&buf)
		if err != nil || class != 0x40 || !constructed || got != tag || buf.Len() != 0 {
			t.Fatalf("tag %d decoded as %d/%t/%d, %d bytes left, %v", tag, class, constructed, got, buf.Len(), err)
		}
	})
}
