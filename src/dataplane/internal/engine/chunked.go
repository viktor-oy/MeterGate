package engine

import "errors"

var errBadChunk = errors.New("malformed chunked body")

// chunkScanner finds where a chunked body ends without decoding it, so the bytes can be passed
// through untouched. It is fed the body in arbitrary pieces.
type chunkScanner struct {
	state  uint8
	size   int64
	digits int
}

const (
	csSize        = iota // hex chunk size
	csExt                // chunk extension, up to CR
	csSizeLF             // LF after the size line
	csData               // chunk data
	csDataCR             // CR after the data
	csDataLF             // LF after the data
	csTrailer            // start of a trailer field or of the final CRLF
	csTrailerLine        // inside a trailer field
	csTrailerLF          // LF ending a trailer field
	csEndLF              // final LF
	csDone
)

// scan reports how many bytes of p belong to the body and whether the body ended within them.
func (c *chunkScanner) scan(p []byte) (int, bool, error) {
	for i := 0; i < len(p); i++ {
		b := p[i]
		switch c.state {
		case csSize:
			if v, ok := hexValue(b); ok {
				if c.digits == 15 {
					return 0, false, errBadChunk
				}
				c.size = c.size<<4 | v
				c.digits++
				continue
			}
			if c.digits == 0 {
				return 0, false, errBadChunk
			}
			switch b {
			case ';', ' ', '\t':
				c.state = csExt
			case '\r':
				c.state = csSizeLF
			default:
				return 0, false, errBadChunk
			}
		case csExt:
			if b == '\r' {
				c.state = csSizeLF
			}
		case csSizeLF:
			if b != '\n' {
				return 0, false, errBadChunk
			}
			if c.size == 0 {
				c.state = csTrailer
			} else {
				c.state = csData
			}
		case csData:
			n := int64(len(p) - i)
			if n > c.size {
				n = c.size
			}
			i += int(n) - 1
			c.size -= n
			if c.size == 0 {
				c.state = csDataCR
			}
		case csDataCR:
			if b != '\r' {
				return 0, false, errBadChunk
			}
			c.state = csDataLF
		case csDataLF:
			if b != '\n' {
				return 0, false, errBadChunk
			}
			c.state, c.size, c.digits = csSize, 0, 0
		case csTrailer:
			if b == '\r' {
				c.state = csEndLF
			} else {
				c.state = csTrailerLine
			}
		case csTrailerLine:
			if b == '\r' {
				c.state = csTrailerLF
			}
		case csTrailerLF:
			if b != '\n' {
				return 0, false, errBadChunk
			}
			c.state = csTrailer
		case csEndLF:
			if b != '\n' {
				return 0, false, errBadChunk
			}
			c.state = csDone
			return i + 1, true, nil
		case csDone:
			return i, true, nil
		}
	}
	return len(p), c.state == csDone, nil
}

func hexValue(b byte) (int64, bool) {
	switch {
	case b >= '0' && b <= '9':
		return int64(b - '0'), true
	case b >= 'a' && b <= 'f':
		return int64(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return int64(b-'A') + 10, true
	}
	return 0, false
}
