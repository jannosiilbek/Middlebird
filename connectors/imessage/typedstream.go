package imessage

import (
	"bytes"
	"encoding/binary"
	"unicode/utf8"
)

// decodeAttributedBody extracts the plain text from message.attributedBody,
// an NSAttributedString archived with NSArchiver ("typedstream"). Since
// macOS Ventura most message text lives only there.
//
// A full typedstream decoder is not needed: the string payload is the first
// NSString object in the archive. After its class name come a few class-chain
// bytes, then '+' (the C-string type tag) and the UTF-8 bytes prefixed by a
// typedstream integer: one byte, or 0x81 + int16 LE, or 0x82 + int32 LE.
func decodeAttributedBody(b []byte) string {
	i := bytes.Index(b, []byte("NSString"))
	if i < 0 {
		return ""
	}
	rest := b[i+len("NSString"):]
	j := bytes.IndexByte(rest[:min(len(rest), 16)], '+')
	if j < 0 {
		return ""
	}
	rest = rest[j+1:]
	if len(rest) == 0 {
		return ""
	}
	var n, off int
	switch rest[0] {
	case 0x81:
		if len(rest) < 3 {
			return ""
		}
		n, off = int(binary.LittleEndian.Uint16(rest[1:3])), 3
	case 0x82:
		if len(rest) < 5 {
			return ""
		}
		n, off = int(binary.LittleEndian.Uint32(rest[1:5])), 5
	default:
		if rest[0] >= 0x80 { // other tags are not lengths
			return ""
		}
		n, off = int(rest[0]), 1
	}
	if n < 0 || off+n > len(rest) {
		return ""
	}
	s := rest[off : off+n]
	if !utf8.Valid(s) {
		return ""
	}
	return string(s)
}
