package httpch

import (
	"bytes"
	"io"
	"slices"
	"strconv"
)

const (
	tailLimit       = 64 << 10
	scanChunk       = 16 << 10
	maxLengthDigits = len("65536")
	exceptionMarker = "__exception__\r\n"
)

type capturingReader struct {
	src   io.Reader
	data  []byte
	next  int
	total int64
	prev  byte
}

func (r *capturingReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	r.capture(p[:n])
	return n, err
}

func (r *capturingReader) capture(p []byte) {
	r.total += int64(len(p))
	if len(p) >= tailLimit {
		if len(p) > tailLimit {
			r.prev = p[len(p)-tailLimit-1]
		} else if len(r.data) != 0 {
			r.prev = r.data[(r.next+len(r.data)-1)%len(r.data)]
		}
		r.data = append(r.data[:0], p[len(p)-tailLimit:]...)
		r.next = 0
		return
	}
	if free := tailLimit - len(r.data); free > 0 {
		n := min(free, len(p))
		r.data = append(r.data, p[:n]...)
		r.next = len(r.data) % tailLimit
		p = p[n:]
	}
	if len(p) != 0 {
		r.prev = r.data[(r.next+len(p)-1)%tailLimit]
		n := copy(r.data[r.next:], p)
		copy(r.data, p[n:])
		r.next = (r.next + len(p)) % tailLimit
	}
}

func (r *capturingReader) tail() ([]byte, bool) {
	if r.total <= tailLimit || r.next == 0 {
		return r.data, r.total <= tailLimit || r.prev == '\n'
	}
	out := make([]byte, 0, len(r.data))
	out = append(out, r.data[r.next:]...)
	out = append(out, r.data[:r.next]...)
	return out, r.prev == '\n'
}

func legacyException(data []byte, atLineStart bool) []byte {
	if !atLineStart {
		_, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
	}
	marker, code := legacyMarker.FindIndex(data), legacyCode.FindIndex(data)
	if marker != nil && (code == nil || marker[0] < code[0]) {
		if message := bytes.TrimSpace(data[marker[1]:]); len(message) != 0 {
			return message
		}
		return []byte("__exception__")
	}
	if code != nil {
		return bytes.TrimSpace(data[code[0]:])
	}
	if marker != nil {
		return []byte("__exception__")
	}
	return nil
}

type taggedReader struct {
	src        io.Reader
	meta       ResponseMeta
	prefix     []byte
	footer     []byte
	buf        []byte
	pos, ready int
	footerScan int
	first      bool
	candidate  int
	inputErr   error
	terminal   error
}

func newTaggedReader(src io.Reader, tag string, meta ResponseMeta) *taggedReader {
	return &taggedReader{
		src: src, meta: meta, first: true,
		prefix: []byte("\r\n" + exceptionMarker + tag + "\r\n"),
		footer: []byte(" " + tag + "\r\n" + exceptionMarker),
	}
}

func (r *taggedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.ready == 0 && r.terminal == nil {
		data := r.buf[r.pos:]
		if r.candidate == 0 {
			r.findPrefix(data)
		}
		if r.candidate != 0 {
			r.findFooter(data)
		}
		switch {
		case r.ready != 0 || r.terminal != nil:
		case r.inputErr != nil && len(data) == 0:
			r.terminal = r.inputErr
		default:
			r.fill()
		}
	}
	if r.ready == 0 {
		return 0, r.terminal
	}
	n := copy(p, r.buf[r.pos:r.pos+r.ready])
	r.first = false
	r.pos += n
	r.ready -= n
	r.footerScan = max(0, r.footerScan-n)
	return n, nil
}

func (r *taggedReader) findPrefix(data []byte) {
	if r.first {
		firstPrefix := r.prefix[2:]
		switch {
		case bytes.HasPrefix(data, firstPrefix):
			r.candidate = len(firstPrefix)
			return
		case r.inputErr == nil && bytes.HasPrefix(firstPrefix, data):
			return
		}
	}
	switch i := bytes.Index(data, r.prefix); {
	case i == 0:
		r.candidate = len(r.prefix)
	case i > 0:
		r.ready = i
	case r.inputErr != nil:
		r.ready = len(data)
	default:
		r.ready = len(data) - prefixOverlap(data, r.prefix)
	}
}

func prefixOverlap(data, prefix []byte) int {
	tail := data[max(0, len(data)-len(prefix)+1):]
	for {
		i := bytes.IndexByte(tail, prefix[0])
		if i < 0 {
			return 0
		}
		tail = tail[i:]
		if bytes.HasPrefix(prefix, tail) {
			return len(tail)
		}
		tail = tail[1:]
	}
}

func (r *taggedReader) findFooter(data []byte) {
	frameLimit := r.candidate + tailLimit + len(r.footer) + maxLengthDigits
	end := min(len(data), frameLimit)
	for start := max(r.candidate, r.footerScan); start < end; {
		i := bytes.Index(data[start:end], r.footer)
		if i < 0 {
			r.footerScan = max(start, end-len(r.footer)+1)
			break
		}
		footer := start + i
		if offset, message, ok := r.matchFrame(data, footer); ok {
			r.ready = offset
			r.terminal = r.meta.serverError(string(message), nil)
			return
		}
		start = footer + 1
		r.footerScan = start
	}
	if r.inputErr != nil || end == frameLimit {
		// Keep the footer scan position when advancing past a false prefix.
		r.ready, r.candidate = r.candidate, 0
	}
}

func (r *taggedReader) matchFrame(data []byte, footer int) (int, []byte, bool) {
	for i := footer - 1; i >= 0 && footer-i <= maxLengthDigits; i-- {
		if data[i] < '0' || data[i] > '9' {
			break
		}
		size, _ := strconv.Atoi(string(data[i:footer]))
		if size > tailLimit || size > i {
			continue
		}
		start := i - size
		prefixStart := start - len(r.prefix)
		if prefixStart >= 0 && bytes.Equal(data[prefixStart:start], r.prefix) {
			return prefixStart, data[start:i], true
		}
		if r.first && start == len(r.prefix)-2 && bytes.Equal(data[:start], r.prefix[2:]) {
			return 0, data[start:i], true
		}
	}
	return 0, nil, false
}

func (r *taggedReader) fill() {
	if r.pos != 0 {
		n := copy(r.buf, r.buf[r.pos:])
		r.buf, r.pos = r.buf[:n], 0
	}
	r.buf = slices.Grow(r.buf, scanChunk)
	end := len(r.buf)
	n, err := r.src.Read(r.buf[end : end+scanChunk])
	r.buf = r.buf[:end+n]
	r.inputErr = err
}
