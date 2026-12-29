package main

import (
	"net/http"
	"strings"
)

// Each source supplies whole value lists. An explicit empty value also wins
// over later sources, including defaults.
func mergeBackendHeaders(sources ...http.Header) http.Header {
	merged := make(http.Header)
	for _, source := range sources {
		for name, values := range source {
			key := http.CanonicalHeaderKey(name)
			if _, exists := merged[key]; !exists {
				merged[key] = append([]string(nil), values...)
			}
		}
	}
	return merged
}

func applyBackendHeaders(req *http.Request, apiKey string, headers http.Header) {
	defaults := http.Header{
		"Accept":     {"application/json"},
		"User-Agent": {"curl/8.7.1"},
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		defaults.Set("Apikey", key)
		defaults.Set("X-API-Key", key)
	}
	req.Header = mergeBackendHeaders(headers, req.Header, defaults)
}

// The response describes the backend's JSON document. Its media type, size
// and compression don't describe the new request body built for step two.
func nextStepHeaders(original, response http.Header) http.Header {
	extra := response.Clone()
	extra.Del("Content-Type")
	extra.Del("Content-Length")
	extra.Del("Content-Encoding")
	return mergeBackendHeaders(original, extra)
}
