package main

import (
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// net/http doesn't decode responses when the caller supplied Accept-Encoding.
// Undo any stacked encodings in reverse order before limiting the JSON body.
func readBackendBody(resp *http.Response) ([]byte, error) {
	var body io.Reader = resp.Body
	encodings := strings.Split(strings.Join(resp.Header.Values("Content-Encoding"), ","), ",")
	for i := len(encodings) - 1; i >= 0 && !resp.Uncompressed; i-- {
		switch encoding := strings.ToLower(strings.TrimSpace(encodings[i])); encoding {
		case "", "identity":
		case "gzip", "x-gzip":
			reader, err := gzip.NewReader(body)
			if err != nil {
				return nil, err
			}
			defer reader.Close()
			body = reader
		case "deflate":
			reader, err := zlib.NewReader(body)
			if err != nil {
				return nil, err
			}
			defer reader.Close()
			body = reader
		case "br":
			body = brotli.NewReader(body)
		case "zstd":
			reader, err := zstd.NewReader(body, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20))
			if err != nil {
				return nil, err
			}
			defer reader.Close()
			body = reader
		default:
			return nil, fmt.Errorf("unsupported backend content encoding %q", encoding)
		}
	}
	return io.ReadAll(io.LimitReader(body, 4<<20))
}
