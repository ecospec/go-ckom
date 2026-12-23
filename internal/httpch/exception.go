package httpch

import (
	"bytes"
	"io"
	"slices"
	"strconv"

	"github.com/ecospec/go-ckom/internal/pool"
)

var (
	captureBufs    = pool.NewPool(16, func() []byte { return make([]byte, 0, tailLimit) })
	excMarkerBytes = []byte("__exception__")
	dbPrefixBytes  = []byte("DB::")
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

func (r *capturingReader) release() {
	if cap(r.data) == tailLimit {
		captureBufs.Put(r.data[:0])
	}
	r.data = nil
}

func (r *capturingReader) capture(p []byte) {
	if len(p) == 0 {
		return
	}
	r.total += int64(len(p))
	if r.data == nil {
		r.data = captureBufs.Get()[:0]
	}
	if len(p) >= tailLimit {
		if len(p) > tailLimit {
			r.prev = p[len(p)-tailLimit-1]
		} else if len(r.data) != 0 {
			r.prev = r.data[(r.next+len(r.data)-1)%len(r.data)]
		}
		r.data, r.next = append(r.data[:0], p[len(p)-tailLimit:]...), 0
		return
	}
	if free := tailLimit - len(r.data); free > 0 {
		n := min(free, len(p))
		r.data = append(r.data, p[:n]...)
		r.next, p = len(r.data)%tailLimit, p[n:]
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
	return append(out, r.data[:r.next]...), r.prev == '\n'
}

func skipHT(b []byte) int {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	return i
}

func isLegacyMarkerLine(line []byte) bool {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	s, e := skipHT(line), len(line)
	for e > s && (line[e-1] == ' ' || line[e-1] == '\t') {
		e--
	}
	return bytes.Equal(line[s:e], excMarkerBytes)
}

func isLegacyCodeLine(line []byte) bool {
	i := skipHT(line)
	if !bytes.HasPrefix(line[i:], []byte("Code:")) {
		return false
	}
	i += len("Code:")
	i += skipHT(line[i:])
	dStart := i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == dStart || i >= len(line) || line[i] != '.' {
		return false
	}
	i += 1 + skipHT(line[i+1:])
	if !bytes.HasPrefix(line[i:], dbPrefixBytes) {
		return false
	}
	i += len(dbPrefixBytes)
	return i < len(line) && ((line[i] >= 'A' && line[i] <= 'Z') || (line[i] >= 'a' && line[i] <= 'z'))
}

func legacyException(data []byte, atLineStart bool) []byte {
	if !atLineStart {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	if len(data) == 0 || (!bytes.Contains(data, excMarkerBytes) && !bytes.Contains(data, dbPrefixBytes)) {
		return nil
	}
	for off := 0; off < len(data); {
		end, next := len(data), len(data)
		if nl := bytes.IndexByte(data[off:], '\n'); nl >= 0 {
			end, next = off+nl, off+nl+1
		}
		line := data[off:end]
		if isLegacyMarkerLine(line) {
			if msg := bytes.TrimSpace(data[end:]); len(msg) != 0 {
				return msg
			}
			return excMarkerBytes
		}
		if isLegacyCodeLine(line) {
			return bytes.TrimSpace(data[off:])
		}
		off = next
	}
	return nil
}

type taggedReader struct {
	src                    io.Reader
	meta                   ResponseMeta
	prefix, footer, buf    []byte
	pos, ready, footerScan int
	first                  bool
	candidate              int
	inputErr, terminal     error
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
			if r.pos != 0 {
				r.buf, r.pos = r.buf[:copy(r.buf, r.buf[r.pos:])], 0
			}
			r.buf = slices.Grow(r.buf, scanChunk)
			end := len(r.buf)
			n, err := r.src.Read(r.buf[end : end+scanChunk])
			r.buf, r.inputErr = r.buf[:end+n], err
		}
	}
	if r.ready == 0 {
		return 0, r.terminal
	}
	n := copy(p, r.buf[r.pos:r.pos+r.ready])
	r.first, r.pos, r.ready, r.footerScan = false, r.pos+n, r.ready-n, max(0, r.footerScan-n)
	return n, nil
}

func (r *taggedReader) findPrefix(data []byte) {
	if r.first {
		firstPrefix := r.prefix[2:]
		if bytes.HasPrefix(data, firstPrefix) {
			r.candidate = len(firstPrefix)
			return
		}
		if r.inputErr == nil && bytes.HasPrefix(firstPrefix, data) {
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
	for tail := data[max(0, len(data)-len(prefix)+1):]; ; tail = tail[1:] {
		i := bytes.IndexByte(tail, prefix[0])
		if i < 0 {
			return 0
		}
		if tail = tail[i:]; bytes.HasPrefix(prefix, tail) {
			return len(tail)
		}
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
			r.ready, r.terminal = offset, r.meta.serverError(string(message), nil)
			return
		}
		start = footer + 1
		r.footerScan = start
	}
	if r.inputErr != nil || end == frameLimit {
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
		if prefixStart := start - len(r.prefix); prefixStart >= 0 && bytes.Equal(data[prefixStart:start], r.prefix) {
			return prefixStart, data[start:i], true
		}
		if r.first && start == len(r.prefix)-2 && bytes.Equal(data[:start], r.prefix[2:]) {
			return 0, data[start:i], true
		}
	}
	return 0, nil, false
}
