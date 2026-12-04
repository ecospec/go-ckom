package httpch

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/pool"
)

type response struct {
	ctx         context.Context
	meta        ResponseMeta
	reader      io.Reader
	tail        *capturingReader
	tag         string
	legacyOnEOF bool
	legacyStart int64
	upload      *upload
	close       func() error

	mu      sync.Mutex
	closed  bool
	readErr error
}

type responseWireReader struct{ io.Reader }

type responseWireError struct{ cause error }

func (e *responseWireError) Error() string { return e.cause.Error() }
func (e *responseWireError) Unwrap() error { return e.cause }

func (r responseWireReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		err = &responseWireError{cause: err}
	}
	return n, err
}

func decodeContent(body io.Reader, encoding string) (io.Reader, io.Closer, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return body, nil, nil
	case "gzip":
		r, err := gzip.NewReader(body)
		return r, r, err
	case "deflate":
		r, err := zlib.NewReader(body)
		return r, r, err
	default:
		return nil, nil, errors.New("unsupported HTTP content encoding")
	}
}

func (t *Transport) openResponse(ctx context.Context, p *requestPlan, res *http.Response, up *upload, cancel context.CancelFunc, release func() error) (*response, error) {
	meta := p.meta
	meta.HTTPStatus = res.StatusCode
	meta.Headers = res.Header.Clone()
	meta.QueryID = responseQueryID(meta.Headers, meta.QueryID)
	meta.Format = meta.Headers.Get("X-ClickHouse-Format")
	meta.Timezone = meta.Headers.Get("X-ClickHouse-Timezone")
	meta.Summary = meta.Headers.Get("X-ClickHouse-Summary")
	if res.Body == nil {
		res.Body = http.NoBody
	}
	r := &response{
		ctx: ctx, meta: meta, tag: meta.Headers.Get("X-ClickHouse-Exception-Tag"),
		legacyOnEOF: p.legacyOnEOF, upload: up,
	}
	var decoder io.Closer
	var framed *frameBody
	r.close = sync.OnceValue(func() error {
		cancel()
		bodyErr := res.Body.Close()
		r.mu.Lock()
		r.closed = true
		if framed != nil {
			framed.data = nil
			pool.PutFrameReader(framed.frames)
			pool.PutBufferedReader(framed.buffer)
		}
		if decoder != nil {
			bodyErr = cmp.Or(bodyErr, decoder.Close())
		}
		r.mu.Unlock()
		return cmp.Or(bodyErr, release())
	})
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	if !ok && up != nil {
		up.abort()
	}
	body, closer, err := decodeContent(responseWireReader{res.Body}, meta.Headers.Get("Content-Encoding"))
	if err != nil {
		if !ok {
			err = meta.serverError("", err)
		} else {
			err = r.failure(err)
		}
		_ = r.close()
		return nil, err
	}
	decoder = closer
	if !ok {
		text, readErr := io.ReadAll(io.LimitReader(body, maxErrorBody))
		if p.compression == CompressionLZ4 && len(text) != 0 {
			frames := pool.FrameReader(bytes.NewReader(text), chframe.WithZSTD(nil, t.cfg.ZSTDDecoder),
				chframe.WithMaxCompressedSize(maxErrorBody), chframe.WithMaxUncompressedSize(chframe.DefaultMaxChunkSize))
			decoded, err := io.ReadAll(io.LimitReader(frames, maxErrorBody))
			pool.PutFrameReader(frames)
			if err == nil || len(decoded) != 0 {
				text, readErr = decoded, cmp.Or(readErr, err)
			}
		}
		_ = r.close()
		return nil, meta.serverError(string(text), readErr)
	}
	if p.compression == CompressionLZ4 {
		raw := &capturingReader{src: body}
		input := pool.BufferedReader(raw)
		frames := pool.FrameReader(input, chframe.WithZSTD(nil, t.cfg.ZSTDDecoder))
		framed = &frameBody{frames: frames, buffer: input, raw: raw, meta: meta, tag: r.tag}
		body = framed
	}
	r.tail = &capturingReader{src: body}
	r.reader = r.tail
	if r.tag != "" {
		r.reader = newTaggedReader(r.tail, r.tag, r.meta)
	}
	return r, nil
}

func (r *response) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	n, err := r.reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.readErr = err
	}
	return n, err
}

func (r *response) failure(cause error) error {
	if e, ok := errors.AsType[*Error](r.readErr); ok {
		return e
	}
	if e, ok := errors.AsType[*Error](cause); ok {
		return e
	}
	failure := cmp.Or(r.readErr, cause)
	_, wireFailure := errors.AsType[*responseWireError](failure)
	_, networkFailure := errors.AsType[net.Error](failure)
	exchangeFailed := wireFailure || networkFailure || r.ctx.Err() != nil ||
		errors.Is(failure, context.Canceled) || errors.Is(failure, context.DeadlineExceeded)
	if r.tag == "" && r.tail != nil {
		if cause != nil && !exchangeFailed {
			_, _ = io.Copy(io.Discard, io.LimitReader(r, tailLimit))
		}
		if text := r.legacy(); len(text) != 0 {
			return r.meta.serverError(string(text), nil)
		}
	}
	if exchangeFailed {
		return exchangeError(r.ctx, r.meta, StateUnknown, failure)
	}
	return r.meta.err(KindDecode, StateRejected, "invalid ClickHouse response body", failure)
}

func (r *response) legacy() []byte {
	data, atLineStart := r.tail.tail()
	if from := r.legacyStart - (r.tail.total - int64(len(data))); from >= 0 && r.legacyStart != 0 {
		data, atLineStart = data[from:], true
	}
	return legacyException(data, atLineStart)
}

func (r *response) finish(cause error) error {
	var err error
	switch {
	case cause != nil || r.readErr != nil:
		err = r.failure(cause)
	case r.legacyOnEOF && r.tag == "":
		if text := r.legacy(); len(text) != 0 {
			err = r.meta.serverError(string(text), nil)
		}
	}
	if err == nil && r.upload != nil {
		if uploadErr := r.upload.complete(); uploadErr != nil {
			err = exchangeError(r.ctx, r.meta, StateUnknown, uploadErr)
		}
	}
	closeErr := r.close()
	if err == nil && closeErr != nil {
		err = r.meta.err(KindRequestFailed, StateUnknown, "could not close the request or response body", closeErr)
	}
	return err
}

type frameBody struct {
	frames *chframe.FrameReader
	data   []byte
	buffer *bufio.Reader
	raw    *capturingReader
	meta   ResponseMeta
	tag    string
}

func (r *frameBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.data) == 0 {
		start := r.raw.total - int64(r.buffer.Buffered())
		frame, err := r.frames.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, err
			}
			return 0, r.diagnose(start, err)
		}
		r.data = frame
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *frameBody) diagnose(start int64, err error) error {
	tail, atLineStart := r.raw.tail()
	from := start - (r.raw.total - int64(len(tail)))
	data := tail[max(0, from):]
	atLineStart = from >= 0 || atLineStart
	if r.tag != "" {
		s := newTaggedReader(bytes.NewReader(data), r.tag, r.meta)
		s.first = from >= 0
		if len(data) < tailLimit &&
			(bytes.HasPrefix(s.prefix, data) || bytes.HasPrefix(data, s.prefix) ||
				bytes.HasPrefix(s.prefix[2:], data) || bytes.HasPrefix(data, s.prefix[2:])) {
			s.src = io.MultiReader(s.src, r.remaining(len(data)))
		}
		if _, scanErr := io.Copy(io.Discard, s); scanErr != nil {
			if e, ok := errors.AsType[*Error](scanErr); ok {
				return e
			}
		}
	} else if text := legacyException(data, atLineStart); len(text) != 0 || probableLegacyException(data) {
		extra, _ := io.ReadAll(r.remaining(len(data)))
		if text := legacyException(append(bytes.Clone(data), extra...), atLineStart); len(text) != 0 {
			return r.meta.serverError(string(text), nil)
		}
	}
	return err
}

func (r *frameBody) remaining(captured int) io.Reader {
	_, _ = r.buffer.Discard(r.buffer.Buffered())
	return io.LimitReader(r.buffer, int64(max(0, tailLimit-captured)))
}

func probableLegacyException(data []byte) bool {
	data = bytes.TrimLeft(data, " \t\r\n")
	return len(data) > 0 && (bytes.HasPrefix(data, []byte("Code:")) || bytes.HasPrefix(data, []byte("__exception__")))
}
