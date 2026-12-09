package awl

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestZipFrontend(t *testing.T) {
	const wasm = "\x00asm01234567"
	const index = "<!doctype html><title>AWL</title>"

	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	for name, contents := range map[string]string{
		"index.html":               index,
		"canvaskit/canvaskit.wasm": wasm,
		"extensionless":            index,
	} {
		entry, err := writer.CreateHeader(&zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: time.Unix(0, 0).UTC(),
		})
		require.NoError(t, err)
		_, err = entry.Write([]byte(contents))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())

	archive, err := zip.NewReader(bytes.NewReader(data.Bytes()), int64(data.Len()))
	require.NoError(t, err)
	server := http.FileServer(http.FS(zipFrontendFS{archive: archive}))

	t.Run("index and cache", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("If-Modified-Since", "Tue, 08 Dec 2026 00:00:00 GMT")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)

		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, index, response.Body.String())
		require.Empty(t, response.Header().Get("Last-Modified"))
	})

	t.Run("MIME sniffing and rewind", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/extensionless", nil)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)

		require.Equal(t, http.StatusOK, response.Code)
		require.Contains(t, response.Header().Get("Content-Type"), "text/html")
		require.Equal(t, index, response.Body.String())
	})

	t.Run("wasm byte range", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/canvaskit/canvaskit.wasm", nil)
		request.Header.Set("Range", "bytes=4-7")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)

		require.Equal(t, http.StatusPartialContent, response.Code)
		require.Equal(t, "application/wasm", response.Header().Get("Content-Type"))
		require.Equal(t, "bytes 4-7/12", response.Header().Get("Content-Range"))
		require.Equal(t, "0123", response.Body.String())
	})
}
