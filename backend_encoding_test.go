package main

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func encodeBackendTestBody(t *testing.T, encoding string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var writer io.WriteCloser
	switch encoding {
	case "gzip":
		writer = gzip.NewWriter(&buf)
	case "deflate":
		writer = zlib.NewWriter(&buf)
	case "br":
		writer = brotli.NewWriter(&buf)
	case "zstd":
		var err error
		writer, err = zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown test encoding %q", encoding)
	}
	if _, err := writer.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadBackendBodyEncodings(t *testing.T) {
	want := []byte(`{"status":2}`)
	gzipped := encodeBackendTestBody(t, "gzip", want)
	for _, tc := range []struct {
		name      string
		encodings []string
		body      []byte
	}{
		{"plain", nil, want},
		{"identity", []string{"identity"}, want},
		{"gzip", []string{"GZip"}, gzipped},
		{"deflate", []string{"deflate"}, encodeBackendTestBody(t, "deflate", want)},
		{"brotli", []string{"br"}, encodeBackendTestBody(t, "br", want)},
		{"zstd", []string{"zstd"}, encodeBackendTestBody(t, "zstd", want)},
		{"stacked", []string{"identity, gzip", "br"}, encodeBackendTestBody(t, "br", gzipped)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				Header: http.Header{"Content-Encoding": tc.encodings},
				Body:   io.NopCloser(bytes.NewReader(tc.body)),
			}
			got, err := readBackendBody(resp)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("readBackendBody = %q, %v, want %q", got, err, want)
			}
		})
	}
}

func TestReadBackendBodyLimitsDecodedBytes(t *testing.T) {
	const limit = 4 << 20
	encoded := encodeBackendTestBody(t, "gzip", bytes.Repeat([]byte("x"), limit+1))
	resp := &http.Response{
		Header: http.Header{"Content-Encoding": {"gzip"}},
		Body:   io.NopCloser(bytes.NewReader(encoded)),
	}
	got, err := readBackendBody(resp)
	if err != nil || len(got) != limit {
		t.Fatalf("decoded %d bytes, %v, want %d", len(got), err, limit)
	}
}

func TestReadBackendBodyRejectsBadEncoding(t *testing.T) {
	for _, encoding := range []string{"gzip", "unknown"} {
		resp := &http.Response{
			Header: http.Header{"Content-Encoding": {encoding}},
			Body:   io.NopCloser(bytes.NewReader([]byte("invalid"))),
		}
		if _, err := readBackendBody(resp); err == nil {
			t.Errorf("expected an error for invalid %s body", encoding)
		}
	}
}
