package engine

import "testing"

func scanAll(c *chunkScanner, p []byte) (int, bool, error) { return c.scan(p) }

func TestChunkScanner_Valid(t *testing.T) {
	cases := []string{
		"0\r\n\r\n",
		"5\r\nhello\r\n0\r\n\r\n",
		"A\r\n0123456789\r\n0\r\n\r\n",
		"a;name=value\r\n0123456789\r\n0\r\n\r\n",
		"3\r\nabc\r\n2\r\nde\r\n0\r\nX-Trailer: 1\r\nY: 2\r\n\r\n",
		"000005\r\nhello\r\n0\r\n\r\n",
	}
	for _, body := range cases {
		// Same answer however the body is split.
		for split := 0; split <= len(body); split++ {
			var c chunkScanner
			n1, done1, err := c.scan([]byte(body[:split]))
			if err != nil {
				t.Fatalf("%q split %d: %v", body, split, err)
			}
			if done1 {
				if split != len(body) || n1 != split {
					t.Fatalf("%q ended early at %d", body, n1)
				}
				continue
			}
			n2, done2, err := c.scan([]byte(body[split:]))
			if err != nil || !done2 || n1+n2 != len(body) {
				t.Fatalf("%q split %d: n=%d+%d done=%v err=%v", body, split, n1, n2, done2, err)
			}
		}
	}
}

func TestChunkScanner_StopsAtEnd(t *testing.T) {
	var c chunkScanner
	n, done, err := scanAll(&c, []byte("2\r\nhi\r\n0\r\n\r\nHTTP/1.1 200 OK"))
	if err != nil || !done || n != 12 {
		t.Fatalf("n=%d done=%v err=%v, want 12 bytes of body", n, done, err)
	}
	if n, done, _ := c.scan([]byte("more")); n != 0 || !done {
		t.Fatalf("scanner consumed %d bytes after the end", n)
	}
}

func TestChunkScanner_Invalid(t *testing.T) {
	cases := []string{
		"\r\n",                  // no size
		"g\r\n",                 // not hex
		"5\rx",                  // CR without LF
		"2\r\nabX",              // data not followed by CRLF
		"2\r\nab\rX",            // CR without LF after data
		"1234567890abcdef0\r\n", // size overflow
		"0\r\nTrailer: x\rX",    // bad trailer line ending
		"0\r\n\rX",              // bad final CRLF
	}
	for _, body := range cases {
		var c chunkScanner
		if _, _, err := c.scan([]byte(body)); err == nil {
			t.Errorf("%q: expected an error", body)
		}
	}
}

func FuzzChunkedEnd(f *testing.F) {
	f.Add([]byte("5\r\nhello\r\n0\r\n\r\n"), uint(3))
	f.Add([]byte("a;x\r\n0123456789\r\n0\r\nT: v\r\n\r\n"), uint(7))
	f.Fuzz(func(t *testing.T, body []byte, split uint) {
		var whole chunkScanner
		n, done, err := whole.scan(body)
		if n > len(body) || n < 0 {
			t.Fatalf("n=%d out of range", n)
		}

		// Splitting the input must not change the result.
		at := int(split % uint(len(body)+1))
		var parts chunkScanner
		n1, done1, err1 := parts.scan(body[:at])
		if err1 != nil {
			if err == nil {
				t.Fatalf("split at %d failed (%v) but whole input did not", at, err1)
			}
			return
		}
		if done1 {
			if !done || n != n1 {
				t.Fatalf("split ended at %d, whole at %d (done=%v)", n1, n, done)
			}
			return
		}
		n2, done2, err2 := parts.scan(body[at:])
		if (err2 != nil) != (err != nil) {
			t.Fatalf("errors differ: split %v, whole %v", err2, err)
		}
		if err == nil && (done2 != done || n1+n2 != n) {
			t.Fatalf("split n=%d done=%v, whole n=%d done=%v", n1+n2, done2, n, done)
		}
	})
}
