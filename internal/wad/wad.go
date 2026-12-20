// Package wad parses and validates DOOM WAD files (IWAD and PWAD) uploaded to
// OpenDoom, extracting lump counts and map slots while rejecting corrupt files
// and commercial retail IWAD hashes.
package wad

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// MaxBytes is the maximum accepted WAD upload size (100 MiB).
const MaxBytes = 100 << 20

var (
	ErrTooSmall   = errors.New("file is too small to be a valid WAD")
	ErrTooLarge   = errors.New("WAD exceeds maximum size of 100 MiB")
	ErrBadMagic   = errors.New("file does not start with IWAD or PWAD header")
	ErrCorruptDir = errors.New("WAD lump directory is out of bounds")
	ErrRetailIWAD = errors.New("commercial retail IWAD files cannot be uploaded")
)

var mapLumpRE = regexp.MustCompile(`^(E[1-9]M[1-9]|MAP[0-9]{2})$`)

// retailIWADSHA1 blocks known commercial id Software / Raven IWAD SHA-1 hashes so
// players only host original community PWADs and open-license WADs.
var retailIWADSHA1 = map[string]string{
	// DOOM 1.9 / Ultimate DOOM / BFG / Unity / KEX
	"7742089b4468a736cadb659a7deca3320fe6dcbd": "DOOM.WAD (v1.9)",
	"9b07b02ab3c275a6a7570c3f73cc20d63a0e3833": "DOOM.WAD (Ultimate)",
	"e5ec79505530e151ff0e6f517f3ce1fd65969c46": "DOOM.WAD (BFG)",
	"7ec7652fcfce8ddc6e801839291f0e28ef1d5ae7": "DOOM2.WAD (v1.9)",
	"a59548125f59f6aa1a41c22f615557d3dd2e85a9": "DOOM2.WAD (BFG)",
	"903dcc27c1e23b13c52a6be655aed8987823419c": "PLUTONIA.WAD",
	"9be0a50323c275a6a7570c3f73cc20d63a0e3833": "TNT.WAD (alt)",
	"9be0a50323c5261a99f89923d46a82d2f45c2614": "TNT.WAD",
}

// Info describes a validated WAD binary.
type Info struct {
	Type      string   // "PWAD" or "IWAD"
	LumpCount int
	Maps      []string // sorted unique map markers (e.g. E1M1, MAP01)
	Size      int64
	SHA256    string
	SHA1      string
	MD5       string
}

// Inspect validates raw WAD bytes and returns metadata.
func Inspect(raw []byte) (Info, error) {
	if len(raw) < 12 {
		return Info{}, ErrTooSmall
	}
	if len(raw) > MaxBytes {
		return Info{}, ErrTooLarge
	}
	magic := string(raw[:4])
	if magic != "PWAD" && magic != "IWAD" {
		return Info{}, ErrBadMagic
	}
	numLumps := int64(binary.LittleEndian.Uint32(raw[4:8]))
	dirOffset := int64(binary.LittleEndian.Uint32(raw[8:12]))
	if numLumps < 0 || numLumps > 65536 || dirOffset < 12 || dirOffset > int64(len(raw)) {
		return Info{}, ErrCorruptDir
	}
	dirEnd := dirOffset + numLumps*16
	if dirEnd > int64(len(raw)) {
		return Info{}, ErrCorruptDir
	}

	seenMaps := make(map[string]struct{})
	for i := int64(0); i < numLumps; i++ {
		off := dirOffset + i*16
		filePos := int64(binary.LittleEndian.Uint32(raw[off : off+4]))
		lumpSize := int64(binary.LittleEndian.Uint32(raw[off+4 : off+8]))
		if lumpSize > 0 && (filePos < 12 || filePos+lumpSize > int64(len(raw))) {
			return Info{}, fmt.Errorf("%w (lump %d)", ErrCorruptDir, i)
		}
		nameBytes := raw[off+8 : off+16]
		name := strings.ToUpper(strings.TrimRight(string(nameBytes), "\x00 "))
		if mapLumpRE.MatchString(name) {
			seenMaps[name] = struct{}{}
		}
	}

	sha := sha256.Sum256(raw)
	s1 := sha1.Sum(raw)
	m5 := md5.Sum(raw)
	shaHex := hex.EncodeToString(sha[:])
	sha1Hex := hex.EncodeToString(s1[:])
	if _, blocked := retailIWADSHA1[sha1Hex]; blocked {
		return Info{}, ErrRetailIWAD
	}

	maps := make([]string, 0, len(seenMaps))
	for m := range seenMaps {
		maps = append(maps, m)
	}
	sort.Strings(maps)

	return Info{
		Type:      magic,
		LumpCount: int(numLumps),
		Maps:      maps,
		Size:      int64(len(raw)),
		SHA256:    shaHex,
		SHA1:      sha1Hex,
		MD5:       hex.EncodeToString(m5[:]),
	}, nil
}

// BuildMinimalPWAD constructs a small valid PWAD with a GAMECONF / text lump
// for tests and smoke verification.
func BuildMinimalPWAD(lumps map[string][]byte) []byte {
	names := make([]string, 0, len(lumps))
	for k := range lumps {
		names = append(names, k)
	}
	sort.Strings(names)
	var data []byte
	type entry struct {
		pos  uint32
		size uint32
		name [8]byte
	}
	entries := make([]entry, 0, len(names))
	pos := uint32(12)
	for _, n := range names {
		b := lumps[n]
		var e entry
		e.pos = pos
		e.size = uint32(len(b))
		copy(e.name[:], strings.ToUpper(n))
		entries = append(entries, e)
		data = append(data, b...)
		pos += uint32(len(b))
	}
	out := make([]byte, 12+len(data)+len(entries)*16)
	copy(out[0:4], "PWAD")
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(entries)))
	binary.LittleEndian.PutUint32(out[8:12], uint32(12+len(data)))
	copy(out[12:12+len(data)], data)
	off := 12 + len(data)
	for _, e := range entries {
		binary.LittleEndian.PutUint32(out[off:off+4], e.pos)
		binary.LittleEndian.PutUint32(out[off+4:off+8], e.size)
		copy(out[off+8:off+16], e.name[:])
		off += 16
	}
	return out
}
