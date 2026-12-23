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

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/pool"
)

type response struct {
	ctx         context.Context
	meta        ResponseMeta
	reader      io.Reader
	tail        *capturingReader
	tag         string
	legacyOnEOF bool
	legacyStart int64
	plan        *requestPlan
	upload      *upload
	cancel      context.CancelFunc
	bodyCloser  io.Closer
	decoder     io.Closer
	framed      *frameBody

	closeOnce sync.Once
	closeErr  error

	mu      sync.Mutex
	closed  bool
	readErr error
}

func (r *response) close() error {
	r.closeOnce.Do(func() {
		r.cancel()
		bodyErr := r.bodyCloser.Close()
		r.mu.Lock()
		r.closed = true
		if r.framed != nil {
			r.framed.data = nil
			r.framed.raw.release()
			pool.PutFrameReader(r.framed.frames)
			pool.PutBufferedReader(r.framed.buffer)
		}
		if r.tail != nil {
			r.tail.release()
		}
		if r.decoder != nil {
			bodyErr = cmp.Or(bodyErr, r.decoder.Close())
		}
		r.mu.Unlock()
		r.plan.releasePayload()
		if r.upload != nil {
			r.upload.close()
		}
		r.closeErr = bodyErr
	})
	return r.closeErr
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

func (t *Transport) openResponse(ctx context.Context, p *requestPlan, res *http.Response, up *upload, cancel context.CancelFunc) (*response, error) {
	meta := p.meta
	meta.HTTPStatus = res.StatusCode
	if len(res.Header) > 0 {
		meta.Headers = res.Header.Clone()
		meta.QueryID = responseQueryID(meta.Headers, meta.QueryID)
		meta.Format = meta.Headers.Get("X-Clickhouse-Format")
		meta.Timezone = meta.Headers.Get("X-Clickhouse-Timezone")
		meta.Summary = meta.Headers.Get("X-Clickhouse-Summary")
	}
	if res.Body == nil {
		res.Body = http.NoBody
	}
	var tag string
	if len(meta.Headers) > 0 {
		tag = meta.Headers.Get("X-Clickhouse-Exception-Tag")
	}
	r := &response{
		ctx: ctx, meta: meta, tag: tag, legacyOnEOF: p.legacyOnEOF,
		plan: p, upload: up, cancel: cancel, bodyCloser: res.Body,
	}
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	if !ok && up != nil {
		up.stopPipe()
	}
	var contentEnc string
	if len(meta.Headers) > 0 {
		contentEnc = meta.Headers.Get("Content-Encoding")
	}
	body, closer, err := decodeContent(responseWireReader{res.Body}, contentEnc)
	if err != nil {
		if !ok {
			err = meta.serverError("", err)
		} else {
			err = r.failure(err)
		}
		_ = r.close()
		return nil, err
	}
	r.decoder = closer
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
		r.framed = &frameBody{frames: pool.FrameReader(input, chframe.WithZSTD(nil, t.cfg.ZSTDDecoder)), buffer: input, raw: raw, meta: meta, tag: r.tag}
		body = r.framed
	}
	if r.tag != "" {
		r.reader = newTaggedReader(body, r.tag, r.meta)
	} else {
		r.tail = &capturingReader{src: body}
		r.reader = r.tail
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
	if e, ok := errors.AsType[*Error](cmp.Or(r.readErr, cause)); ok {
		return e
	}
	if e, ok := errors.AsType[*Error](cause); ok {
		return e
	}
	failure := cmp.Or(r.readErr, cause)
	_, wireFail := errors.AsType[*responseWireError](failure)
	_, netFail := errors.AsType[net.Error](failure)
	exchangeFailed := wireFail || netFail || r.ctx.Err() != nil || errors.Is(failure, context.Canceled) || errors.Is(failure, context.DeadlineExceeded)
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
	if cause != nil || r.readErr != nil {
		err = r.failure(cause)
	} else if r.legacyOnEOF && r.tag == "" {
		if text := r.legacy(); len(text) != 0 {
			err = r.meta.serverError(string(text), nil)
		}
	}
	if err == nil && r.upload != nil {
		if uploadErr := r.upload.complete(); uploadErr != nil {
			err = exchangeError(r.ctx, r.meta, StateUnknown, uploadErr)
		}
	}
	if closeErr := r.close(); err == nil && closeErr != nil {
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
	data, atLineStart := tail[max(0, from):], from >= 0 || atLineStart
	rem := func(captured int) io.Reader {
		_, _ = r.buffer.Discard(r.buffer.Buffered())
		return io.LimitReader(r.buffer, int64(max(0, tailLimit-captured)))
	}
	if r.tag != "" {
		s := newTaggedReader(bytes.NewReader(data), r.tag, r.meta)
		s.first = from >= 0
		if len(data) < tailLimit && (bytes.HasPrefix(s.prefix, data) || bytes.HasPrefix(data, s.prefix) ||
			bytes.HasPrefix(s.prefix[2:], data) || bytes.HasPrefix(data, s.prefix[2:])) {
			s.src = io.MultiReader(s.src, rem(len(data)))
		}
		if _, scanErr := io.Copy(io.Discard, s); scanErr != nil {
			if e, ok := errors.AsType[*Error](scanErr); ok {
				return e
			}
		}
	} else {
		trimmed := bytes.TrimLeft(data, " \t\r\n")
		if len(legacyException(data, atLineStart)) != 0 ||
			len(trimmed) > 0 && (bytes.HasPrefix(trimmed, []byte("Code:")) || bytes.HasPrefix(trimmed, excMarkerBytes)) {
			extra, _ := io.ReadAll(rem(len(data)))
			if text := legacyException(append(bytes.Clone(data), extra...), atLineStart); len(text) != 0 {
				return r.meta.serverError(string(text), nil)
			}
		}
	}
	return err
}
