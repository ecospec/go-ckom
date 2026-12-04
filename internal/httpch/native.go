package httpch

import (
	"context"
	"errors"
	"io"

	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/pool"
)

const nativeFormat = "Native"

type NativeStream struct {
	streamState
	block  *nativeblock.Block
	blocks int64
}

func (t *Transport) QueryNative(ctx context.Context, req QueryRequest) (*NativeStream, error) {
	r, err := t.openStream(ctx, req, nativeFormat)
	if err != nil {
		return nil, err
	}
	input := pool.BufferedReader(r)
	return &NativeStream{streamState: streamState{response: r, input: input, wire: pool.WireReader(input)}}, nil
}

func (s *NativeStream) Block() *nativeblock.Block { return s.block }
func (s *NativeStream) DeliveredBlocks() int64    { return s.blocks }

func (s *NativeStream) Next() bool {
	if !s.begin() {
		return false
	}
	defer s.end()
	if s.response.tag == "" {
		// Exclude previously decoded blocks from untagged diagnostics.
		s.response.legacyStart = s.response.tail.total - int64(s.input.Buffered())
	}
	if _, err := s.input.Peek(1); err != nil {
		if err == io.EOF {
			return s.stop(nil)
		}
		return s.stop(err)
	}
	block := new(nativeblock.Block)
	if err := block.Decode(s.wire, nativeblock.RevisionTCP); err != nil {
		return s.stop(unexpectedEOF(err))
	}
	if s.stopped.Load() {
		return false
	}
	s.block = block
	s.blocks++
	s.delivered += int64(block.Rows)
	return true
}

func (t *Transport) InsertNative(ctx context.Context, req InsertRequest, blocks ...*nativeblock.Block) error {
	for _, block := range blocks {
		if err := encodeNativeBlock(io.Discard, block); err != nil {
			return validation("invalid Native block")
		}
	}
	return t.InsertNativeStream(ctx, req, func(_ context.Context, emit func(*nativeblock.Block) error) error {
		for _, block := range blocks {
			if err := emit(block); err != nil {
				return err
			}
		}
		return nil
	})
}

func (t *Transport) InsertNativeStream(ctx context.Context, req InsertRequest, producer func(context.Context, func(*nativeblock.Block) error) error) error {
	if producer == nil {
		return validation("missing Native producer")
	}
	return t.insert(ctx, req, nativeFormat, "application/octet-stream", func(ctx context.Context, w io.Writer) error {
		return emitRows(ctx, producer, func(block *nativeblock.Block) error {
			return encodeNativeBlock(w, block)
		})
	})
}

func encodeNativeBlock(w io.Writer, block *nativeblock.Block) error {
	if block == nil {
		return errors.New("missing Native block")
	}
	return block.EncodeTo(w, nativeblock.RevisionHTTP)
}
