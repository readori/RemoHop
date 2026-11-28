package desktop

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"strings"
)

// HEVC (H.265) travels like H.264. ffmpeg writes it into FLV as "enhanced
// FLV" (ffmpeg 6.1 and newer; an older ffmpeg fails the encoder's test
// run, so the host does not offer HEVC with it), which hands over the hvcC
// configuration record (ISO 14496-15 8.3.3) and frames as length-prefixed
// NAL units. The Hello carries the hvcC record, which is also the
// WebCodecs "description", and a codec string built from it. An encoder
// that leaves the record out still sends its parameter sets in band in
// front of its first key frame; the host builds the record from them
// (hvccFromNALs), as it would from an Annex B stream.

// HEVC NAL unit types (H.265 table 7-1).
const (
	hevcBLAWLP = 16 // the first IRAP picture type
	hevcCRA    = 21 // the last IRAP type a decoder can start at
	hevcNALVPS = 32
	hevcNALSPS = 33
	hevcNALPPS = 34
	hevcNALAUD = 35
)

var errBadHEVC = errors.New("desktop: malformed HEVC stream")

func hevcNALType(n []byte) int { return int(n[0]>>1) & 0x3f }

// HEVCInfo is what the viewer needs from an hvcC record.
type HEVCInfo struct {
	ProfileSpace int // general_profile_space
	HighTier     bool
	Profile      int // general_profile_idc: 1 Main, 2 Main 10
	// Compat is general_profile_compatibility_flags as stored, flag 0 in
	// the most significant bit; Constraints the six bytes of constraint
	// flags.
	Compat      uint32
	Constraints [6]byte
	Level       int // general_level_idc, 30 times the level number
	Width       int
	Height      int
	BitDepth    int
	// NALLength is the size in bytes of the length prefix of each NAL
	// unit in a sample.
	NALLength int
}

// Codec is the WebCodecs / RFC 6381 codec string (ISO 14496-15 annex E),
// e.g. hvc1.1.6.L93.90 for Main at level 3.1: the profile (with its space
// as a letter), the compatibility flags in reverse bit order in hex, the
// tier and level, and the constraint bytes without the trailing zeros.
func (i HEVCInfo) Codec() string {
	var b strings.Builder
	b.WriteString("hvc1.")
	if i.ProfileSpace > 0 && i.ProfileSpace <= 3 {
		b.WriteByte("ABC"[i.ProfileSpace-1])
	}
	tier := 'L'
	if i.HighTier {
		tier = 'H'
	}
	fmt.Fprintf(&b, "%d.%X.%c%d", i.Profile, bits.Reverse32(i.Compat), tier, i.Level)
	n := len(i.Constraints)
	for n > 0 && i.Constraints[n-1] == 0 {
		n--
	}
	for _, c := range i.Constraints[:n] {
		fmt.Fprintf(&b, ".%X", c)
	}
	return b.String()
}

// hevcLevels are HEVC's levels (Table A.8) with the largest picture size
// and luma sample rate of each.
var hevcLevels = []struct {
	idc      int
	ps, rate int64
}{
	{30, 36864, 552960}, {60, 122880, 3686400}, {63, 245760, 7372800},
	{90, 552960, 16588800}, {93, 983040, 33177600},
	{120, 2228224, 66846720}, {123, 2228224, 133693440},
	{150, 8912896, 267386880}, {153, 8912896, 534773760}, {156, 8912896, 1069547520},
	{180, 35651584, 1069547520}, {183, 35651584, 2139095040}, {186, 35651584, 4278190080},
}

// hevcLevelFor is the lowest level whose limits admit w x h at fps (0 when
// even the highest does not). Neither side may exceed the square root of
// eight times the largest picture size (A.4.1).
func hevcLevelFor(w, h, fps int) int {
	ps := int64(w) * int64(h)
	side := int64(max(w, h))
	for _, l := range hevcLevels {
		if ps <= l.ps && side*side <= 8*l.ps && ps*int64(fps) <= l.rate {
			return l.idc
		}
	}
	return 0
}

// hevcSPS is what the host reads from a sequence parameter set.
type hevcSPS struct {
	ptl           []byte // the general profile_tier_level, 12 bytes
	maxSubLayers  int    // sps_max_sub_layers_minus1 + 1
	nested        bool   // sps_temporal_id_nesting_flag
	chroma        int    // chroma_format_idc
	width, height int    // after the conformance window
	depthLuma     int
	depthChroma   int
}

// parseHEVCSPS decodes seq_parameter_set_rbsp (H.265 7.3.2.2) far enough
// for the picture size and bit depth.
func parseHEVCSPS(nal []byte) (hevcSPS, error) {
	if len(nal) < 16 || hevcNALType(nal) != hevcNALSPS {
		return hevcSPS{}, errBadHEVC
	}
	rbsp := unescapeRBSP(nal[2:])
	if len(rbsp) < 14 {
		return hevcSPS{}, errBadHEVC
	}
	r := &bitReader{b: rbsp}
	r.f(4) // sps_video_parameter_set_id
	s := hevcSPS{maxSubLayers: int(r.f(3)) + 1, nested: r.flag()}
	// profile_tier_level(1, sps_max_sub_layers_minus1): the general part
	// is the 12 bytes that start here.
	s.ptl = rbsp[1:13]
	r.f(8)
	r.f(32)
	r.f(48)
	r.f(8)
	sub := s.maxSubLayers - 1
	profile, level := make([]bool, sub), make([]bool, sub)
	for i := range sub {
		profile[i], level[i] = r.flag(), r.flag()
	}
	if sub > 0 {
		for i := sub; i < 8; i++ {
			r.f(2) // reserved_zero_2bits
		}
	}
	for i := range sub {
		if profile[i] {
			r.f(44)
			r.f(44)
		}
		if level[i] {
			r.f(8)
		}
	}
	r.ue() // sps_seq_parameter_set_id
	s.chroma = int(r.ue())
	if s.chroma == 3 {
		r.f(1) // separate_colour_plane_flag
	}
	w, h := r.ue(), r.ue()
	var cl, cr, ct, cb uint64
	if r.flag() { // conformance_window_flag
		cl, cr, ct, cb = r.ue(), r.ue(), r.ue(), r.ue()
	}
	s.depthLuma, s.depthChroma = int(r.ue())+8, int(r.ue())+8
	if r.err != nil || s.chroma > 3 || w == 0 || h == 0 || w > 16888 || h > 16888 || s.depthLuma > 16 || s.depthChroma > 16 {
		return hevcSPS{}, errBadHEVC
	}
	// Conformance window offsets are in chroma samples (H.265 table 6-1).
	subW, subH := uint64(1), uint64(1)
	switch s.chroma {
	case 1:
		subW, subH = 2, 2
	case 2:
		subW = 2
	}
	s.width = int(w) - int((cl+cr)*subW)
	s.height = int(h) - int((ct+cb)*subH)
	if s.width <= 0 || s.height <= 0 {
		return hevcSPS{}, errBadHEVC
	}
	return s, nil
}

// parseHVCC reads an HEVCDecoderConfigurationRecord and the picture size
// and bit depth from its first SPS.
func parseHVCC(b []byte) (HEVCInfo, error) {
	if len(b) < 23 || b[0] != 1 {
		return HEVCInfo{}, errBadHEVC
	}
	info := HEVCInfo{
		ProfileSpace: int(b[1] >> 6), HighTier: b[1]&0x20 != 0, Profile: int(b[1] & 0x1f),
		Compat: binary.BigEndian.Uint32(b[2:6]), Level: int(b[12]),
		NALLength: int(b[21]&3) + 1,
	}
	copy(info.Constraints[:], b[6:12])
	if info.NALLength == 3 {
		return HEVCInfo{}, errBadHEVC
	}
	var sps []byte
	p := 23
	for range int(b[22]) {
		if p+3 > len(b) {
			return HEVCInfo{}, errBadHEVC
		}
		typ, n := int(b[p]&0x3f), int(binary.BigEndian.Uint16(b[p+1:]))
		p += 3
		for range n {
			if p+2 > len(b) {
				return HEVCInfo{}, errBadHEVC
			}
			l := int(binary.BigEndian.Uint16(b[p:]))
			p += 2
			if l == 0 || p+l > len(b) {
				return HEVCInfo{}, errBadHEVC
			}
			if typ == hevcNALSPS && sps == nil {
				sps = b[p : p+l]
			}
			p += l
		}
	}
	if sps == nil {
		return HEVCInfo{}, errBadHEVC
	}
	s, err := parseHEVCSPS(sps)
	if err != nil {
		return HEVCInfo{}, err
	}
	info.Width, info.Height, info.BitDepth = s.width, s.height, s.depthLuma
	return info, nil
}

// hvccFromNALs builds an hvcC record with four-byte NAL lengths from the
// first VPS, SPS and PPS among nals (NAL units without start codes or
// length prefixes: an Annex B stream taken apart by splitAnnexB, or an
// access unit by splitLengthPrefixed). The fields ffmpeg derives from the
// VUI and the frame rate are left at their "unknown" values, as ffmpeg
// leaves them for a stream without them.
func hvccFromNALs(nals [][]byte) ([]byte, error) {
	var vps, sps, pps []byte
	for _, n := range nals {
		if len(n) < 2 {
			continue
		}
		switch hevcNALType(n) {
		case hevcNALVPS:
			if vps == nil {
				vps = n
			}
		case hevcNALSPS:
			if sps == nil {
				sps = n
			}
		case hevcNALPPS:
			if pps == nil {
				pps = n
			}
		}
	}
	if vps == nil || sps == nil || pps == nil || len(vps) > maxParamSet || len(sps) > maxParamSet || len(pps) > maxParamSet {
		return nil, errBadHEVC
	}
	s, err := parseHEVCSPS(sps)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, 23+3*5+len(vps)+len(sps)+len(pps))
	b = append(b, 1)
	b = append(b, s.ptl...)
	b = append(b,
		0xf0, 0x00, // reserved, min_spatial_segmentation_idc 0
		0xfc, // reserved, parallelismType 0 (unknown)
		0xfc|byte(s.chroma),
		0xf8|byte(s.depthLuma-8),
		0xf8|byte(s.depthChroma-8),
		0, 0, // avgFrameRate unknown
	)
	nested := byte(0)
	if s.nested {
		nested = 1
	}
	// constantFrameRate 0, numTemporalLayers, temporalIdNested,
	// lengthSizeMinusOne 3.
	b = append(b, byte(s.maxSubLayers&7)<<3|nested<<2|3, 3)
	for _, n := range [][]byte{vps, sps, pps} {
		b = append(b, byte(hevcNALType(n)), 0, 1, byte(len(n)>>8), byte(len(n)))
		b = append(b, n...)
	}
	return b, nil
}

// splitLengthPrefixed returns the NAL units of a sample of nalLength-byte
// length-prefixed NAL units.
func splitLengthPrefixed(au []byte, nalLength int) ([][]byte, error) {
	var out [][]byte
	for len(au) > 0 {
		if len(au) < nalLength {
			return nil, errBadHEVC
		}
		n := 0
		for _, c := range au[:nalLength] {
			n = n<<8 | int(c)
		}
		au = au[nalLength:]
		if n <= 0 || n > len(au) {
			return nil, errBadHEVC
		}
		out = append(out, au[:n])
		au = au[n:]
	}
	return out, nil
}

// hevcIsKey reports whether an access unit of length-prefixed NAL units
// contains an IRAP picture (IDR, CRA or BLA), a point a decoder can start
// from. Without B-frames, which the host never asks for, there are no
// leading pictures to skip after a CRA.
func hevcIsKey(au []byte, nalLength int) (bool, error) {
	nals, err := splitLengthPrefixed(au, nalLength)
	if err != nil {
		return false, err
	}
	key := false
	for _, n := range nals {
		if len(n) < 2 {
			return false, errBadHEVC
		}
		if t := hevcNALType(n); t >= hevcBLAWLP && t <= hevcCRA {
			key = true
		}
	}
	return key, nil
}
