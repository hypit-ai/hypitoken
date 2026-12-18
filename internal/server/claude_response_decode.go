package server

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/zstd"
	ccstream "github.com/wjsoj/cc-core/stream"
)

// Claude response validation and usage parsing need decoded bytes. Some
// relays send zstd even though the shared decoder only supports gzip/br;
// others strip Content-Encoding while leaving the zstd frame intact.
func decompressClaudeResponse(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if enc == "" || enc == "identity" {
		original := resp.Body
		br := bufio.NewReader(original)
		resp.Body = struct {
			io.Reader
			io.Closer
		}{br, original}
		magic, _ := br.Peek(4)
		if bytes.Equal(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
			enc = "zstd"
		}
	}
	if enc != "zstd" {
		ccstream.Decompress(resp)
		return
	}
	original := resp.Body
	decoder, err := zstd.NewReader(original, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		// Preserve the source close and let the normal read-failure/failover
		// path handle an invalid compressed response.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{claudeDecodeError{err}, original}
	} else {
		resp.Body = &claudeZstdBody{decoder: decoder, source: original}
	}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
}

type claudeDecodeError struct{ err error }

func (r claudeDecodeError) Read([]byte) (int, error) { return 0, r.err }

type claudeZstdBody struct {
	decoder *zstd.Decoder
	source  io.ReadCloser
}

func (r *claudeZstdBody) Read(p []byte) (int, error) { return r.decoder.Read(p) }
func (r *claudeZstdBody) Close() error {
	r.decoder.Close()
	return r.source.Close()
}

// Do not wait for a fixed 512-byte buffer to fill: a valid message_start
// frame can be much smaller, followed by a long thinking interval. Inspect
// only enough bytes to recognize the format and leave them for the relay.
func claudeResponseFormat(br *bufio.Reader) string {
	for offset := 0; offset < 512; offset++ {
		prefix, err := br.Peek(offset + 1)
		if len(prefix) <= offset {
			return ""
		}
		switch prefix[offset] {
		case ' ', '\t', '\r', '\n':
			if err != nil {
				return ""
			}
			continue
		case '{':
			return "json"
		case ':':
			return "sse"
		}
		for _, field := range []string{"event:", "data:", "id:", "retry:"} {
			if prefix[offset] == field[0] {
				peek, _ := br.Peek(offset + len(field))
				if len(peek) >= offset+len(field) && string(peek[offset:offset+len(field)]) == field {
					return "sse"
				}
			}
		}
		return ""
	}
	return ""
}
